package miner

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/urnetwork/connect"
)

func TestConnectionRegionControlKeyValidationAndApply(t *testing.T) {
	orig := connect.IngressCountryCode()
	t.Cleanup(func() {
		connect.SetIngressSource(nil)
		_ = connect.SetIngressCountryCode(orig)
		followStoredRegion.Store(false)
		appliedRegion.Store(nil)
		globalConnectionRecovery.SetEnabled(false)
	})
	// earlier tests that run a provider can leave this process following the
	// stored settings
	followStoredRegion.Store(false)
	appliedRegion.Store(nil)
	connect.SetIngressSource(nil)

	if err := validateControlValue(connectionRegionKey, ""); err == nil {
		t.Fatal("blank connection_region must be rejected")
	}
	if err := validateControlValue(connectionRegionKey, "zz"); err == nil {
		t.Fatal("unknown connection_region must be rejected")
	}
	if err := validateControlValue(connectionRegionKey, "cn"); err != nil {
		t.Fatalf("valid connection_region rejected: %v", err)
	}
	if err := validateControlValue(connectionRegionKey, "off"); err != nil {
		t.Fatalf("off connection_region rejected: %v", err)
	}
	if err := validateControlValue(connectionRecoveryKey, "on"); err != nil {
		t.Fatalf("on connection_recovery rejected: %v", err)
	}
	if err := validateControlValue(connectionRecoveryKey, "maybe"); err == nil {
		t.Fatal("invalid connection_recovery must be rejected")
	}

	if err := applyControlLiveSideEffect(connectionRegionKey, "cn"); err != nil {
		t.Fatalf("apply connection_region=cn: %v", err)
	}
	if got := connect.IngressCountryCode(); got != "cn" {
		t.Fatalf("IngressCountryCode() = %q, want cn", got)
	}

	if err := applyControlLiveSideEffect(connectionRegionKey, "off"); err != nil {
		t.Fatalf("apply connection_region=off: %v", err)
	}
	if got := connect.IngressCountryCode(); got != "" {
		t.Fatalf("IngressCountryCode() = %q, want empty", got)
	}

	if err := applyControlLiveSideEffect(connectionRecoveryKey, "on"); err != nil {
		t.Fatalf("apply connection_recovery=on: %v", err)
	}
	if !globalConnectionRecovery.Enabled() {
		t.Fatal("connection_recovery did not enable")
	}
	if err := applyControlLiveSideEffect(connectionRecoveryKey, "off"); err != nil {
		t.Fatalf("apply connection_recovery=off: %v", err)
	}
	if globalConnectionRecovery.Enabled() {
		t.Fatal("connection_recovery did not disable")
	}
}

func TestConnectionRegionUnreadableFailsClosed(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "provider_state.json"), []byte("{corrupt"), 0o600); err != nil {
		t.Fatal(err)
	}
	if got := storedConnectionRegion(dir); got != unknownRegion {
		t.Fatalf("storedConnectionRegion(corrupt) = %q, want %q", got, unknownRegion)
	}
}

func TestConnectionRegionHandoffDisablesRecoveryAndFollowsFiles(t *testing.T) {
	orig := connect.IngressCountryCode()
	t.Cleanup(func() {
		connect.SetIngressSource(nil)
		_ = connect.SetIngressCountryCode(orig)
		followStoredRegion.Store(false)
		appliedRegion.Store(nil)
		globalConnectionRecovery.SetEnabled(false)
	})

	state := newControlState()
	_ = state.setWithValue(connectionRecoveryKey, "on", SourceSocket)
	applyConnectionPolicy(state, false)
	if !globalConnectionRecovery.Enabled() {
		t.Fatal("expected recovery on before handoff")
	}
	state.setHandoff(true)
	if globalConnectionRecovery.Enabled() {
		t.Fatal("recovery must turn off during handoff")
	}
	if !followStoredRegion.Load() {
		t.Fatal("expected followStoredRegion during handoff")
	}
}

func TestPrintAuthStepsExplainsNoRelay(t *testing.T) {
	var sb strings.Builder
	printAuthSteps(&sb, os.ErrDeadlineExceeded, true)
	out := sb.String()
	if !strings.Contains(out, "never uses a relay") {
		t.Fatalf("auth steps missing no-relay note: %q", out)
	}
}
