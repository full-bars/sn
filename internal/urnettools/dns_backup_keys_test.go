package urnettools

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/urnetwork/connect"
)

func TestDnsBackupKeyAliasesAndValues(t *testing.T) {
	for _, alias := range []string{"dns-backup", "dns_backup", "DNS-Backup"} {
		got, ok := canonicalControlKey(alias)
		if !ok || got != "dns_backup" {
			t.Errorf("canonicalControlKey(%q) = %q, %v; want dns_backup", alias, got, ok)
		}
	}
	for _, value := range []string{"on", "off", "ON", "Off"} {
		if err := validateControlValue("dns_backup", value); err != nil {
			t.Errorf("dns_backup=%q: %v", value, err)
		}
	}
	for _, value := range []string{"", "maybe", "1"} {
		if err := validateControlValue("dns_backup", value); err == nil {
			t.Errorf("dns_backup=%q accepted", value)
		}
	}
	// off is a value for the backups, not a clear: a clear restores the on
	// default, so the operator's off would turn them back on.
	if treatsOffAsClear("dns_backup") {
		t.Error("treatsOffAsClear(dns_backup) = true; off must be sent as a value")
	}
	found := false
	for _, line := range setKeyHelps {
		if strings.HasPrefix(strings.TrimSpace(line), "dns-backup ") {
			found = true
		}
	}
	if !found {
		t.Error("set help has no dns-backup line")
	}
}

func TestDnsBackupSetLiveAndQueued(t *testing.T) {
	// Live path: key table, control socket request and reply, then the get
	// that reads the value back.
	dir, err := os.MkdirTemp("", "dnsbk")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	server := startMockControlServer(t, filepath.Join(dir, "provider.sock"))
	defer server.Close()
	p := Provider{StateDir: dir}

	if err := applySetOverride(p, "dns-backup", "off", false); err != nil {
		t.Fatalf("set dns-backup=off: %v", err)
	}
	server.mu.Lock()
	if len(server.requests) != 1 {
		server.mu.Unlock()
		t.Fatalf("socket saw %d requests, want 1", len(server.requests))
	}
	req := server.requests[0]
	server.mu.Unlock()
	if req.Cmd != "set" || req.Key != "dns_backup" || req.Value != "off" {
		t.Fatalf("socket request = %+v, want set dns_backup=off", req)
	}
	got, src, found, err := queryControlOverride(p, "dns_backup")
	if err != nil {
		t.Fatal(err)
	}
	if !found || got != "off" || src != "socket" {
		t.Fatalf("get dns_backup = (%q, %q, %v), want (off, socket, true)", got, src, found)
	}

	// Provider stopped: the same value must be queued as a set, not a clear.
	dir2 := t.TempDir()
	p2 := Provider{StateDir: dir2}
	if err := applySetOverride(p2, "dns-backup", "off", false); err != nil {
		t.Fatalf("queued set dns-backup=off: %v", err)
	}
	data, err := os.ReadFile(filepath.Join(dir2, "pending_overrides.json"))
	if err != nil {
		t.Fatalf("read queued overrides: %v", err)
	}
	var ops []pendingOp
	if err := json.Unmarshal(data, &ops); err != nil {
		t.Fatalf("parse queued overrides: %v", err)
	}
	if len(ops) != 1 || ops[0].Op != "set" || ops[0].Key != "dns_backup" || ops[0].Value != "off" {
		t.Fatalf("queued ops = %+v, want one set dns_backup=off", ops)
	}
}

// sn-status builds its own connect strategy outside a provider, so it has to
// apply the provider's dns_backup setting before that strategy asks a backup
// DoH server anything.
func TestFetchSnStatusHonorsDnsBackupOff(t *testing.T) {
	dir := snStatusStateDir(t)
	if err := os.WriteFile(filepath.Join(dir, "provider_state.json"),
		[]byte(`{"version":2,"values":{"dns_backup":"off"}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	origAPI := newSnStatusAPI
	t.Cleanup(func() {
		newSnStatusAPI = origAPI
		connect.SetDohBackupEnabled(true)
	})
	seen := false
	newSnStatusAPI = func(context.Context, string, string, string) snStatusAPI {
		seen = true
		if connect.DohBackupEnabled() {
			t.Error("sn-status built its strategy with backups on while dns_backup is off")
		}
		return healthySnStatusMock()
	}
	connect.SetDohBackupEnabled(true)
	info, err := FetchSnStatus(Provider{Unit: "test.service", StateDir: dir})
	if err != nil {
		t.Fatalf("FetchSnStatus: %v", err)
	}
	if info == nil {
		t.Fatal("FetchSnStatus returned no info")
	}
	if !seen {
		t.Fatalf("sn-status test never reached the API seam; the setting was not applied before strategy build")
	}
}

// When the saved setting cannot be read, sn-status keeps the default on and
// warns instead of silently ignoring the error.
func TestFetchSnStatusWarnsWhenDnsBackupSettingUnreadable(t *testing.T) {
	dir := snStatusStateDir(t)
	if err := os.WriteFile(filepath.Join(dir, "provider_state.json"), []byte("{broken"), 0o600); err != nil {
		t.Fatal(err)
	}
	origAPI := newSnStatusAPI
	t.Cleanup(func() {
		newSnStatusAPI = origAPI
		connect.SetDohBackupEnabled(true)
	})
	newSnStatusAPI = func(context.Context, string, string, string) snStatusAPI {
		if !connect.DohBackupEnabled() {
			t.Error("sn-status turned backups off while dns_backup could not be read")
		}
		return healthySnStatusMock()
	}
	connect.SetDohBackupEnabled(true)
	info, err := FetchSnStatus(Provider{Unit: "test.service", StateDir: dir})
	if err != nil {
		t.Fatalf("FetchSnStatus: %v", err)
	}
	if info == nil {
		t.Fatal("FetchSnStatus returned no info")
	}
	if !strings.Contains(info.Error, "dns_backup setting could not be read") {
		t.Fatalf("warning missing from info.Error: %q", info.Error)
	}
}
