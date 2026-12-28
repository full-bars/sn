package urnettools

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/urnetwork/sdk"
)

func fleetWalletTestIO(t *testing.T, input string) (*bytes.Buffer, *bytes.Buffer) {
	t.Helper()
	stdout, stderr := &bytes.Buffer{}, &bytes.Buffer{}
	prevIn, prevOut, prevErr, prevTerm := fleetWalletStdin, fleetWalletStdout, fleetWalletStderr, fleetWalletIsTerminal
	fleetWalletStdin, fleetWalletStdout, fleetWalletStderr = strings.NewReader(input), stdout, stderr
	fleetWalletIsTerminal = func() bool { return false }
	t.Cleanup(func() {
		fleetWalletStdin, fleetWalletStdout, fleetWalletStderr = prevIn, prevOut, prevErr
		fleetWalletIsTerminal = prevTerm
	})
	return stdout, stderr
}

func fleetWalletTestPinnedState(t *testing.T, dir, clientId, networkId, address string) {
	t.Helper()
	key, err := sdk.ParseColdkeyAddress(address)
	if err != nil {
		t.Fatal(err)
	}
	hash, err := sdk.HashColdkey(key)
	if err != nil {
		t.Fatal(err)
	}
	raw, err := json.Marshal(map[string]any{
		"schema":             "urnetwork-fleet-device-state-v1",
		"network_id":         networkId,
		"client_id":          clientId,
		"coldkey_hash":       hash,
		"consent_generation": 1,
	})
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, fleetBindingDirName, clientId+".json")
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, raw, 0600); err != nil {
		t.Fatal(err)
	}
}

// Set, status, check and clear work on the salted hash only, and an address is
// never accepted as a command line argument.
func TestFleetWalletSetCheckStatusClear(t *testing.T) {
	const (
		addrA = "0x" + "1111111111111111111111111111111111111111111111111111111111111111"
		addrB = "0x" + "2222222222222222222222222222222222222222222222222222222222222222"
	)
	dir := t.TempDir()
	out, _ := fleetWalletTestIO(t, addrA+"\n")
	if err := cmdFleetWalletSet([]string{"--state-dir", dir}); err != nil {
		t.Fatalf("set: %v", err)
	}
	if !strings.Contains(out.String(), "saved as a salted hash") {
		t.Fatalf("set said %q", out.String())
	}
	checkPath := filepath.Join(dir, fleetBindingDirName, fleetPayoutWalletFile)
	info, err := os.Stat(checkPath)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0600 && filepath.Separator == '/' {
		t.Fatalf("mode %o", info.Mode().Perm())
	}
	raw, err := os.ReadFile(checkPath)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), addrA) || strings.Contains(string(raw), strings.TrimPrefix(addrA, "0x")) {
		t.Fatalf("saved state contains the plain address: %s", raw)
	}
	loaded := &sdk.SaltedColdkeyHash{}
	if err := json.Unmarshal(raw, loaded); err != nil || loaded.Validate() != nil {
		t.Fatalf("saved hash invalid: %v %v", err, loaded)
	}
	keyA, _ := sdk.ParseColdkeyAddress(addrA)
	if !loaded.Match(keyA) {
		t.Fatal("saved hash does not match the address")
	}

	out, _ = fleetWalletTestIO(t, "")
	if err := cmdFleetWalletStatus([]string{"--state-dir", dir}); err != nil {
		t.Fatalf("status: %v", err)
	}
	if !strings.Contains(out.String(), "set (salted hash)") || strings.Contains(out.String(), addrA) {
		t.Fatalf("status said %q", out.String())
	}

	out, _ = fleetWalletTestIO(t, addrA+"\n")
	if err := cmdFleetWalletCheck([]string{"--state-dir", dir}); err != nil {
		t.Fatalf("check match: %v", err)
	}
	if !strings.Contains(out.String(), "MATCH") || strings.Contains(out.String(), addrA) {
		t.Fatalf("check said %q", out.String())
	}

	out, _ = fleetWalletTestIO(t, addrB+"\n")
	err = cmdFleetWalletCheck([]string{"--state-dir", dir})
	if err == nil || !strings.Contains(err.Error(), "does not match") {
		t.Fatalf("expected mismatch error, got %v", err)
	}
	if !strings.Contains(out.String(), "MISMATCH") || strings.Contains(out.String(), addrA) || strings.Contains(out.String(), addrB) {
		t.Fatalf("check mismatch said %q", out.String())
	}

	if err := cmdFleetWalletClear([]string{"--state-dir", dir}); err != nil {
		t.Fatalf("clear: %v", err)
	}
	out, _ = fleetWalletTestIO(t, "")
	if err := cmdFleetWalletStatus([]string{"--state-dir", dir}); err != nil {
		t.Fatalf("status: %v", err)
	}
	if !strings.Contains(out.String(), "not set") {
		t.Fatalf("status after clear said %q", out.String())
	}
	out, _ = fleetWalletTestIO(t, "")
	if err := cmdFleetWalletClear([]string{"--state-dir", dir}); err != nil {
		t.Fatalf("second clear: %v", err)
	}
	if !strings.Contains(out.String(), "already not set") {
		t.Fatalf("second clear said %q", out.String())
	}
}

// A payout wallet address on the command line is refused before anything is
// read or written.
func TestFleetWalletRejectsAddressArgument(t *testing.T) {
	const addr = "0x" + "1111111111111111111111111111111111111111111111111111111111111111"
	dir := t.TempDir()
	fleetWalletTestIO(t, addr+"\n")
	err := cmdFleetWalletSet([]string{"--state-dir", dir, addr})
	if err == nil || !strings.Contains(err.Error(), "do not pass a payout wallet address") {
		t.Fatalf("expected the address argument refused, got %v", err)
	}
	if _, statErr := os.Stat(filepath.Join(dir, fleetBindingDirName, fleetPayoutWalletFile)); statErr == nil {
		t.Fatal("the check file was written despite the refused argument")
	}
}

// S3, adapted to sn: an operator child state folder operators/<domain> maps to
// its base, while a plain state folder named under a folder called operators
// stays its own. The tool scans both base and child fleet-binding folders.
func TestFleetWalletOperatorChildLayout(t *testing.T) {
	const (
		addr = "0x" + "3333333333333333333333333333333333333333333333333333333333333333"
		net  = "00000000-0000-0000-0000-000000000301"
	)
	base := filepath.Join(t.TempDir(), ".urnetwork")
	child := filepath.Join(base, "operators", "alpha.example")
	fleetWalletTestPinnedState(t, base, "00000000-0000-0000-0000-0000000000a1", net, addr)
	fleetWalletTestPinnedState(t, child, "00000000-0000-0000-0000-0000000000a2", net, addr)
	paths, err := listFleetStateFiles(base)
	if err != nil || len(paths) != 2 {
		t.Fatalf("expected base and child states, got %v err=%v", paths, err)
	}
	if parent, ok := operatorParentStateDir(child); !ok || parent != base {
		t.Fatalf("expected child mapped to base, got %q ok=%v", parent, ok)
	}
	standalone := filepath.Join(t.TempDir(), "operators", "bob")
	if parent, ok := operatorParentStateDir(standalone); ok || parent != "" {
		t.Fatalf("expected standalone folder to map nowhere, got %q ok=%v", parent, ok)
	}
	if parent, ok := operatorParentStateDir(base); ok || parent != "" {
		t.Fatalf("expected the base state dir to map nowhere, got %q ok=%v", parent, ok)
	}

	providers := filterFleetWalletProviders([]Provider{
		{StateDir: base},
		{StateDir: child, User: "urchild"},
		{StateDir: standalone, User: "urbob"},
	})
	if len(providers) != 2 || providers[0].StateDir != base || providers[1].StateDir != standalone {
		t.Fatalf("filtered providers %+v", providers)
	}

	out, _ := fleetWalletTestIO(t, addr+"\n")
	if err := cmdFleetWalletSet([]string{"--state-dir", child}); err != nil {
		t.Fatalf("set via child: %v", err)
	}
	if _, err := os.Stat(filepath.Join(base, fleetBindingDirName, fleetPayoutWalletFile)); err != nil {
		t.Fatalf("expected the check under the base state dir: %v", err)
	}
	if _, err := os.Stat(filepath.Join(child, fleetBindingDirName, fleetPayoutWalletFile)); err == nil {
		t.Fatal("the check was written under the operator child folder")
	}
	if !strings.Contains(out.String(), "2 pinned device(s) match") {
		t.Fatalf("set said %q", out.String())
	}

	// a standalone install under an operators folder keeps its own check
	standaloneDir := filepath.Join(t.TempDir(), "operators", "bob")
	if err := os.MkdirAll(standaloneDir, 0700); err != nil {
		t.Fatal(err)
	}
	fleetWalletTestIO(t, addr+"\n")
	if err := cmdFleetWalletSet([]string{"--state-dir", standaloneDir}); err != nil {
		t.Fatalf("set standalone: %v", err)
	}
	if _, err := os.Stat(filepath.Join(standaloneDir, fleetBindingDirName, fleetPayoutWalletFile)); err != nil {
		t.Fatalf("expected the standalone check in its own state dir: %v", err)
	}
}
