package miner

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/urnetwork/connect"
)

// off and on apply to a running miner, and a clear turns the backups on again.
func TestDnsBackupKeyAppliesLive(t *testing.T) {
	defer connect.SetDohBackupEnabled(connect.SetDohBackupEnabled(true))
	if controlNeedsRestart("dns_backup") {
		t.Error("dns_backup must be live")
	}
	if err := validateControlValue("dns_backup", "maybe"); err == nil {
		t.Error("accepted a value that is not on or off")
	}
	for _, value := range []string{"off", "on", "OFF"} {
		if err := validateControlValue("dns_backup", value); err != nil {
			t.Errorf("%s: %v", value, err)
		}
		if err := applyControlLiveSideEffect("dns_backup", value); err != nil {
			t.Fatal(err)
		}
		if got, want := connect.DohBackupEnabled(), value == "on"; got != want {
			t.Errorf("after %s: backups on = %t, want %t", value, got, want)
		}
	}
	if err := applyControlLiveDefault("dns_backup"); err != nil {
		t.Fatal(err)
	}
	if !connect.DohBackupEnabled() {
		t.Error("a clear left the backups off")
	}
}

// Both a stored and a queued off hold for the one-shot commands, which also
// resolve names, and for the next start of the miner.
func TestDnsBackupOffSurvivesARestart(t *testing.T) {
	defer connect.SetDohBackupEnabled(connect.SetDohBackupEnabled(true))
	home := withTempHome(t)
	pending := filepath.Join(home, "pending_overrides.json")
	if err := os.WriteFile(pending, []byte(`[{"op":"set","key":"dns_backup","value":"off"}]`), 0600); err != nil {
		t.Fatal(err)
	}
	initTlsHelloForCommand()
	if connect.DohBackupEnabled() {
		t.Error("a queued off did not hold for a command")
	}

	state := newControlState()
	if !resolveDnsBackup(state) {
		t.Error("the default is off, want on")
	}
	mergePendingControlOverrides(state)
	if resolveDnsBackup(state) {
		t.Error("a queued off did not hold for the next start")
	}
	reloaded, err := loadControlState()
	if err != nil {
		t.Fatal(err)
	}
	if resolveDnsBackup(reloaded) {
		t.Error("the off was not stored")
	}
}

// A queued value the miner refuses at startup must not change what a one-shot
// command does: a stored off stays off.
func TestDnsBackupInvalidQueuedValueKeepsTheStoredOff(t *testing.T) {
	defer connect.SetDohBackupEnabled(connect.SetDohBackupEnabled(true))
	home := withTempHome(t)
	pending := filepath.Join(home, "pending_overrides.json")
	if err := os.WriteFile(pending, []byte(`[{"op":"set","key":"dns_backup","value":"off"}]`), 0600); err != nil {
		t.Fatal(err)
	}
	mergePendingControlOverrides(newControlState())
	if err := os.WriteFile(pending, []byte(`[{"op":"set","key":"dns_backup","value":"maybe"}]`), 0600); err != nil {
		t.Fatal(err)
	}
	initTlsHelloForCommand()
	if connect.DohBackupEnabled() {
		t.Error("an invalid queued value turned the backups on again")
	}
}
