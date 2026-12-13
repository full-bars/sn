package miner

import (
	"bufio"
	"context"
	"encoding/json"
	"net"
	"os"
	"path/filepath"
	"runtime/debug"
	"strings"
	"testing"
	"time"
)

// testControlSocket starts the control socket in a fresh state directory and
// returns the path plus a cleanup.
func testControlSocket(t *testing.T, state *controlState) (string, func()) {
	t.Helper()
	dir := shortStateDir(t)
	t.Setenv("URNETWORK_STATE_DIR", dir)
	ctx, cancel := context.WithCancel(context.Background())
	cleanup, err := startControlSocket(ctx, state)
	if err != nil {
		cancel()
		t.Fatalf("startControlSocket: %v", err)
	}
	path, err := controlSocketPath()
	if err != nil {
		cancel()
		t.Fatalf("controlSocketPath: %v", err)
	}
	return path, func() {
		cleanup()
		cancel()
	}
}

// controlExchange sends raw bytes and returns the one response line.
func controlExchange(t *testing.T, path, raw string) string {
	t.Helper()
	conn, err := net.Dial("unix", path)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	defer conn.Close()
	if _, err := conn.Write([]byte(raw + "\n")); err != nil {
		t.Fatalf("write: %v", err)
	}
	conn.SetReadDeadline(time.Now().Add(5 * time.Second))
	line, err := bufio.NewReader(conn).ReadString('\n')
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	if !strings.HasSuffix(line, "\n") {
		t.Fatalf("response is not newline-terminated: %q", line)
	}
	if strings.Count(line, "\n") != 1 {
		t.Fatalf("response is not one line: %q", line)
	}
	return strings.TrimSuffix(line, "\n")
}

func controlRequestJSON(t *testing.T, path string, req controlRequest) controlResponse {
	t.Helper()
	data, err := json.Marshal(req)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	line := controlExchange(t, path, string(data))
	var resp controlResponse
	if err := json.Unmarshal([]byte(line), &resp); err != nil {
		t.Fatalf("unmarshal response %q: %v", line, err)
	}
	return resp
}

func TestControlSocketSetGetClearRoundTrip(t *testing.T) {
	state := newControlState()
	path, cleanup := testControlSocket(t, state)
	defer cleanup()

	resp := controlRequestJSON(t, path, controlRequest{Cmd: "set", Key: "proxy_url_max", Value: "42", V: 1})
	if !resp.OK {
		t.Fatalf("set failed: %s", resp.Error)
	}
	if resp.Version != 1 {
		t.Fatalf("protocol version not echoed: %d", resp.Version)
	}
	if resp.NeedsRestart {
		t.Fatalf("proxy_url_max is a live key; needs_restart must be false")
	}

	resp = controlRequestJSON(t, path, controlRequest{Cmd: "get", Key: "proxy_url_max"})
	if !resp.OK || !resp.Found || resp.Value != "42" {
		t.Fatalf("get after set = %+v", resp)
	}

	// The value is persisted in the provider_state.json v2 envelope.
	statePath, err := controlStatePath()
	if err != nil {
		t.Fatalf("controlStatePath: %v", err)
	}
	data, err := os.ReadFile(statePath)
	if err != nil {
		t.Fatalf("read state: %v", err)
	}
	var envelope controlStateEnvelope
	if err := json.Unmarshal(data, &envelope); err != nil {
		t.Fatalf("parse state: %v", err)
	}
	if envelope.Version != 2 || envelope.Values["proxy_url_max"] != "42" {
		t.Fatalf("persisted envelope = %+v", envelope)
	}

	resp = controlRequestJSON(t, path, controlRequest{Cmd: "clear", Key: "proxy_url_max"})
	if !resp.OK {
		t.Fatalf("clear failed: %s", resp.Error)
	}
	resp = controlRequestJSON(t, path, controlRequest{Cmd: "get", Key: "proxy_url_max"})
	if !resp.OK || resp.Found {
		t.Fatalf("get after clear = %+v", resp)
	}
}

func TestControlSocketRestartOnlyKeyReportsRestart(t *testing.T) {
	state := newControlState()
	path, cleanup := testControlSocket(t, state)
	defer cleanup()

	// profile has no live consumer in the miner: it must persist and tell the
	// operator a restart is required.
	resp := controlRequestJSON(t, path, controlRequest{Cmd: "set", Key: "profile", Value: "eco"})
	if !resp.OK {
		t.Fatalf("set profile failed: %s", resp.Error)
	}
	if !resp.NeedsRestart {
		t.Fatalf("profile must report needs_restart")
	}
	// v4 canonicalizes to turbo-v4.
	resp = controlRequestJSON(t, path, controlRequest{Cmd: "set", Key: "profile", Value: "v4"})
	if !resp.OK {
		t.Fatalf("set profile v4 failed: %s", resp.Error)
	}
	resp = controlRequestJSON(t, path, controlRequest{Cmd: "get", Key: "profile"})
	if resp.Value != "turbo-v4" {
		t.Fatalf("profile alias not canonicalized: %q", resp.Value)
	}
}

// A key the miner accepts for compatibility only must not advertise a live
// effect or a restart effect: neither one changes anything.
func TestControlSocketNoEffectKeyReportsNoEffect(t *testing.T) {
	state := newControlState()
	path, cleanup := testControlSocket(t, state)
	defer cleanup()

	// h3_datagram* belong in this list: the side-effect arm answers them
	// through the same no-effect branch, so a case of their own would
	// intercept them and leave that branch unreachable. A regression that
	// reintroduces one shows up here as an effect change instead of as
	// silently unreachable code.
	for _, tc := range []struct{ key, value string }{
		{"node_name", "nyc-1"},
		{"ip_version", "ipv4"},
		{"h3_datagram", "on"},
		{"h3_datagram_send", "on"},
	} {
		resp := controlRequestJSON(t, path, controlRequest{Cmd: "set", Key: tc.key, Value: tc.value})
		if !resp.OK {
			t.Fatalf("set %s failed: %s", tc.key, resp.Error)
		}
		if resp.NeedsRestart {
			t.Fatalf("%s must not report needs_restart: a restart does not apply it either", tc.key)
		}
		if resp.Effect != controlEffectNone {
			t.Fatalf("%s effect = %q, want %q", tc.key, resp.Effect, controlEffectNone)
		}
		resp = controlRequestJSON(t, path, controlRequest{Cmd: "clear", Key: tc.key})
		if !resp.OK || resp.NeedsRestart || resp.Effect != controlEffectNone {
			t.Fatalf("clear %s = %+v, want ok with no effect and no restart", tc.key, resp)
		}
	}

	// profile/ramlogs are read at startup, so they are restart, not none.
	resp := controlRequestJSON(t, path, controlRequest{Cmd: "set", Key: "profile", Value: "eco"})
	if !resp.NeedsRestart || resp.Effect != controlEffectRestart {
		t.Fatalf("profile = %+v, want restart effect", resp)
	}

	// A live key stays live.
	resp = controlRequestJSON(t, path, controlRequest{Cmd: "set", Key: "proxy_url_max", Value: "42"})
	if resp.NeedsRestart || resp.Effect != controlEffectLive {
		t.Fatalf("proxy_url_max = %+v, want live effect", resp)
	}
}

func TestControlSocketValidationAndCaps(t *testing.T) {
	state := newControlState()
	path, cleanup := testControlSocket(t, state)
	defer cleanup()

	// Unknown key and unknown command are structured errors.
	if resp := controlRequestJSON(t, path, controlRequest{Cmd: "get", Key: "nope"}); resp.OK {
		t.Fatalf("unknown key accepted")
	}
	if resp := controlRequestJSON(t, path, controlRequest{Cmd: "frobnicate"}); resp.OK {
		t.Fatalf("unknown command accepted")
	}

	// A set value over 4 KiB is refused before any state change.
	big := strings.Repeat("x", maxControlSetValue+1)
	resp := controlRequestJSON(t, path, controlRequest{Cmd: "set", Key: "node_name", Value: big})
	if resp.OK || !strings.Contains(resp.Error, "4 KiB") {
		t.Fatalf("oversized set = %+v", resp)
	}

	// Server-side validation mirrors the client grammar.
	for _, tc := range []struct {
		key, value string
	}{
		{"proxy_url_refresh", "1s"},
		{"proxy_dead_cleanup_scope", "sometimes"},
		{"metrics", "maybe"},
		{"hot_restart", "sure"},
		{"node_name", "bad\nname"},
	} {
		r := controlRequestJSON(t, path, controlRequest{Cmd: "set", Key: tc.key, Value: tc.value})
		if r.OK {
			t.Fatalf("invalid %s=%q accepted", tc.key, tc.value)
		}
	}

	// Version negotiation: a newer protocol version is rejected with the
	// supported version echoed.
	resp = controlRequestJSON(t, path, controlRequest{Cmd: "status", V: 2})
	if resp.OK || resp.Error != "unsupported_version" || resp.Version != 1 {
		t.Fatalf("version negotiation = %+v", resp)
	}
}

func TestControlSocketVersionStatusHistoryShutdown(t *testing.T) {
	state := newControlState()
	path, cleanup := testControlSocket(t, state)
	defer cleanup()

	resp := controlRequestJSON(t, path, controlRequest{Cmd: "version"})
	if !resp.OK || resp.BuildVersion == "" {
		t.Fatalf("version = %+v", resp)
	}

	// A set records a history entry; history returns it newest-first.
	if r := controlRequestJSON(t, path, controlRequest{Cmd: "set", Key: "metrics", Value: "off"}); !r.OK {
		t.Fatalf("set metrics off failed: %s", r.Error)
	}
	resp = controlRequestJSON(t, path, controlRequest{Cmd: "history", Limit: 10})
	if !resp.OK || len(resp.Entries) == 0 {
		t.Fatalf("history = %+v", resp)
	}
	if resp.Entries[0].Cmd != "set" || resp.Entries[0].Key != "metrics" {
		t.Fatalf("newest history entry = %+v", resp.Entries[0])
	}

	// status reports the full key surface and the persisted value.
	resp = controlRequestJSON(t, path, controlRequest{Cmd: "status"})
	if !resp.OK {
		t.Fatalf("status failed: %s", resp.Error)
	}
	if len(resp.Settings) != len(controlKeys) {
		t.Fatalf("status has %d settings, want %d", len(resp.Settings), len(controlKeys))
	}
	if got := resp.Settings["metrics"].Value; got != "off" {
		t.Fatalf("status metrics = %q", got)
	}

	// ledger on a state directory with no autopilot ledger is an empty list.
	resp = controlRequestJSON(t, path, controlRequest{Cmd: "ledger"})
	if !resp.OK || resp.Value != "[]" {
		t.Fatalf("ledger = %+v", resp)
	}

	// shutdown invokes the configured function.
	shutdown := make(chan struct{})
	state.shutdownFn = func() { close(shutdown) }
	resp = controlRequestJSON(t, path, controlRequest{Cmd: "shutdown"})
	if !resp.OK {
		t.Fatalf("shutdown = %+v", resp)
	}
	select {
	case <-shutdown:
	case <-time.After(3 * time.Second):
		t.Fatalf("shutdown function not called")
	}
}

func TestControlSocketFileMode(t *testing.T) {
	state := newControlState()
	path, cleanup := testControlSocket(t, state)
	defer cleanup()

	info, err := os.Stat(path)
	if err != nil {
		t.Fatalf("stat socket: %v", err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Fatalf("socket mode = %o, want 600", info.Mode().Perm())
	}
}

func TestControlSocketDoesNotStealLiveListener(t *testing.T) {
	state := newControlState()
	path, cleanup := testControlSocket(t, state)
	defer cleanup()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	second := newControlState()
	secondCleanup, err := startControlSocket(ctx, second)
	if err != nil {
		t.Fatal(err)
	}
	secondCleanup()
	resp := controlRequestJSON(t, path, controlRequest{Cmd: "set", Key: "node_name", Value: "holder"})
	if !resp.OK {
		t.Fatalf("holder lost socket: %+v", resp)
	}
	if _, ok := second.get("node_name"); ok {
		t.Fatal("second provider served request")
	}
}

func TestRemoveStaleSocket(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "provider.sock")

	// A missing file is fine.
	if err := removeStaleSocket(path); err != nil {
		t.Fatalf("missing socket: %v", err)
	}
	// A leftover file with nothing listening is removed.
	if err := os.WriteFile(path, []byte("stale"), 0o600); err != nil {
		t.Fatalf("write stale: %v", err)
	}
	if err := removeStaleSocket(path); err != nil {
		t.Fatalf("stale socket: %v", err)
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("stale socket file still present")
	}
}

func TestWriteControlResponseRefusesOversize(t *testing.T) {
	server, client := net.Pipe()
	defer server.Close()
	defer client.Close()

	go writeControlResponse(server, controlResponse{OK: true, Value: strings.Repeat("x", maxControlResponseBytes+64)})

	client.SetReadDeadline(time.Now().Add(5 * time.Second))
	line, err := bufio.NewReader(client).ReadString('\n')
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	if len(line) > maxControlResponseBytes {
		t.Fatalf("oversized response was written (%d bytes)", len(line))
	}
	var resp controlResponse
	if err := json.Unmarshal([]byte(strings.TrimSuffix(line, "\n")), &resp); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if resp.OK || !strings.Contains(resp.Error, "response too large") {
		t.Fatalf("oversize handling = %+v", resp)
	}
}

func TestMergePendingControlOverrides(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("URNETWORK_STATE_DIR", dir)

	state := newControlState()
	state.setWithValue("gogc", "50", SourceSocket)
	queue := `[{"op":"set","key":"proxy_url_max","value":"7"},{"op":"clear","key":"gogc"}]`
	if err := os.WriteFile(filepath.Join(dir, "pending_overrides.json"), []byte(queue), 0o600); err != nil {
		t.Fatalf("write queue: %v", err)
	}
	mergePendingControlOverrides(state)

	if v, ok := state.get("proxy_url_max"); !ok || v != "7" {
		t.Fatalf("pending set not applied: %q %v", v, ok)
	}
	if _, ok := state.get("gogc"); ok {
		t.Fatalf("pending clear not applied")
	}
	if _, err := os.Stat(filepath.Join(dir, "pending_overrides.json")); !os.IsNotExist(err) {
		t.Fatalf("pending queue not removed")
	}
}

// A value the socket would refuse must not enter the state through the queue:
// urnet-tools accepts h3 "auto" while the provider is stopped, and get would
// then report a setting that resolveH3Mode silently ignores.
func TestMergePendingControlOverridesSkipsInvalidValues(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("URNETWORK_STATE_DIR", dir)

	state := newControlState()
	queue := `[{"op":"set","key":"h3","value":"auto"},` +
		`{"op":"set","key":"node_name","value":""},` +
		`{"op":"set","key":"gogc","value":"-5"},` +
		`{"op":"set","key":"proxy_url_max","value":"7"}]`
	if err := os.WriteFile(filepath.Join(dir, "pending_overrides.json"), []byte(queue), 0o600); err != nil {
		t.Fatalf("write queue: %v", err)
	}
	mergePendingControlOverrides(state)

	for _, key := range []string{"h3", "node_name", "gogc"} {
		if v, ok := state.get(key); ok {
			t.Fatalf("invalid pending %s=%q was applied", key, v)
		}
	}
	if v, ok := state.get("proxy_url_max"); !ok || v != "7" {
		t.Fatalf("valid pending set lost: %q %v", v, ok)
	}
}

func TestHotRestartEnabledResolution(t *testing.T) {
	state := newControlState()
	saved := globalControlState
	globalControlState = state
	defer func() { globalControlState = saved }()

	t.Setenv("URNETWORK_HOT_RESTART", "")
	if !hotRestartEnabled() {
		t.Fatalf("default must be on")
	}
	t.Setenv("URNETWORK_HOT_RESTART", "0")
	if hotRestartEnabled() {
		t.Fatalf("URNETWORK_HOT_RESTART=0 must disable")
	}
	state.setWithValue("hot_restart", "on", SourceSocket)
	if !hotRestartEnabled() {
		t.Fatalf("persisted hot_restart=on must beat the env var")
	}
	state.setWithValue("hot_restart", "off", SourceSocket)
	if hotRestartEnabled() {
		t.Fatalf("persisted hot_restart=off must disable")
	}
}

func TestDialControlSocketRoundTrip(t *testing.T) {
	state := newControlState()
	_, cleanup := testControlSocket(t, state)
	defer cleanup()

	resp, err := dialControlSocket(controlRequest{Cmd: "version"})
	if err != nil {
		t.Fatalf("dialControlSocket: %v", err)
	}
	if !resp.OK || resp.BuildVersion == "" {
		t.Fatalf("dial version = %+v", resp)
	}
}

// Clearing gomemlimit or gogc is documented as back to the startup default.
// The default is the limit the plan or tier installed, so the clear must
// restore it rather than hand the runtime "unlimited" and GOGC 100.
func TestClearGoRuntimeKeysRestoresStartupValues(t *testing.T) {
	liveTuningBaseline = liveTuningBaselineState{}
	startLimit := debug.SetMemoryLimit(512 << 20)
	startGC := debug.SetGCPercent(40)
	defer func() {
		debug.SetMemoryLimit(startLimit)
		debug.SetGCPercent(startGC)
		liveTuningBaseline = liveTuningBaselineState{}
	}()

	for _, kv := range [][2]string{{"gomemlimit", "1GiB"}, {"gogc", "250"}} {
		if err := applyControlLiveSideEffect(kv[0], kv[1]); err != nil {
			t.Fatalf("set %s: %v", kv[0], err)
		}
	}
	if got := debug.SetMemoryLimit(-1); got != 1<<30 {
		t.Fatalf("memory limit after set = %d", got)
	}

	for _, key := range []string{"gomemlimit", "gogc"} {
		if err := applyControlLiveDefault(key); err != nil {
			t.Fatalf("clear %s: %v", key, err)
		}
	}
	if got := debug.SetMemoryLimit(-1); got != 512<<20 {
		t.Fatalf("clear gomemlimit left limit %d, want the startup 512 MiB", got)
	}
	if got := debug.SetGCPercent(40); got != 40 {
		t.Fatalf("clear gogc left GOGC %d, want the startup 40", got)
	}
}

// TestControlSocketCarrierSettings validates and persists the three
// extender UDP carrier settings. They are on/off only and survive a reload
// of the control state, so a disabled carrier stays disabled across a
// provider restart.
func TestControlSocketCarrierSettings(t *testing.T) {
	state := newControlState()
	path, cleanup := testControlSocket(t, state)
	defer cleanup()

	// Invalid values are refused before any state change.
	for _, key := range []string{"extender_udp443", "extender_udp4053", "extender_udp53"} {
		r := controlRequestJSON(t, path, controlRequest{Cmd: "set", Key: key, Value: "invalid"})
		if r.OK {
			t.Fatalf("%s accepted invalid", key)
		}
	}

	// on and off both validate and persist.
	for _, key := range []string{"extender_udp443", "extender_udp4053", "extender_udp53"} {
		for _, value := range []string{"on", "off"} {
			r := controlRequestJSON(t, path, controlRequest{Cmd: "set", Key: key, Value: value})
			if !r.OK {
				t.Fatalf("set %s=%s: %s", key, value, r.Error)
			}
			g := controlRequestJSON(t, path, controlRequest{Cmd: "get", Key: key})
			if !g.OK || !g.Found || g.Value != value {
				t.Fatalf("get %s after set %s = %+v", key, value, g)
			}
		}
	}

	// The persisted v2 envelope carries every carrier setting.
	statePath, err := controlStatePath()
	if err != nil {
		t.Fatalf("controlStatePath: %v", err)
	}
	data, err := os.ReadFile(statePath)
	if err != nil {
		t.Fatalf("read state: %v", err)
	}
	var envelope controlStateEnvelope
	if err := json.Unmarshal(data, &envelope); err != nil {
		t.Fatalf("parse state: %v", err)
	}
	for _, key := range []string{"extender_udp443", "extender_udp4053", "extender_udp53"} {
		if envelope.Values[key] != "off" {
			t.Fatalf("%s = %q, want \"off\"", key, envelope.Values[key])
		}
	}

	// A reload of the control state from disk keeps the values.
	reloaded, err := loadControlState()
	if err != nil {
		t.Fatalf("loadControlState: %v", err)
	}
	for _, key := range []string{"extender_udp443", "extender_udp4053", "extender_udp53"} {
		v, found := reloaded.get(key)
		if !found || v != "off" {
			t.Fatalf("%s = %q, %v after reload", key, v, found)
		}
	}
}
