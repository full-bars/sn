package miner

// Proxy UDP capability state, persisted between provider runs.
//
// The miner keeps UDP verdicts in a small bounded file beside its other state.
// The one-shot capability scan and any future background sweep share it, so a
// partial scan resumes from its start stamp after a restart. IPv6 verdicts are
// NOT duplicated here: they live in the v6 ledger (proxy_v6_probe.go), which
// owns the pinning semantics. The v6 field below is display-only context for a
// restored UDP record.
//
// State holds hashed identity keys and IP exits only - never credentials.
// Writes are batched, atomic, and bounded in both entries and bytes.

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"net"
	"os"
	"path/filepath"
	"sort"
	"time"
)

const (
	udpStateMaxEntries = 65535
	udpStateMaxBytes   = 64 << 20
	udpPersistVersion  = 1
)

type udpPersistEntry struct {
	Key     string         `json:"key"`
	Status  proxyUDPStatus `json:"status"`
	At      time.Time      `json:"at"`
	TCPExit string         `json:"tcp_exit,omitempty"`
	UDPExit string         `json:"udp_exit,omitempty"`
	// V6 is the display-only IPv6 verdict recorded with the UDP result. The
	// authoritative verdict lives in the v6 ledger.
	V6 v6Verdict `json:"v6,omitempty"`
	// restored marks an entry read from the file and not replaced by a
	// measurement of this process. Unexported: the file format is unchanged.
	restored bool
}

type udpPersistFile struct {
	Version      int               `json:"version"`
	Entries      []udpPersistEntry `json:"entries"`
	ScanStart    time.Time         `json:"scan_start,omitempty"`
	ScanComplete bool              `json:"scan_complete,omitempty"`
	Direct       *udpPersistEntry  `json:"direct,omitempty"`
}

func udpPersistKey(key string) string {
	sum := sha256.Sum256([]byte(key))
	return hex.EncodeToString(sum[:])
}

// enablePersistence loads a bounded snapshot before the store is used.
func (self *proxyUDPCheckStore) enablePersistence(path string, now time.Time) {
	self.mu.Lock()
	defer self.mu.Unlock()
	self.persistPath = path
	self.persisted = make(map[string]udpPersistEntry)
	f, err := os.Open(path)
	if err != nil {
		return
	}
	defer f.Close()
	b, err := io.ReadAll(io.LimitReader(f, udpStateMaxBytes+1))
	if err != nil || len(b) > udpStateMaxBytes {
		return
	}
	var state udpPersistFile
	if json.Unmarshal(b, &state) != nil || state.Version != udpPersistVersion || len(state.Entries) > udpStateMaxEntries {
		return
	}
	self.scanStart = state.ScanStart.Round(0)
	self.scanComplete = state.ScanComplete
	if self.scanStart.After(now) || (!self.scanStart.IsZero() && now.Sub(self.scanStart) >= proxyScanMaxWall) {
		self.scanStart = time.Time{}
		self.scanComplete = false
	}
	if d := state.Direct; d != nil && validUDPPersistEntry(d, now) {
		copyOf := *d
		copyOf.restored = true
		self.direct = &copyOf
	}
	for _, entry := range state.Entries {
		if !validUDPPersistEntry(&entry, now) {
			continue
		}
		entry.restored = true
		self.persisted[entry.Key] = entry
	}
}

func validUDPPersistEntry(entry *udpPersistEntry, now time.Time) bool {
	if entry == nil || entry.Status < proxyUDPUnknown || entry.Status > proxyUDPExitMismatch ||
		entry.At.IsZero() || entry.At.After(now) ||
		(now.Sub(entry.At) >= proxyUDPTTL(entry.Status) && entry.V6 == v6Unknown) {
		return false
	}
	if entry.TCPExit != "" && net.ParseIP(entry.TCPExit) == nil {
		return false
	}
	if entry.UDPExit != "" && net.ParseIP(entry.UDPExit) == nil {
		return false
	}
	return true
}

// cachedEntryLocked restores a persisted identity on first use. Called with
// the store lock held.
func (self *proxyUDPCheckStore) cachedEntryLocked(key string) *proxyUDPCheckEntry {
	if entry := self.entries[key]; entry != nil {
		return entry
	}
	if saved, ok := self.persisted[udpPersistKey(key)]; ok {
		// A restored TCP exit is reuse material for the next probe, but only a
		// successful or mismatched check recorded an exit worth reporting.
		recordedExit := ""
		if saved.Status == proxyUDPOK || saved.Status == proxyUDPExitMismatch {
			recordedExit = saved.TCPExit
		}
		entry := &proxyUDPCheckEntry{
			at:     saved.At,
			atWall: saved.At.Round(0),
			result: proxyUDPResult{Status: saved.Status, TCPExit: recordedExit, UDPExit: saved.UDPExit},
		}
		self.entries[key] = entry
		return entry
	}
	return nil
}

// udpPersistDelay is how long the background writer waits before it writes,
// so a burst of completed checks costs one file write instead of one each.
var udpPersistDelay = 2 * time.Second

type udpPersistExtras struct {
	ScanStart    time.Time
	ScanComplete bool
	Direct       *udpPersistEntry
}

// udpPersistWriteFile is a seam so a test can observe or hold a write.
var udpPersistWriteFile = writeUDPPersistFile

// persistLocked records a completed result and schedules one background write.
// It only touches memory: callers hold the store lock and must never wait on a
// disk inside it.
func (self *proxyUDPCheckStore) persistLocked(key string, entry *proxyUDPCheckEntry, now time.Time) error {
	if self.persistPath == "" {
		return nil
	}
	if self.persisted == nil {
		self.persisted = make(map[string]udpPersistEntry)
	}
	tcpExit, udpExit := entry.tcpExit, entry.result.UDPExit
	if net.ParseIP(tcpExit) == nil {
		tcpExit = ""
	}
	if net.ParseIP(udpExit) == nil {
		udpExit = ""
	}
	hash := udpPersistKey(key)
	self.persisted[hash] = udpPersistEntry{
		Key: hash, Status: entry.result.Status, At: entry.atWall,
		TCPExit: tcpExit, UDPExit: udpExit, V6: entry.v6,
	}
	self.markPersistenceDirtyLocked(now)
	return nil
}

// markPersistenceDirtyLocked schedules the background write. The caller holds
// the store lock. Scan state and the direct result share the file with results.
func (self *proxyUDPCheckStore) markPersistenceDirtyLocked(now time.Time) {
	if self.persistPath == "" {
		return
	}
	self.persistDirty = true
	if now.After(self.persistNow) {
		self.persistNow = now
	}
	if self.persistKick == nil {
		self.persistKick = make(chan struct{}, 1)
	}
	if !self.persistWriting {
		self.persistWriting = true
		self.persistDone = make(chan struct{})
		go self.persistWriter()
	}
}

// scanGeneration returns the current scan generation and whether it was
// already complete. A recent partial generation keeps its marker so another
// invocation resumes with unchecked identities; a completed or expired one is
// replaced.
func (self *proxyUDPCheckStore) scanGeneration(now time.Time) (time.Time, bool) {
	self.mu.Lock()
	defer self.mu.Unlock()
	if self.scanStart.IsZero() || self.scanComplete || self.scanStart.After(now) || now.Sub(self.scanStart) >= proxyScanMaxWall {
		self.scanStart = now.Round(0)
		self.scanComplete = false
		self.markPersistenceDirtyLocked(now)
	}
	return self.scanStart.Round(0), self.scanComplete
}

// markScanComplete closes the current generation. Later invocations start a
// fresh one instead of reusing its marker.
func (self *proxyUDPCheckStore) markScanComplete() {
	self.mu.Lock()
	defer self.mu.Unlock()
	if self.scanStart.IsZero() {
		return
	}
	self.scanComplete = true
	self.markPersistenceDirtyLocked(time.Now())
}

// scanEntryAt copies the result time candidate selection reads while the store
// lock is held, so the scan never reads a live entry.
func (self *proxyUDPCheckStore) scanEntryAt(key string) (time.Time, bool) {
	self.mu.Lock()
	defer self.mu.Unlock()
	entry := self.cachedEntryLocked(key)
	if entry == nil {
		return time.Time{}, false
	}
	return entry.at, true
}

// recordDirect stores the native identity's display-only result under a
// reserved field. It never becomes an ordinary proxy entry.
func (self *proxyUDPCheckStore) recordDirect(result proxyUDPResult, v6 v6Verdict, now time.Time) {
	tcpExit, udpExit := result.TCPExit, result.UDPExit
	if net.ParseIP(tcpExit) == nil {
		tcpExit = ""
	}
	if net.ParseIP(udpExit) == nil {
		udpExit = ""
	}
	entry := udpPersistEntry{Key: "direct", Status: result.Status, At: now.Round(0), TCPExit: tcpExit, UDPExit: udpExit, V6: v6}
	self.mu.Lock()
	defer self.mu.Unlock()
	copyOf := entry
	self.direct = &copyOf
	self.markPersistenceDirtyLocked(now)
}

// directResult returns the persisted native result. The bool is false when no
// direct measurement has been stored yet.
func (self *proxyUDPCheckStore) directResult() (proxyUDPResult, v6Verdict, bool) {
	self.mu.Lock()
	defer self.mu.Unlock()
	if self.direct == nil {
		return proxyUDPResult{}, v6Unknown, false
	}
	d := self.direct
	return proxyUDPResult{Status: d.Status, TCPExit: d.TCPExit, UDPExit: d.UDPExit, CheckedAt: d.At.Round(0)}, d.V6, true
}

// persistWriter writes the state file until nothing is left to write, then
// exits. At most one runs per store.
func (self *proxyUDPCheckStore) persistWriter() {
	for {
		timer := time.NewTimer(udpPersistDelay)
		select {
		case <-timer.C:
		case <-self.persistKick:
			timer.Stop()
		}
		self.mu.Lock()
		self.persistDirty = false
		now, path := self.persistNow, self.persistPath
		list := make([]udpPersistEntry, 0, len(self.persisted))
		snapshot := make(map[string]udpPersistEntry, len(self.persisted))
		extras := udpPersistExtras{ScanStart: self.scanStart.Round(0), ScanComplete: self.scanComplete, Direct: self.direct}
		for hash, saved := range self.persisted {
			if saved.At.After(now) || (now.Sub(saved.At) >= proxyUDPTTL(saved.Status) && saved.V6 == v6Unknown) {
				delete(self.persisted, hash)
				continue
			}
			list = append(list, saved)
			snapshot[hash] = saved
		}
		self.mu.Unlock()

		dropped, err := udpPersistWriteFile(path, list, extras)
		self.mu.Lock()
		for _, hash := range dropped {
			if saved, ok := snapshot[hash]; ok && self.persisted[hash] == saved {
				delete(self.persisted, hash)
			}
		}
		if err != nil {
			self.persistDirty = true
			if !self.persistFailed {
				tlog("[proxy][udp] could not persist probe state\n")
			}
			self.persistFailed = true
		} else {
			self.persistFailed = false
		}
		if !self.persistDirty {
			self.persistWriting = false
			close(self.persistDone)
			self.persistDone = nil
			self.mu.Unlock()
			return
		}
		self.mu.Unlock()
	}
}

// flushPersist writes any pending state now and waits for the writer to finish.
func (self *proxyUDPCheckStore) flushPersist() {
	self.mu.Lock()
	done := self.persistDone
	if done != nil {
		select {
		case self.persistKick <- struct{}{}:
		default:
		}
	}
	self.mu.Unlock()
	if done != nil {
		<-done
	}
}

func (self *proxyUDPCheckStore) flushPersistWithin(timeout time.Duration) bool {
	done := make(chan struct{})
	go func() {
		self.flushPersist()
		close(done)
	}()
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	select {
	case <-done:
		return true
	case <-timer.C:
		return false
	}
}

// writeUDPPersistFile keeps the newest entries within the entry and byte
// limits and replaces the file atomically. It returns the keys it dropped so
// the caller can forget them too.
func writeUDPPersistFile(path string, list []udpPersistEntry, extras udpPersistExtras) (dropped []string, err error) {
	sort.Slice(list, func(i, j int) bool {
		if list[i].At.Equal(list[j].At) {
			return list[i].Key < list[j].Key
		}
		return list[i].At.After(list[j].At)
	})
	if len(list) > udpStateMaxEntries {
		for _, d := range list[udpStateMaxEntries:] {
			dropped = append(dropped, d.Key)
		}
		list = list[:udpStateMaxEntries]
	}
	base, err := json.Marshal(udpPersistFile{Version: udpPersistVersion, Entries: []udpPersistEntry{}, ScanStart: extras.ScanStart.Round(0), ScanComplete: extras.ScanComplete, Direct: extras.Direct})
	if err != nil {
		return dropped, err
	}
	size := len(base)
	fit := 0
	for i := range list {
		e, err := json.Marshal(list[i])
		if err != nil {
			return dropped, err
		}
		next := size + len(e)
		if i > 0 {
			next++
		}
		if next > udpStateMaxBytes {
			break
		}
		size = next
		fit = i + 1
	}
	for _, d := range list[fit:] {
		dropped = append(dropped, d.Key)
	}
	list = list[:fit]
	b, err := json.Marshal(udpPersistFile{Version: udpPersistVersion, Entries: list, ScanStart: extras.ScanStart.Round(0), ScanComplete: extras.ScanComplete, Direct: extras.Direct})
	if err != nil {
		return dropped, err
	}
	if len(b) > udpStateMaxBytes {
		return dropped, io.ErrShortBuffer
	}
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		return dropped, err
	}
	f, err := os.CreateTemp(filepath.Dir(path), ".udp-state-*.tmp")
	if err != nil {
		return dropped, err
	}
	defer os.Remove(f.Name())
	if _, err := f.Write(b); err != nil {
		f.Close()
		return dropped, err
	}
	if err := f.Close(); err != nil {
		return dropped, err
	}
	return dropped, os.Rename(f.Name(), path)
}
