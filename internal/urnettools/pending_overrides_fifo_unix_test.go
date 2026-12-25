//go:build unix

package urnettools

import (
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"
)

func TestReadProviderStateRefusesANonRegularFile(t *testing.T) {
	dir := t.TempDir()
	p := Provider{StateDir: dir}
	if err := os.Mkdir(filepath.Join(dir, providerStateFile), 0o700); err != nil {
		t.Fatal(err)
	}
	if _, err := readProviderFile(p, providerStateFile, maxProviderStateReadBytes); err == nil {
		t.Fatal("a directory was read as a file")
	}
	if err := os.Remove(filepath.Join(dir, providerStateFile)); err != nil {
		t.Fatal(err)
	}
	if err := syscall.Mkfifo(filepath.Join(dir, providerStateFile), 0o600); err != nil {
		t.Skipf("no fifo here: %v", err)
	}
	done := make(chan error, 1)
	go func() { _, err := readProviderFile(p, providerStateFile, maxProviderStateReadBytes); done <- err }()
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("a fifo was read as a file")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("reading the provider state blocked on a fifo")
	}
}
