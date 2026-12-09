package urnettools

import (
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"syscall"
)

// maxRejectedFileBytes caps the read of the provider's archive. The provider
// keeps at most 50 entries of a few KiB each, so a file past this is not its
// archive and is treated as absent rather than read into memory.
const maxRejectedFileBytes = 4 << 20

// maxProviderStateReadBytes caps the read of provider_state.json for the same reason.
const maxProviderStateReadBytes = 32 << 20

// readFileCapped reads at most max bytes. A longer file is an error, and no
// more than max+1 bytes are ever held.
func readFileCapped(path string, max int64) ([]byte, error) {
	// A FIFO or a device would block the open or the read, so look first.
	if info, err := os.Stat(path); err != nil {
		return nil, err
	} else if !info.Mode().IsRegular() {
		return nil, fmt.Errorf("%s is not a regular file", path)
	}
	// O_NONBLOCK makes a FIFO or device safe to open before its type is known.
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	data, err := io.ReadAll(io.LimitReader(f, max+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > max {
		return nil, fmt.Errorf("%s is larger than %d bytes", path, max)
	}
	return data, nil
}

// rejectedPendingOverridesFile is where the provider keeps the queued
// overrides it refused at startup, beside pending_overrides.json. It is a
// plain JSON array a person can read: op, key, value, reason, and when.
const rejectedPendingOverridesFile = "pending_overrides.rejected.json"

// rejectedPendingOverrideEntry mirrors the provider's own record.
type rejectedPendingOverrideEntry struct {
	Op     string `json:"op"`
	Key    string `json:"key"`
	Value  string `json:"value,omitempty"`
	Reason string `json:"reason"`
	At     string `json:"at"`
}

// readRejectedPendingOverrides reads the provider's record of queued overrides
// it refused. It takes no lock and writes nothing: the provider replaces the
// file with a rename, so a reader sees either the old or the new list.
func readRejectedPendingOverrides(p Provider) []rejectedPendingOverrideEntry {
	if p.StateDir == "" {
		return nil
	}
	h, err := openProviderStateDir(p)
	if err != nil {
		return nil
	}
	defer h.Close()
	data, err := h.readFile(rejectedPendingOverridesFile, maxRejectedFileBytes)
	if err != nil || len(data) == 0 {
		return nil
	}
	var entries []rejectedPendingOverrideEntry
	if err := json.Unmarshal(data, &entries); err != nil {
		return nil
	}
	return entries
}

// printRejectedOverridesWarning prints one line when the provider refused a
// queued override at startup. The operator queued it and was told the queue
// accepted it, so the reason has to be visible without hunting for the file.
func printRejectedOverridesWarning(p Provider) {
	entries := readRejectedPendingOverrides(p)
	if len(entries) == 0 {
		return
	}
	plural := "s"
	if len(entries) == 1 {
		plural = ""
	}
	fmt.Printf("⚠ %d queued override%s rejected at startup; see %s\n",
		len(entries), plural, filepath.Join(p.StateDir, rejectedPendingOverridesFile))
	const show = 3
	for i, e := range entries {
		if i == show {
			fmt.Printf("  ... and %d more\n", len(entries)-show)
			break
		}
		key := sanitizeSummary(e.Key)
		if key == "" {
			key = "(no key)"
		}
		fmt.Printf("  %s %s: %s\n", sanitizeSummary(e.Op), key, sanitizeSummary(e.Reason))
	}
}
