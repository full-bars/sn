//go:build linux

package miner

import (
	"bytes"
	"fmt"
	"io"
	"os"
	"sync"
	"syscall"
	"time"

	"golang.org/x/sys/unix"
)

// mainTrimWarned and impTrimWarned track failure state so warnings repeat at
// a bounded rate rather than being silenced permanently.
var (
	trimWarnMu       sync.Mutex
	mainTrimWarned   bool
	mainTrimWarnTime time.Time
	impTrimWarned    bool
	impTrimWarnTime  time.Time
)

const ramLogRestartPrefix = "--- provider restarted at "

// hasRAMLogRestartLine reports whether b contains a complete line starting
// with the provider restart delimiter.
func hasRAMLogRestartLine(b []byte) bool {
	marker := []byte(ramLogRestartPrefix)
	for offset := 0; offset < len(b); {
		i := bytes.Index(b[offset:], marker)
		if i < 0 {
			return false
		}
		pos := offset + i
		if (pos == 0 || b[pos-1] == '\n') && bytes.IndexByte(b[pos+len(marker):], '\n') >= 0 {
			return true
		}
		offset = pos + 1
	}
	return false
}

// findNewlineBefore returns the offset of the first newline in f[from:end).
func findNewlineBefore(f *os.File, from, end int64) (int64, bool, error) {
	const chunkSize int64 = 4096
	for from < end {
		n := end - from
		if n > chunkSize {
			n = chunkSize
		}
		buf := make([]byte, n)
		if _, err := f.ReadAt(buf, from); err != nil {
			return 0, false, fmt.Errorf("read log prefix: %w", err)
		}
		if i := bytes.IndexByte(buf, '\n'); i >= 0 {
			return from + int64(i), true, nil
		}
		from += n
	}
	return 0, false, nil
}

// findNewestRAMLogRestartLine returns the newest complete delimiter line in
// f[0:end), including its trailing newline, or nil when there is none. It
// scans backward from end in bounded chunks so a large prefix is never loaded
// into memory at once.
func findNewestRAMLogRestartLine(f *os.File, end int64) ([]byte, error) {
	marker := []byte(ramLogRestartPrefix)
	const chunkSize int64 = 64 * 1024
	scanEnd := end
	for scanEnd > 0 {
		start := scanEnd - chunkSize
		if start < 0 {
			start = 0
		}
		buf := make([]byte, scanEnd-start)
		if _, err := f.ReadAt(buf, start); err != nil {
			return nil, fmt.Errorf("read log prefix: %w", err)
		}
		for searchEnd := len(buf); searchEnd > 0; {
			idx := bytes.LastIndex(buf[:searchEnd], marker)
			if idx < 0 {
				break
			}
			pos := start + int64(idx)
			searchEnd = idx
			lineStart := pos == 0
			if !lineStart {
				if idx > 0 {
					lineStart = buf[idx-1] == '\n'
				} else {
					var prev [1]byte
					if _, err := f.ReadAt(prev[:], pos-1); err != nil {
						return nil, fmt.Errorf("read log prefix: %w", err)
					}
					lineStart = prev[0] == '\n'
				}
			}
			if !lineStart {
				continue
			}
			lineEnd, ok, err := findNewlineBefore(f, pos+int64(len(marker)), end)
			if err != nil {
				return nil, err
			}
			if !ok {
				continue
			}
			line := make([]byte, lineEnd+1-pos)
			if _, err := f.ReadAt(line, pos); err != nil {
				return nil, fmt.Errorf("read restart line: %w", err)
			}
			return line, nil
		}
		if start == 0 {
			break
		}
		// Overlap by the marker length so a marker spanning the chunk
		// boundary is still seen in the next, earlier chunk.
		scanEnd = start + int64(len(marker)) - 1
	}
	return nil, nil
}

// preserveRAMLogRestartLine keeps the newest provider restart delimiter in a
// trimmed log. The shakedown and log readers use that delimiter as the start
// of the current provider run; if the kept tail has none, the newest complete
// delimiter before prefixEnd is prepended with a leading newline.
func preserveRAMLogRestartLine(f *os.File, kept []byte, prefixEnd int64) ([]byte, error) {
	if hasRAMLogRestartLine(kept) {
		return kept, nil
	}
	line, err := findNewestRAMLogRestartLine(f, prefixEnd)
	if err != nil {
		return nil, fmt.Errorf("find restart delimiter: %w", err)
	}
	if len(line) == 0 {
		return kept, nil
	}
	out := make([]byte, 0, 1+len(line)+len(kept))
	out = append(out, '\n')
	out = append(out, line...)
	if line[len(line)-1] != '\n' {
		out = append(out, '\n')
	}
	out = append(out, kept...)
	return out, nil
}

// trimRAMLog bounds a RAM log file by discarding its oldest 1/ratio and
// keeping the newest (ratio-1)/ratio, in place, so the file descriptor and any
// `tail -f` following it stay valid.
//
// It fails closed. If the kept portion cannot be read back in full, the file is
// left exactly as it is: an oversized log that can still be read beats a
// correctly-sized log whose contents are gone. The original implementation did
// the opposite by accident. It read into a freshly allocated buffer, ignored
// the error, and wrote the buffer back regardless, so a failed read replaced
// the history with an equally long run of NUL bytes. Because the file lives on
// tmpfs, those NULs also went on occupying the RAM the cap exists to bound:
// the trim freed nothing and destroyed everything it claimed to preserve.
//
// f must be opened for reading as well as writing. That was the original
// defect: the log was opened O_WRONLY, so every ReadAt here returned EBADF.
func trimRAMLog(f *os.File, maxSize int64, ratio int64) error {
	if f == nil {
		return nil
	}
	if ratio < 2 {
		return fmt.Errorf("trim ratio %d must be at least 2", ratio)
	}

	fi, err := f.Stat()
	if err != nil {
		return fmt.Errorf("stat: %w", err)
	}
	if fi.Size() <= maxSize {
		return nil
	}

	keep := fi.Size() * (ratio - 1) / ratio
	if maxKeep := maxSize * (ratio - 1) / ratio; keep > maxKeep {
		keep = maxKeep
	}
	if keep <= 0 {
		return nil
	}

	start := fi.Size() - keep
	b := make([]byte, keep)
	if _, err := f.ReadAt(b, start); err != nil {
		// Nothing is written: the oversized file survives intact.
		return fmt.Errorf("read newest %d bytes: %w", keep, err)
	}

	// The cut lands mid-line, so drop the partial first line. A log that opens
	// on half a line is confusing to read and breaks line-oriented tooling.
	if i := bytes.IndexByte(b, '\n'); i >= 0 && i+1 < len(b) {
		b = b[i+1:]
		start += int64(i + 1)
	}
	b, err = preserveRAMLogRestartLine(f, b, start)
	if err != nil {
		return fmt.Errorf("preserve restart delimiter: %w", err)
	}

	if err := f.Truncate(0); err != nil {
		return fmt.Errorf("truncate: %w", err)
	}
	if _, err := f.Seek(0, 0); err != nil {
		return fmt.Errorf("seek: %w", err)
	}
	// f.Seek after Truncate restores the position to 0, which is defense-in-
	// depth against a future regression that drops O_APPEND. With O_APPEND
	// every Write already goes to end-of-file, so the Seek is redundant in
	// normal operation but prevents a stray positioned write from clobbering
	// the kept tail.
	if _, err := f.Write(b); err != nil {
		return fmt.Errorf("write kept %d bytes: %w", len(b), err)
	}
	return nil
}

// reportTrimFailure writes a warning to warnOut, which in production is the
// process's stderr, the RAM log itself once the redirect is in place. Unlike
// the original sync.Once approach, it re-emits after a 5-minute cooldown so a
// long-running daemon does not permanently silence the warning.
//
// The writer is passed in rather than read from os.Stderr inside, so a test
// can capture the warning without swapping the process global that glog reads
// from its own goroutines.
func reportTrimFailure(warnOut io.Writer, warned *bool, warnTime *time.Time, path string, err error) {
	now := time.Now()
	trimWarnMu.Lock()
	if *warned && now.Sub(*warnTime) < 5*time.Minute {
		trimWarnMu.Unlock()
		return
	}
	*warned = true
	*warnTime = now
	trimWarnMu.Unlock()
	fmt.Fprintf(warnOut, "[ramlogs] warning: cannot maintain %s: %v\n", path, err)
}

// reopenIfOrphaned follows a replacement without accepting unsafe paths.
func reopenIfOrphaned(path string, cur *os.File, mode os.FileMode) (*os.File, bool, error) {
	curInfo, err := cur.Stat()
	if err != nil {
		return nil, false, fmt.Errorf("stat open log: %w", err)
	}
	if pathInfo, err := os.Lstat(path); err == nil && os.SameFile(curInfo, pathInfo) {
		return nil, false, nil
	}
	fd, err := unix.Open(path, unix.O_CREAT|unix.O_RDWR|unix.O_APPEND|unix.O_CLOEXEC|unix.O_NOFOLLOW|unix.O_NONBLOCK, uint32(mode.Perm()))
	if err != nil {
		return nil, false, fmt.Errorf("reopen orphaned log: %w", err)
	}
	next := os.NewFile(uintptr(fd), path)
	info, err := next.Stat()
	if err == nil {
		stat, ok := info.Sys().(*syscall.Stat_t)
		if !ok || !info.Mode().IsRegular() || stat.Uid != uint32(os.Geteuid()) || info.Mode()&(os.ModeSetuid|os.ModeSetgid|os.ModeSticky) != 0 || info.Mode().Perm() & ^mode.Perm() != 0 {
			err = fmt.Errorf("unsafe log file ownership, type or permissions")
		}
	}
	if err != nil {
		next.Close()
		return nil, false, err
	}
	return next, true, nil
}

// ramLogTail is the part of the log a trim keeps, read without the writer's
// lock. It carries the size it was snapshotted at so the locked step can pick
// up anything appended in between.
type ramLogTail struct {
	kept     []byte
	snapSize int64
	trimmed  bool
}

// readRAMLogTail reads the newest portion of the log, outside any lock.
//
// This is the expensive half of a trim: stat, a read of most of the cap, and a
// scan for the first newline. Doing it here rather than under the writer's lock
// is the point of the split: the goroutine draining the 64 KiB log pipe keeps
// writing while the tail is read, so the pipe cannot fill and no glog emit
// blocks behind the trim.
func readRAMLogTail(f *os.File, maxSize int64, ratio int64) (ramLogTail, error) {
	if f == nil {
		return ramLogTail{}, nil
	}
	if ratio < 2 {
		return ramLogTail{}, fmt.Errorf("trim ratio %d must be at least 2", ratio)
	}
	fi, err := f.Stat()
	if err != nil {
		return ramLogTail{}, fmt.Errorf("stat: %w", err)
	}
	if fi.Size() <= maxSize {
		return ramLogTail{}, nil
	}
	keep := fi.Size() * (ratio - 1) / ratio
	if maxKeep := maxSize * (ratio - 1) / ratio; keep > maxKeep {
		keep = maxKeep
	}
	if keep <= 0 {
		return ramLogTail{}, nil
	}

	start := fi.Size() - keep
	b := make([]byte, keep)
	if _, err := f.ReadAt(b, start); err != nil {
		// Nothing is written: the oversized file survives intact.
		return ramLogTail{}, fmt.Errorf("read newest %d bytes: %w", keep, err)
	}
	// The cut lands mid-line, so drop the partial first line. A log that opens
	// on half a line is confusing to read and breaks line-oriented tooling.
	if i := bytes.IndexByte(b, '\n'); i >= 0 && i+1 < len(b) {
		b = b[i+1:]
		start += int64(i + 1)
	}
	b, err = preserveRAMLogRestartLine(f, b, start)
	if err != nil {
		return ramLogTail{}, fmt.Errorf("preserve restart delimiter: %w", err)
	}
	return ramLogTail{kept: b, snapSize: fi.Size(), trimmed: true}, nil
}

// applyRAMLogTail rewrites the log in place from a snapshot. The caller must
// hold the writer's lock: the reader appends through the same descriptor, and
// the truncate must not fall between two of its writes.
//
// Anything appended after the snapshot is read back first and written with the
// kept tail in one write, so a trim cannot lose the lines produced while it was
// reading. The inode is never replaced, so `tail -f` and `provider logs`, which
// follow the descriptor, keep seeing the file.
func applyRAMLogTail(f *os.File, snap ramLogTail) error {
	if f == nil || !snap.trimmed {
		return nil
	}
	fi, err := f.Stat()
	if err != nil {
		return fmt.Errorf("stat before apply: %w", err)
	}
	var catchUp []byte
	if fi.Size() > snap.snapSize {
		catchUp = make([]byte, fi.Size()-snap.snapSize)
		n, readErr := f.ReadAt(catchUp, snap.snapSize)
		if readErr != nil && readErr != io.EOF {
			return fmt.Errorf("read catch-up: %w", readErr)
		}
		catchUp = catchUp[:n]
	}
	if err := f.Truncate(0); err != nil {
		return fmt.Errorf("truncate: %w", err)
	}
	if _, err := f.Seek(0, 0); err != nil {
		return fmt.Errorf("seek: %w", err)
	}
	// One write, so a reader using the descriptor never observes a half-written
	// tail spliced onto the catch-up.
	body := append(append([]byte{}, snap.kept...), catchUp...)
	if _, err := f.Write(body); err != nil {
		return fmt.Errorf("write kept %d bytes: %w", len(body), err)
	}
	return nil
}

// trimRAMLogInPlace performs one trim: the snapshot outside the lock, then the
// rewrite under it.
//
// lock runs body while holding the writer's lock, and is passed in rather than
// taken here so a test can drive the same sequence without the real logger.
// afterSnapshot runs between the two, which is the window a test uses to append
// lines and prove none are lost.
func trimRAMLogInPlace(
	f *os.File,
	maxSize int64,
	ratio int64,
	lock func(func()),
	afterSnapshot func() error,
) (bool, error) {
	snap, err := readRAMLogTail(f, maxSize, ratio)
	if err != nil {
		return false, err
	}
	if !snap.trimmed {
		return false, nil
	}
	if afterSnapshot != nil {
		if err := afterSnapshot(); err != nil {
			return false, err
		}
	}
	var applyErr error
	lock(func() { applyErr = applyRAMLogTail(f, snap) })
	return true, applyErr
}
