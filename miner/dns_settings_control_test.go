package miner

import (
	"context"
	"net"
	"net/url"
	"path/filepath"
	"slices"
	"sync"
	"testing"
	"time"

	connect "github.com/urnetwork/connect"
)

func TestDnsBackupControlKey(t *testing.T) {
	if !controlKeys["dns_backup"] {
		t.Fatal("controlKeys has no dns_backup entry")
	}
	if controlNeedsRestart("dns_backup") {
		t.Fatal("dns_backup must apply live")
	}
	if got := controlLiveDefaults["dns_backup"]; got != "on" {
		t.Fatalf("dns_backup default = %q, want on", got)
	}
	for _, value := range []string{"on", "off", "ON", "Off"} {
		if err := validateControlValue("dns_backup", value); err != nil {
			t.Errorf("dns_backup=%q rejected: %v", value, err)
		}
	}
	for _, value := range []string{"", "maybe", "1"} {
		if err := validateControlValue("dns_backup", value); err == nil {
			t.Errorf("dns_backup=%q accepted", value)
		}
	}
}

func TestDnsBackupControlSetClearLive(t *testing.T) {
	t.Cleanup(func() { connect.SetDohBackupEnabled(true) })
	state := newControlState()
	socket, cleanup := testControlSocket(t, state)
	defer cleanup()

	set := controlRequestJSON(t, socket, controlRequest{Cmd: "set", Key: "dns_backup", Value: "off"})
	if !set.OK || set.Effect != controlEffectLive || set.NeedsRestart {
		t.Fatalf("set response = %+v", set)
	}
	if connect.DohBackupEnabled() {
		t.Fatal("backups still on after set dns_backup off")
	}
	persisted, err := loadControlState()
	if err != nil {
		t.Fatal(err)
	}
	if value, ok := persisted.get("dns_backup"); !ok || value != "off" {
		t.Fatalf("persisted dns_backup = %q (found %t), want off", value, ok)
	}

	clear := controlRequestJSON(t, socket, controlRequest{Cmd: "clear", Key: "dns_backup"})
	if !clear.OK || clear.Effect != controlEffectLive || clear.NeedsRestart {
		t.Fatalf("clear response = %+v", clear)
	}
	if !connect.DohBackupEnabled() {
		t.Fatal("backups still off after clear dns_backup")
	}
}

// A persisted value is replayed in both directions, and any case of off
// turns the backups off.
func TestDnsBackupStartupReplay(t *testing.T) {
	t.Cleanup(func() { connect.SetDohBackupEnabled(true) })
	for _, tc := range []struct {
		name  string
		value string
		want  bool
	}{
		{"off", "off", false},
		{"uppercase off", "OFF", false},
		{"on", "on", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			connect.SetDohBackupEnabled(true)
			state := newControlState()
			if err := state.set("dns_backup", tc.value); err != nil {
				t.Fatal(err)
			}
			replayDnsBackupAtStartup(state)
			if got := connect.DohBackupEnabled(); got != tc.want {
				t.Fatalf("DohBackupEnabled = %t, want %t", got, tc.want)
			}
		})
	}
	connect.SetDohBackupEnabled(false)
	replayDnsBackupAtStartup(newControlState())
	if !connect.DohBackupEnabled() {
		t.Fatal("no persisted value did not restore the on default")
	}
}

func TestDnsBackupOffQueuedWhileStoppedSurvivesRestart(t *testing.T) {
	t.Cleanup(func() { connect.SetDohBackupEnabled(true) })
	home := withTempHome(t)
	writeJSONFile(t, filepath.Join(home, "pending_overrides.json"), `[{"op":"set","key":"dns_backup","value":"off"}]`)
	state := newControlState()
	mergePendingControlOverrides(state)
	replayDnsBackupAtStartup(state)
	if connect.DohBackupEnabled() {
		t.Fatal("queued off did not turn the backups off after a restart")
	}
}

// A one-shot command (auth, claim, wallet, sn-status helpers) resolves names
// before any provider run, so initTlsHelloForCommand has to apply the saved,
// queued or claimed dns_backup value too.
func TestDnsBackupCommandInitHonoursSetting(t *testing.T) {
	t.Cleanup(func() { connect.SetDohBackupEnabled(true) })
	const claimID = "00112233445566778899aabbccddeeff"
	for _, tc := range []struct {
		name   string
		state  string
		queue  string
		claim  string
		backup bool
	}{
		{name: "persisted off", state: `{"version":2,"values":{"dns_backup":"off"}}`},
		{name: "queued off", queue: `[{"op":"set","key":"dns_backup","value":"off"}]`},
		{name: "claimed off", claim: `[{"op":"set","key":"dns_backup","value":"off"}]`},
		{name: "queued clear over saved off", state: `{"version":2,"values":{"dns_backup":"off"}}`, queue: `[{"op":"clear","key":"dns_backup"}]`, backup: true},
		{name: "case-insensitive off", state: `{"version":2,"values":{"dns_backup":"OFF"}}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := withTempHome(t)
			t.Setenv("URNETWORK_TLS_HELLO", "chrome")
			t.Cleanup(connect.ResetTlsClientHelloGate)
			if tc.state != "" {
				writeJSONFile(t, filepath.Join(dir, "provider_state.json"), tc.state)
			}
			if tc.queue != "" {
				writeJSONFile(t, filepath.Join(dir, "pending_overrides.json"), tc.queue)
			}
			if tc.claim != "" {
				writeJSONFile(t, controlClaimPath(dir, 1, claimID), tc.claim)
			}
			connect.SetDohBackupEnabled(true)
			initTlsHelloForCommand()
			if got := connect.DohBackupEnabled(); got != tc.backup {
				t.Fatalf("DohBackupEnabled after command init = %t, want %t", got, tc.backup)
			}
		})
	}
}

// The shipped IPv4 backup DoH servers.
var shippedDnsBackupHosts = []string{"223.5.5.5", "1.12.12.12", "77.88.8.8", "86.54.11.100", "94.140.14.140"}

func dnsBackupHosts(t *testing.T, rawUrls []string) []string {
	t.Helper()
	hosts := make([]string, 0, len(rawUrls))
	for _, raw := range rawUrls {
		u, err := url.Parse(raw)
		if err != nil {
			t.Fatal(err)
		}
		hosts = append(hosts, u.Hostname())
	}
	return hosts
}

// firstShippedLookup runs one lookup on the shipped DoH defaults with a dialer
// that records every host and refuses every connection, and returns the hosts
// dialed. No packet leaves the test.
func firstShippedLookup(t *testing.T) []string {
	t.Helper()
	settings := connect.DefaultDohSettings()
	settings.Log = connect.NewNoopLogger()
	settings.IpVersion = 4
	settings.DohServerStagger = 0
	settings.RequestTimeout = 2 * time.Second
	resolver := *connect.DefaultDnsResolverSettings()
	resolver.EnableRemoteDoh = true
	resolver.EnableLocalDns = false
	resolver.LocalDnsIpv4 = nil
	resolver.LocalDnsIpv6 = nil
	resolver.RemoteDnsIpv4 = nil
	resolver.RemoteDnsIpv6 = nil
	settings.DnsResolverSettings = &resolver

	var mu sync.Mutex
	dialed := []string{}
	settings.DialContextSettings = &connect.DialContextSettings{
		DialContext: func(ctx context.Context, network, address string) (net.Conn, error) {
			host, _, err := net.SplitHostPort(address)
			if err != nil {
				host = address
			}
			mu.Lock()
			dialed = append(dialed, host)
			mu.Unlock()
			return nil, net.ErrClosed
		},
	}
	cache := connect.NewDohCache(settings)
	defer cache.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	cache.Query(ctx, "A", "dns-backup-test.example")
	mu.Lock()
	defer mu.Unlock()
	return slices.Clone(dialed)
}

func allHostsDialed(dialed, hosts []string) bool {
	for _, host := range hosts {
		if !slices.Contains(dialed, host) {
			return false
		}
	}
	return true
}

// off must turn off all five backup DoH servers before the first lookup after
// a restart.
func TestDnsBackupOffTurnsOffAllFiveBeforeFirstLookup(t *testing.T) {
	t.Cleanup(func() { connect.SetDohBackupEnabled(true) })
	shipped := dnsBackupHosts(t, connect.DefaultDnsResolverSettings().BackupDohServersIpv4)
	if !slices.Equal(shipped, shippedDnsBackupHosts) {
		t.Fatalf("shipped IPv4 backups = %v, want %v", shipped, shippedDnsBackupHosts)
	}

	// Control: with the backups on, the same lookup dials all five.
	replayDnsBackupAtStartup(newControlState())
	if dialed := firstShippedLookup(t); !allHostsDialed(dialed, shipped) {
		t.Fatalf("with backups on, dialed hosts = %v, want all of %v", dialed, shipped)
	}

	// Restart with a persisted off, then the first lookup.
	state := newControlState()
	if err := state.set("dns_backup", "off"); err != nil {
		t.Fatal(err)
	}
	replayDnsBackupAtStartup(state)
	dialed := firstShippedLookup(t)
	for _, host := range shipped {
		if slices.Contains(dialed, host) {
			t.Errorf("backup %s was dialed after dns_backup off", host)
		}
	}
}
