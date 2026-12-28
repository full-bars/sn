//go:build linux || darwin

package miner

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	gojwt "github.com/golang-jwt/jwt/v5"

	"github.com/urfoundation/sn/operatorlist"
	"github.com/urnetwork/connect"
	"github.com/urnetwork/sdk"
)

// A fresh provider state directory for this test.
func fleetHardeningDir(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("URNETWORK_STATE_DIR", dir)
	t.Setenv(fleetWalletCheckDirEnv, "")
	return dir
}

// An unreachable saved state with a pinned payout wallet, hotkey and one signed
// binding for the given network.
func fleetHardeningPinnedState(t *testing.T, path, clientId, networkId string, left bool) {
	t.Helper()
	var key [32]byte
	key[0], key[31] = 0xaa, 0xbb
	hash, err := sdk.HashColdkey(key)
	if err != nil {
		t.Fatal(err)
	}
	raw, err := json.Marshal(map[string]any{
		"schema":             "urnetwork-fleet-device-state-v1",
		"network_id":         networkId,
		"client_id":          clientId,
		"coldkey_hash":       hash,
		"consent_generation": 2,
		"hotkey":             "0x1111111111111111111111111111111111111111111111111111111111111111",
		"signed": []map[string]any{
			{"digest": "0x22", "generation": 1, "binding_json": "{}", "hotkey_signature": "0x33", "client_signature": "0x44"},
		},
		"left": left,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, raw, 0600); err != nil {
		t.Fatal(err)
	}
}

func fleetHardeningStatePath(dir, clientId string) string {
	return filepath.Join(dir, providerFleetStateDirName, clientId+".json")
}

func fleetHardeningToken(t *testing.T, networkId, clientId string) string {
	t.Helper()
	token, err := gojwt.NewWithClaims(gojwt.SigningMethodNone, gojwt.MapClaims{"network_id": networkId, "client_id": clientId}).SignedString(gojwt.UnsafeAllowNoneSignatureType)
	if err != nil {
		t.Fatal(err)
	}
	return token
}

// Reset clears pins in unreachable states of the home's network, keeps their
// signed history and Left flag, and moves damaged text aside.
func TestProviderFleetResetClearsUnreachablePinsAndMovesDamaged(t *testing.T) {
	dir := fleetHardeningDir(t)
	fleetAutoWriteSlot(t, fleetAutoClientA, nil)
	const removed = "00000000-0000-0000-0000-0000000000b1"
	const damaged = "00000000-0000-0000-0000-0000000000b2"
	removedPath := fleetHardeningStatePath(dir, removed)
	fleetHardeningPinnedState(t, removedPath, removed, fleetAutoNetworkId, true)
	damagedPath := fleetHardeningStatePath(dir, damaged)
	if err := os.MkdirAll(filepath.Dir(damagedPath), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(damagedPath, []byte("not json"), 0600); err != nil {
		t.Fatal(err)
	}

	var out bytes.Buffer
	if err := fleetReset(&out); err != nil {
		t.Fatalf("fleetReset: %v", err)
	}
	if said := out.String(); !strings.Contains(said, "unreachable") || !strings.Contains(said, "damaged and was moved aside") {
		t.Fatalf("said %q", said)
	}
	raw, err := os.ReadFile(removedPath)
	if err != nil {
		t.Fatal(err)
	}
	summary, err := sdk.InspectDeviceState(string(raw))
	if err != nil || summary.Pinned || summary.SignedCount != 1 || !summary.Left {
		t.Fatalf("expected unreachable state to forget its pin and keep history and leave: %+v err=%v", summary, err)
	}
	moved, _ := filepath.Glob(damagedPath + ".damaged.*")
	if len(moved) != 1 {
		t.Fatalf("expected the damaged state moved aside, got %v", moved)
	}
}

// T1: reset takes the current network from the home's own jwt file, and uses
// slot tokens only when that file names no network.
func TestProviderFleetResetReadsNetworkFromHomeJwt(t *testing.T) {
	const (
		otherNet = "00000000-0000-0000-0000-000000000302"
		ownOld   = "00000000-0000-0000-0000-0000000000c1"
		otherNew = "00000000-0000-0000-0000-0000000000c2"
	)
	setup := func(t *testing.T) (string, string, string) {
		dir := fleetHardeningDir(t)
		fleetAutoWriteSlot(t, fleetAutoClientA, nil)
		ownPath := fleetHardeningStatePath(dir, ownOld)
		otherPath := fleetHardeningStatePath(dir, otherNew)
		fleetHardeningPinnedState(t, ownPath, ownOld, fleetAutoNetworkId, false)
		fleetHardeningPinnedState(t, otherPath, otherNew, otherNet, true)
		return dir, ownPath, otherPath
	}
	t.Run("home jwt names the current account", func(t *testing.T) {
		dir, ownPath, otherPath := setup(t)
		if err := os.WriteFile(filepath.Join(dir, "jwt"), []byte(fleetHardeningToken(t, otherNet, ownOld)), 0600); err != nil {
			t.Fatal(err)
		}
		ownBefore, err := os.ReadFile(ownPath)
		if err != nil {
			t.Fatal(err)
		}
		var out bytes.Buffer
		if err := fleetReset(&out); err != nil {
			t.Fatalf("fleetReset: %v", err)
		}
		ownAfter, err := os.ReadFile(ownPath)
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(ownAfter, ownBefore) {
			t.Fatalf("expected the old account's state to stay untouched, got %s", ownAfter)
		}
		otherAfter, err := os.ReadFile(otherPath)
		if err != nil {
			t.Fatal(err)
		}
		otherSummary, err := sdk.InspectDeviceState(string(otherAfter))
		if err != nil || otherSummary.Pinned || otherSummary.SignedCount != 1 {
			t.Fatalf("expected the home jwt's network state to forget its pin and keep history, got %+v err=%v", otherSummary, err)
		}
	})
	t.Run("slot tokens when the home jwt names no network", func(t *testing.T) {
		_, ownPath, otherPath := setup(t)
		otherBefore, err := os.ReadFile(otherPath)
		if err != nil {
			t.Fatal(err)
		}
		var out bytes.Buffer
		if err := fleetReset(&out); err != nil {
			t.Fatalf("fleetReset: %v", err)
		}
		ownAfter, err := os.ReadFile(ownPath)
		if err != nil {
			t.Fatal(err)
		}
		ownSummary, err := sdk.InspectDeviceState(string(ownAfter))
		if err != nil || ownSummary.Pinned || ownSummary.SignedCount != 1 {
			t.Fatalf("expected the slot token's network state to forget its pin and keep history, got %+v err=%v", ownSummary, err)
		}
		otherAfter, err := os.ReadFile(otherPath)
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(otherAfter, otherBefore) {
			t.Fatalf("expected another network's state to stay untouched, got %s", otherAfter)
		}
	})
}

// S2 and T2: reset leaves in place a file it cannot read now and a state of a
// newer schema, even when that newer schema changed a field's type.
func TestProviderFleetResetLeavesUnreadableAndUnknownSchemaStates(t *testing.T) {
	t.Run("unknown schema", func(t *testing.T) {
		dir := fleetHardeningDir(t)
		fleetAutoWriteSlot(t, fleetAutoClientA, nil)
		const client = "00000000-0000-0000-0000-0000000000cb"
		path := fleetHardeningStatePath(dir, client)
		before := []byte(`{"schema":"urnetwork-fleet-device-state-v2","network_id":"` + fleetAutoNetworkId + `","client_id":"` + client + `"}`)
		if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, before, 0600); err != nil {
			t.Fatal(err)
		}
		var out bytes.Buffer
		err := fleetReset(&out)
		if err == nil || !strings.Contains(err.Error(), "unknown schema") {
			t.Fatalf("expected reset to report the unknown schema, got err=%v out=%q", err, out.String())
		}
		raw, readErr := os.ReadFile(path)
		if readErr != nil || !bytes.Equal(raw, before) {
			t.Fatalf("expected the newer state to stay in place, got %q err=%v", raw, readErr)
		}
		if moved, _ := filepath.Glob(path + ".damaged.*"); len(moved) != 0 {
			t.Fatalf("expected no moved-aside copy, got %v", moved)
		}
	})
	t.Run("newer schema with a changed field type", func(t *testing.T) {
		dir := fleetHardeningDir(t)
		fleetAutoWriteSlot(t, fleetAutoClientA, nil)
		const client = "00000000-0000-0000-0000-0000000000ce"
		path := fleetHardeningStatePath(dir, client)
		before := []byte(`{"schema":"urnetwork-fleet-device-state-v2","signed":{"1":{}}}`)
		if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, before, 0600); err != nil {
			t.Fatal(err)
		}
		var out bytes.Buffer
		err := fleetReset(&out)
		if err == nil || !strings.Contains(err.Error(), "unknown schema") {
			t.Fatalf("expected reset to report the unknown schema, got err=%v out=%q", err, out.String())
		}
		raw, readErr := os.ReadFile(path)
		if readErr != nil || !bytes.Equal(raw, before) {
			t.Fatalf("expected the newer state to stay in place, got %q err=%v", raw, readErr)
		}
		if moved, _ := filepath.Glob(path + ".damaged.*"); len(moved) != 0 {
			t.Fatalf("expected no moved-aside copy, got %v", moved)
		}
	})
	t.Run("unreadable now", func(t *testing.T) {
		if os.Geteuid() == 0 {
			t.Skip("needs a non-root user for the EACCES on the state file")
		}
		dir := fleetHardeningDir(t)
		fleetAutoWriteSlot(t, fleetAutoClientA, nil)
		const client = "00000000-0000-0000-0000-0000000000cc"
		path := fleetHardeningStatePath(dir, client)
		fleetHardeningPinnedState(t, path, client, fleetAutoNetworkId, true)
		if err := os.Chmod(path, 0); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Chmod(path, 0600) })
		before, err := os.ReadFile(path)
		if err == nil {
			t.Fatalf("expected the file unreadable, read %d bytes", len(before))
		}
		var out bytes.Buffer
		err = fleetReset(&out)
		if err == nil || !strings.Contains(err.Error(), "left in place") {
			t.Fatalf("expected reset to report the unreadable file and leave it, got err=%v out=%q", err, out.String())
		}
		if _, statErr := os.Stat(path); statErr != nil {
			t.Fatalf("expected the unreadable state to stay in place, stat err=%v", statErr)
		}
		if moved, _ := filepath.Glob(path + ".damaged.*"); len(moved) != 0 {
			t.Fatalf("expected no moved-aside copy, got %v", moved)
		}
	})
}

// N7: reset clears unreachable pins but never marks an unreachable state left.
func TestProviderFleetResetDoesNotMarkUnreachableLeft(t *testing.T) {
	dir := fleetHardeningDir(t)
	fleetAutoWriteSlot(t, fleetAutoClientA, nil)
	const removed = "00000000-0000-0000-0000-0000000000d1"
	path := fleetHardeningStatePath(dir, removed)
	fleetHardeningPinnedState(t, path, removed, fleetAutoNetworkId, false)
	var out bytes.Buffer
	if err := fleetReset(&out); err != nil {
		t.Fatalf("fleetReset: %v", err)
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	summary, err := sdk.InspectDeviceState(string(raw))
	if err != nil || summary.Pinned || summary.Left || summary.SignedCount != 1 {
		t.Fatalf("expected pin cleared, left untouched and history kept, got %+v err=%v", summary, err)
	}
}

// Leave reconciles an unreachable state with saved bindings and reports the
// incomplete coverage; reset does not reconcile.
func TestProviderFleetReconcileUnreachableSavedBindings(t *testing.T) {
	dir := fleetHardeningDir(t)
	const removed = "00000000-0000-0000-0000-0000000000d2"
	path := fleetHardeningStatePath(dir, removed)
	fleetHardeningPinnedState(t, path, removed, fleetAutoNetworkId, false)
	home := &providerFleetHome{dir: dir}
	failures := home.reconcileSavedFleetStates(map[connect.Id]bool{})
	if len(failures) != 1 || !strings.Contains(failures[0].Error(), "remote revocation could not be sent") {
		t.Fatalf("failures %v", failures)
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	summary, err := sdk.InspectDeviceState(string(raw))
	if err != nil || !summary.Left {
		t.Fatalf("expected reconciled state marked left, got %+v err=%v", summary, err)
	}
}

// S3, adapted to the sn layout: an operator child is <base>/operators/<domain>
// where the domain is a DNS name with at least two labels. A plain state folder
// under a folder named operators is not a child.
func TestProviderOperatorParentStateDir(t *testing.T) {
	base := filepath.Join(t.TempDir(), ".urnetwork")
	child := filepath.Join(base, "operators", "alpha.example")
	if parent, ok := operatorParentStateDir(child); !ok || parent != base {
		t.Fatalf("expected the operator child to map to %s, got %q ok=%v", base, parent, ok)
	}
	for _, standalone := range []string{
		filepath.Join(t.TempDir(), "operators", "bob"),
		filepath.Join(t.TempDir(), ".urnetwork"),
		filepath.Join(t.TempDir(), "alpha.example"),
	} {
		if parent, ok := operatorParentStateDir(standalone); ok || parent != "" {
			t.Fatalf("expected %s to map nowhere, got %q ok=%v", standalone, parent, ok)
		}
	}
	if !operatorlist.ValidDomain("alpha.example") {
		t.Fatal("test fixture domain is not valid")
	}
}

// N3: one host-wide payout wallet check reaches every operator child.
func TestProviderFleetWalletCheckDirReachesChildren(t *testing.T) {
	t.Setenv(fleetWalletCheckDirEnv, "")
	stateDir := t.TempDir()
	if got := providerFleetExpectedColdkeyDir(stateDir); got != stateDir {
		t.Fatalf("expected own state dir, got %q", got)
	}
	base := filepath.Join(t.TempDir(), ".urnetwork")
	child := filepath.Join(base, "operators", "alpha.example")
	if got := providerFleetExpectedColdkeyDir(child); got != base {
		t.Fatalf("expected the child to read the base check dir, got %q", got)
	}
	t.Setenv(fleetWalletCheckDirEnv, base)
	if got := providerFleetExpectedColdkeyDir(stateDir); got != base {
		t.Fatalf("expected the env dir, got %q", got)
	}

	t.Setenv(fleetWalletCheckDirEnv, "")
	environ := []string{
		"PATH=/bin",
		"URNETWORK_STATE_DIR=/inherited",
		"URNETWORK_PREVIOUS_EXIT=sigkill",
		fleetWalletCheckDirEnv + "=/stale",
	}
	env := operatorChildEnvForBase(environ, base, child, "stop")
	for _, want := range []string{"PATH=/bin", "URNETWORK_STATE_DIR=" + child, fleetWalletCheckDirEnv + "=" + base, "URNETWORK_PREVIOUS_EXIT=stop"} {
		found := false
		for _, entry := range env {
			if entry == want {
				found = true
			}
		}
		if !found {
			t.Fatalf("child env lost %q: %v", want, env)
		}
	}
	for _, entry := range env {
		if strings.HasPrefix(entry, fleetWalletCheckDirEnv+"=") && entry != fleetWalletCheckDirEnv+"="+base {
			t.Fatalf("inherited stale check dir reached the child: %v", env)
		}
	}
}

// Optional payout wallet check file loading and sibling pin lookup.
func TestProviderFleetExpectedColdkeyAndSiblingPin(t *testing.T) {
	dir := fleetHardeningDir(t)
	if expected, err := loadProviderFleetExpectedColdkey(dir); err != nil || expected != nil {
		t.Fatalf("expected no check, got %v %v", expected, err)
	}
	var key [32]byte
	key[0] = 0x11
	hash, err := sdk.HashColdkey(key)
	if err != nil {
		t.Fatal(err)
	}
	raw, err := json.Marshal(hash)
	if err != nil {
		t.Fatal(err)
	}
	checkPath := filepath.Join(dir, providerFleetStateDirName, providerFleetPayoutWalletFile)
	if err := os.MkdirAll(filepath.Dir(checkPath), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(checkPath, raw, 0600); err != nil {
		t.Fatal(err)
	}
	expected, err := loadProviderFleetExpectedColdkey(dir)
	if err != nil || expected == nil || !expected.Match(key) {
		t.Fatalf("expected the hash loaded, got %v err=%v", expected, err)
	}

	const sibling = "00000000-0000-0000-0000-0000000000e1"
	otherNet := "00000000-0000-0000-0000-000000000303"
	fleetHardeningPinnedState(t, fleetHardeningStatePath(dir, sibling), sibling, fleetAutoNetworkId, false)
	pins, err := loadProviderFleetSiblingColdkeyPins(dir, fleetAutoId(t, fleetAutoClientA), fleetAutoId(t, fleetAutoNetworkId))
	if err != nil || len(pins) != 1 {
		t.Fatalf("expected the sibling pin for the same network, got %v %v", pins, err)
	}
	if pins, err := loadProviderFleetSiblingColdkeyPins(dir, fleetAutoId(t, fleetAutoClientA), fleetAutoId(t, otherNet)); err != nil || len(pins) != 0 {
		t.Fatalf("expected another network's pin ignored, got %v %v", pins, err)
	}
	brokenDir := t.TempDir()
	broken := fleetHardeningStatePath(brokenDir, "00000000-0000-0000-0000-0000000000e2")
	if err := os.MkdirAll(filepath.Dir(broken), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(broken, []byte("not json"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := loadProviderFleetSiblingColdkeyPins(brokenDir, fleetAutoId(t, fleetAutoClientA), fleetAutoId(t, fleetAutoNetworkId)); err == nil {
		t.Fatal("expected an unreadable sibling state to fail closed")
	}
}

// R4: turning hot restart off at runtime stops new bindings from being signed.
func TestProviderFleetHotRestartOffAtRuntimeStopsSigning(t *testing.T) {
	seed, clientKey := fleetAutoKey(t)
	server := newFleetAutoServer(t)
	server.work[fleetAutoClientA] = fleetAutoWork(t, fleetAutoSeed(0x51), fleetAutoSeed(0x71), fleetAutoClientA, clientKey, 1, true)
	device := fleetAutoDevice(t, server, fleetAutoClientA, seed)

	prev, hadPrev := globalControlState.get("hot_restart")
	if err := globalControlState.set("hot_restart", "off"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if hadPrev {
			_ = globalControlState.set("hot_restart", prev)
		} else {
			globalControlState.clear("hot_restart")
		}
	})

	var logBuf bytes.Buffer
	device.SetCanSign(providerFleetHotRestartCheck(4, &logBuf))
	if _, err := device.CheckSync(context.Background()); err == nil || !strings.Contains(err.Error(), "hot restart") {
		t.Fatalf("expected runtime hot restart refusal, got %v", err)
	}
	if len(server.signaturesOf(fleetAutoClientA)) != 0 {
		t.Fatalf("expected no signature sent while hot restart is off")
	}
	if !strings.Contains(logBuf.String(), "hot restart is off") {
		t.Fatalf("expected a log line about hot restart, got %q", logBuf.String())
	}
	if err := globalControlState.set("hot_restart", "on"); err != nil {
		t.Fatal(err)
	}
	result, err := device.CheckSync(context.Background())
	if err != nil || result.Action != sdk.SnFleetDeviceActionSigned {
		t.Fatalf("expected signed after re-enabling hot restart, got %+v err=%v", result, err)
	}
}

// N6: with hot restart off, auto-signing stays off at start with a log line.
func TestProviderFleetAutoSignOffWhenHotRestartOff(t *testing.T) {
	fleetHardeningDir(t)
	prev, hadPrev := globalControlState.get("hot_restart")
	if err := globalControlState.set("hot_restart", "off"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if hadPrev {
			_ = globalControlState.set("hot_restart", prev)
		} else {
			globalControlState.clear("hot_restart")
		}
	})
	var out bytes.Buffer
	stop := startProviderFleetAutoSign(context.Background(), nil, fleetAutoId(t, fleetAutoClientA), nil, 4, &out)
	stop()
	if !strings.Contains(out.String(), "hot restart is off") {
		t.Fatalf("start log %q", out.String())
	}
}

// N11: log text keeps the reset hint where it applies, drops it for a
// configured-check mismatch, and keeps public hotkeys in the hotkey refusal.
func TestProviderFleetLogMessages(t *testing.T) {
	check := func(result *sdk.SnFleetDeviceCheckResult) string {
		var logged bytes.Buffer
		log := &providerFleetLog{provider: 4, out: &logged}
		log.SnFleetDeviceChecked(result)
		return logged.String()
	}
	mismatch := check(&sdk.SnFleetDeviceCheckResult{
		Action:                  sdk.SnFleetDeviceActionRefused,
		RefusalCode:             sdk.SnFleetRefusalColdkeyChanged,
		RefusalMessage:          "The network's payout wallet does not match the configured payout wallet check, so this device stopped signing. Test an address with urnet-tools fleet wallet check, or update the check with urnet-tools fleet wallet set or clear.",
		ExpectedColdkeyMismatch: true,
	})
	if strings.Contains(mismatch, "The reset is: provider fleet reset") || !strings.Contains(mismatch, "configured payout wallet check") {
		t.Fatalf("configured-check mismatch log %q", mismatch)
	}
	hotkeyA := "0x" + strings.Repeat("ab", 32)
	hotkeyB := "0x" + strings.Repeat("cd", 32)
	hotkeyChanged := check(&sdk.SnFleetDeviceCheckResult{
		Action:         sdk.SnFleetDeviceActionRefused,
		RefusalCode:    sdk.SnFleetRefusalHotkeyChanged,
		RefusalMessage: "The fleet's hotkey changed from " + hotkeyA + " to " + hotkeyB + ", so this device stopped signing. If that was you, run the reset for this device.",
	})
	if !strings.Contains(hotkeyChanged, hotkeyA) || !strings.Contains(hotkeyChanged, hotkeyB) || !strings.Contains(hotkeyChanged, "The reset is: provider fleet reset") {
		t.Fatalf("hotkey refusal log %q", hotkeyChanged)
	}
	pinned := check(&sdk.SnFleetDeviceCheckResult{Action: sdk.SnFleetDeviceActionPinned})
	if !strings.Contains(pinned, "urnet-tools fleet wallet check") || !strings.Contains(pinned, "urnet-tools fleet wallet set") {
		t.Fatalf("pinned log %q", pinned)
	}
}
