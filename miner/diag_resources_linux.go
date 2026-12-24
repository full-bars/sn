package miner

import (
	"bytes"
	"encoding/binary"
	"math"
	"os"
	"strconv"
	"strings"
	"syscall"
	"unsafe"
)

// SnapshotResources is the process's own resource use, as vitals and the diag
// summary record it. A zero field is unknown.
type SnapshotResources struct {
	RSSBytes uint64
	OpenFDs  uint64
	FDLimit  uint64
	Threads  uint64
}

func readProcResources(r *SnapshotResources) {
	if rss, ok := readProcRSS(); ok {
		r.RSSBytes = rss
	}
	if n := countOpenFDs(); n > 0 {
		r.OpenFDs = n
	}
	var rl syscall.Rlimit
	if err := syscall.Getrlimit(syscall.RLIMIT_NOFILE, &rl); err == nil && rl.Cur != 0 && uint64(rl.Cur) != math.MaxUint64 {
		r.FDLimit = uint64(rl.Cur)
	}
	if data, err := os.ReadFile("/proc/self/status"); err == nil {
		for _, line := range strings.Split(string(data), "\n") {
			if value, ok := strings.CutPrefix(line, "Threads:"); ok {
				r.Threads, _ = strconv.ParseUint(strings.TrimSpace(value), 10, 64)
			}
		}
	}
}

func collectResources() SnapshotResources {
	var r SnapshotResources
	readProcResources(&r)
	return r
}

// countOpenFDs counts the entries in /proc/self/fd with raw getdents64 into a
// fixed stack buffer. os.ReadDir allocates a DirEntry per descriptor —
// thousands of allocations on a busy provider, paid on every 10 s sample —
// while this allocates nothing. It returns 0 when the directory cannot be
// opened, which the caller reads as "unknown" exactly as a failed ReadDir
// did. The listing includes the descriptor opened here, so one is subtracted.
func countOpenFDs() uint64 {
	fd, err := syscall.Open("/proc/self/fd", syscall.O_RDONLY|syscall.O_DIRECTORY|syscall.O_CLOEXEC, 0)
	if err != nil {
		return 0
	}
	defer syscall.Close(fd)
	// linux_dirent64: ino 8, off 8, reclen 2, type 1, name... (offset 19).
	// d_reclen is native-endian kernel data: decoding it as little-endian
	// breaks the count entirely on big-endian Linux such as s390x.
	var buf [8192]byte
	var count uint64
	for {
		n, _, errno := syscall.Syscall(syscall.SYS_GETDENTS64, uintptr(fd), uintptr(unsafe.Pointer(&buf[0])), uintptr(len(buf)))
		if errno != 0 || n == 0 {
			break
		}
		if n > uintptr(len(buf)) {
			break
		}
		count += countDirentsIn(buf[:n], binary.NativeEndian)
	}
	if count > 0 {
		count--
	}
	return count
}

// countDirentsIn counts the named entries (excluding "." and "..") in one
// getdents64 buffer, decoding d_reclen with the given byte order. Callers
// pass binary.NativeEndian; the parameter lets tests prove both orders
// decode correctly, since a mismatched order stops the scan at the first
// record.
func countDirentsIn(b []byte, order binary.ByteOrder) uint64 {
	var count uint64
	for len(b) >= 19 {
		reclen := int(order.Uint16(b[16:18]))
		if reclen < 19 || reclen > len(b) {
			break
		}
		name := b[19:reclen]
		if i := bytes.IndexByte(name, 0); i >= 0 {
			name = name[:i]
		}
		if !(len(name) == 1 && name[0] == '.') && !(len(name) == 2 && name[0] == '.' && name[1] == '.') {
			count++
		}
		b = b[reclen:]
	}
	return count
}
