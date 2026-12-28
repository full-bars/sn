package miner

import (
	"os"
	"path/filepath"
)

// Seams for the raw-bytes helpers below. Tests replace them to fail one step
// (a short disk, a refused rename) that a real filesystem cannot be asked for
// on demand.
var (
	atomicFileRename = os.Rename
	atomicFileSync   = func(f *os.File) error { return f.Sync() }
)

// writeSyncedFile writes data to path (created or truncated with perm) and
// fsyncs it before returning. A partial file is removed on failure.
func writeSyncedFile(path string, data []byte, perm os.FileMode) error {
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, perm)
	if err != nil {
		return err
	}
	if _, err := f.Write(data); err != nil {
		f.Close()
		os.Remove(path)
		return err
	}
	if err := atomicFileSync(f); err != nil {
		f.Close()
		os.Remove(path)
		return err
	}
	if err := f.Close(); err != nil {
		os.Remove(path)
		return err
	}
	return nil
}

// atomicWriteFileSynced writes data to a temp file in the same directory,
// fsyncs it, then renames it over path. On any failure path is unchanged.
func atomicWriteFileSynced(path string, data []byte, perm os.FileMode) error {
	dir := filepath.Dir(path)
	f, err := os.CreateTemp(dir, "."+filepath.Base(path)+".tmp-*")
	if err != nil {
		return err
	}
	tmp := f.Name()
	if _, err := f.Write(data); err != nil {
		f.Close()
		os.Remove(tmp)
		return err
	}
	if err := f.Chmod(perm); err != nil {
		f.Close()
		os.Remove(tmp)
		return err
	}
	if err := atomicFileSync(f); err != nil {
		f.Close()
		os.Remove(tmp)
		return err
	}
	if err := f.Close(); err != nil {
		os.Remove(tmp)
		return err
	}
	if err := renameSynced(tmp, path); err != nil {
		os.Remove(tmp)
		return err
	}
	return nil
}

// renameSynced renames tmp over path and fsyncs the parent directory so the new
// name survives a crash. The file is left at tmp when the rename fails. A
// directory sync that fails after the rename is not an error: the rename has
// already happened.
func renameSynced(tmp, path string) error {
	if err := atomicFileRename(tmp, path); err != nil {
		return err
	}
	if dir, err := os.Open(filepath.Dir(path)); err == nil {
		dir.Sync()
		dir.Close()
	}
	return nil
}
