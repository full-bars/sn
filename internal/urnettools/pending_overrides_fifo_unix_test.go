//go:build unix

package urnettools

import (
	"path/filepath"
	"syscall"
	"testing"
	"time"
)

func TestReadFileCappedRefusesANonRegularFile(t *testing.T) {
	dir := t.TempDir()
	if _, err := readFileCapped(dir, 1024); err == nil {
		t.Fatal("a directory was read as a file")
	}
	fifo := filepath.Join(dir, "fifo")
	if err := syscall.Mkfifo(fifo, 0o600); err != nil {
		t.Skipf("no fifo here: %v", err)
	}
	done := make(chan error, 1)
	go func() { _, err := readFileCapped(fifo, 1024); done <- err }()
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("a fifo was read as a file")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("readFileCapped blocked on a fifo")
	}
}
