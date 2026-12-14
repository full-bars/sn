//go:build linux || darwin

package miner

import (
	"os"
	"strings"
	"syscall"
	"testing"
	"time"
)

type fakeDirInfo struct{ sys any }

func (fakeDirInfo) Name() string       { return "state" }
func (fakeDirInfo) Size() int64        { return 0 }
func (fakeDirInfo) Mode() os.FileMode  { return os.ModeDir | 0755 }
func (fakeDirInfo) ModTime() time.Time { return time.Time{} }
func (fakeDirInfo) IsDir() bool        { return true }
func (f fakeDirInfo) Sys() any         { return f.sys }

func TestStateDirFixNamesOwnershipForAFolderOfAnotherUser(t *testing.T) {
	other := fakeDirInfo{sys: &syscall.Stat_t{Uid: uint32(os.Geteuid()) + 1}}
	fix := stateDirFixFor("/srv/ur state", other)
	if !strings.Contains(fix, "chown") || strings.Contains(fix, "chmod") {
		t.Fatalf("a folder of another user needs an ownership fix, got %q", fix)
	}
	own := fakeDirInfo{sys: &syscall.Stat_t{Uid: uint32(os.Geteuid())}}
	fix = stateDirFixFor("/srv/ur state", own)
	if !strings.Contains(fix, "chmod 700") {
		t.Fatalf("a folder this user owns needs the private mode fix, got %q", fix)
	}
}
