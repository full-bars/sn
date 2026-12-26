package miner

import (
	"bytes"
	"path/filepath"
	"strings"
	"testing"

	"github.com/urnetwork/connect"
)

// A one-shot command cannot read a broken state file; it must warn instead of
// silently leaving the backup DoH servers at the default on.
func TestDnsBackupCommandInitWarnsWhenSettingUnreadable(t *testing.T) {
	dir := withTempHome(t)
	writeJSONFile(t, filepath.Join(dir, "provider_state.json"), "{broken")
	t.Cleanup(connect.ResetTlsClientHelloGate)
	connect.SetDohBackupEnabled(true)
	var log bytes.Buffer
	prev := proxyManagerLogWriter
	proxyManagerLogWriter = &log
	t.Cleanup(func() { proxyManagerLogWriter = prev })
	initTlsHelloForCommand()
	if got := log.String(); !strings.Contains(got, "dns_backup setting could not be read") {
		t.Fatalf("no warning for an unreadable dns_backup setting: %q", got)
	}
	if !connect.DohBackupEnabled() {
		t.Fatal("unreadable setting must leave the backups on the default")
	}
}
