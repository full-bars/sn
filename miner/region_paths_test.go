package miner

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/urnetwork/connect"

	"github.com/urfoundation/sn/operatorlist"
)

// writeRegionFile puts one control file in a temporary state directory.
func writeRegionFile(t *testing.T, dir string, file string, data string) {
	t.Helper()
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, file), []byte(data), 0600); err != nil {
		t.Fatal(err)
	}
}

// startRegionProvider is the settings part of a provide start.
func startRegionProvider(t *testing.T, shared bool) *controlState {
	t.Helper()
	state, err := loadControlState()
	if err != nil {
		state = newControlState()
	}
	prepareStartupOverrides(state, err, shared)
	applyConnectionPolicy(state, shared)
	return state
}

func resetRegionPolicy(t *testing.T) {
	t.Helper()
	reset := func() {
		followStoredRegion.Store(false)
		appliedRegion.Store(nil)
		connect.SetIngressSource(nil)
		_ = connect.SetIngressCountryCode("")
		globalConnectionRecovery.SetEnabled(false)
	}
	reset()
	t.Cleanup(reset)
}

// regionStateDir gives the test a fresh state directory (URNETWORK_STATE_DIR).
func regionStateDir(t *testing.T) string {
	t.Helper()
	dir := filepath.Join(t.TempDir(), ".urnetwork")
	t.Setenv("URNETWORK_STATE_DIR", dir)
	return dir
}

// A setting that cannot be read is never "off", in a command, at a start, and
// at every later start. The provider still starts.
func TestRegionUnreadableSettings(t *testing.T) {
	for _, tc := range []struct{ name, file, data string }{
		{"damaged state", "provider_state.json", "{"},
		{"empty state", "provider_state.json", ""},
		{"value of a newer build", "provider_state.json", `{"version":2,"values":{"connection_region":"bad"}}`},
		{"null value", "provider_state.json", `{"connection_region":null}`},
		{"damaged queue", "pending_overrides.json", "{"},
		{"empty queue", "pending_overrides.json", ""},
		{"bad queued value", "pending_overrides.json", `[{"key":"connection_region","op":"set","value":"bad"}]`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			resetRegionPolicy(t)
			dir := regionStateDir(t)
			writeRegionFile(t, dir, tc.file, tc.data)
			initTlsHelloForCommand()
			if connect.IngressCountryCode() != unknownRegion || globalConnectionRecovery.Enabled() {
				t.Fatal("unsafe command policy")
			}
			for start := range 3 {
				state := startRegionProvider(t, false)
				if code := connect.IngressCountryCode(); code != unknownRegion {
					t.Fatalf("start %d: region %q", start, code)
				}
				// another setting must not lose it
				_ = state.set("node_name", "test")
				if err := state.persist(); err != nil {
					t.Fatal(err)
				}
			}
		})
	}
}

// The operator's next choice ends the doubt, also when it was queued.
func TestRegionUnreadableStateTakesAQueuedChoice(t *testing.T) {
	for queued, want := range map[string]string{
		`[{"key":"connection_region","op":"clear"}]`:            "",
		`[{"key":"connection_region","op":"set","value":"ru"}]`: "ru",
	} {
		resetRegionPolicy(t)
		dir := regionStateDir(t)
		writeRegionFile(t, dir, "provider_state.json", "{")
		writeRegionFile(t, dir, "pending_overrides.json", queued)
		if code := storedConnectionRegion(dir); code != want {
			t.Errorf("command: %q, want %q", code, want)
		}
		startRegionProvider(t, false)
		if code := connect.IngressCountryCode(); code != want {
			t.Errorf("start: %q, want %q", code, want)
		}
	}
}

// Damage that says nothing about the region leaves a node without one on the
// host resolver, as before this feature.
func TestRegionOffIgnoresUnrelatedQueueDamage(t *testing.T) {
	for file, data := range map[string]string{
		"pending_overrides.claimed.00000000000000000001.0123456789abcdef0123456789abcdef": "{",
		"pending_overrides.claimed.junk": "{",
		"pending_overrides.json":         `[{"key":"no_such_key","op":"set","value":"x"},{"key":"node_name","op":"bad"}]`,
	} {
		resetRegionPolicy(t)
		dir := regionStateDir(t)
		writeRegionFile(t, dir, file, data)
		if code := storedConnectionRegion(dir); code != "" {
			t.Errorf("%s: command region %q", file, code)
		}
		startRegionProvider(t, false)
		if code := connect.IngressCountryCode(); code != "" {
			t.Errorf("%s: region %q", file, code)
		}
	}
}

// A queued withdrawal that cannot be read ends the permission.
func TestRecoveryUnreadableWithdrawal(t *testing.T) {
	resetRegionPolicy(t)
	dir := regionStateDir(t)
	writeRegionFile(t, dir, "provider_state.json", `{"version":2,"values":{"connection_recovery":"on"}}`)
	startRegionProvider(t, false)
	if !globalConnectionRecovery.Enabled() {
		t.Fatal("the stored permission was not applied")
	}
	writeRegionFile(t, dir, "pending_overrides.json", `[{"key":"connection_recovery","op":"set","value":"of`)
	startRegionProvider(t, false)
	if globalConnectionRecovery.Enabled() {
		t.Fatal("the permission outlived a change that could not be read")
	}
}

// With no region, neither side of a takeover leaves the host resolver.
func TestRegionOffHandoffKeepsTheHostResolver(t *testing.T) {
	resetRegionPolicy(t)
	regionStateDir(t)
	parent := startRegionProvider(t, false)
	if err := parent.persist(); err != nil {
		t.Fatal(err)
	}
	parent.setHandoff(true)
	if code := connect.IngressCountryCode(); code != "" {
		t.Fatalf("retiring parent: %q", code)
	}
	startRegionProvider(t, true)
	if code := connect.IngressCountryCode(); code != "" {
		t.Fatalf("candidate: %q", code)
	}
}

// While two processes share the settings, a new region counts at once, a stored
// permission does not, and the retiring one accepts no change of either.
func TestRegionHandoff(t *testing.T) {
	resetRegionPolicy(t)
	regionStateDir(t)
	owner := newControlState()
	_ = owner.set(connectionRecoveryKey, "on")
	if err := owner.persist(); err != nil {
		t.Fatal(err)
	}
	startRegionProvider(t, true)
	if connect.IngressCountryCode() != "" || globalConnectionRecovery.Enabled() {
		t.Fatal("candidate policy")
	}
	_ = owner.set(connectionRegionKey, "cn")
	if err := owner.persist(); err != nil {
		t.Fatal(err)
	}
	if code := connect.IngressCountryCode(); code != "cn" {
		t.Fatalf("the candidate kept an old region: %q", code)
	}
	owner.setHandoff(true)
	for _, request := range []controlRequest{
		{Cmd: "set", Key: connectionRecoveryKey, Value: "off"},
		{Cmd: "clear", Key: connectionRegionKey},
	} {
		if handleControlRequest(owner, request).OK {
			t.Fatalf("the retiring parent accepted %+v", request)
		}
	}
	// a queued value that another command drains does not bring it back
	_ = applyControlLiveSideEffect(connectionRecoveryKey, "on")
	if globalConnectionRecovery.Enabled() {
		t.Fatal("the permission came back in the retiring parent")
	}
	// an abandoned takeover gives the settings back
	owner.setHandoff(false)
	if connect.IngressCountryCode() != "cn" || !globalConnectionRecovery.Enabled() {
		t.Fatal("the parent did not take its settings back")
	}
	if !handleControlRequest(owner, controlRequest{Cmd: "set", Key: connectionRecoveryKey, Value: "off"}).OK || globalConnectionRecovery.Enabled() {
		t.Fatal("the permission stayed on")
	}
}

// An --all-operators child has its own state directory. The base region covers
// it live, its own region wins, and the base permission does not reach it.
func TestRegionReachesOperatorChildren(t *testing.T) {
	resetRegionPolicy(t)
	base := filepath.Join(t.TempDir(), ".urnetwork")
	writeRegionFile(t, base, "provider_state.json", `{"version":2,"values":{"connection_recovery":"on"}}`)
	child := operatorlist.DomainStateDir(base, "operator.example")
	t.Setenv("URNETWORK_STATE_DIR", child)
	state := startRegionProvider(t, false)
	if code := connect.IngressCountryCode(); code != "" {
		t.Fatalf("region %q with none set", code)
	}
	if globalConnectionRecovery.Enabled() {
		t.Fatal("the base permission reached a child")
	}
	// urnet-tools queues on the base install, which has no control socket
	writeRegionFile(t, base, "pending_overrides.json", `[{"key":"connection_region","op":"set","value":"ir"}]`)
	if code := connect.IngressCountryCode(); code != "ir" {
		t.Fatalf("base region: %q", code)
	}
	if !handleControlRequest(state, controlRequest{Cmd: "set", Key: connectionRegionKey, Value: "cn"}).OK || connect.IngressCountryCode() != "cn" {
		t.Fatal("the child's own region is not used")
	}
	if !handleControlRequest(state, controlRequest{Cmd: "clear", Key: connectionRegionKey}).OK || connect.IngressCountryCode() != "ir" {
		t.Fatal("clearing the child's region dropped the base region")
	}
	writeRegionFile(t, base, "provider_state.json", "{")
	writeRegionFile(t, base, "pending_overrides.json", "[]")
	if code := connect.IngressCountryCode(); code != unknownRegion {
		t.Fatalf("unreadable base: %q", code)
	}
	var out strings.Builder
	writeRegionFile(t, base, "provider_state.json", `{"version":2,"values":{"connection_recovery":"on"}}`)
	warnOperatorChildRecovery(base, &out)
	if !strings.Contains(out.String(), "--state-dir") {
		t.Fatalf("no note on recovery: %q", out.String())
	}
}

// A candidate whose socket is still held by the parent does not consume the
// queue or take the owner policy until the socket answers.
func TestRegionCandidateWaitsForOwnership(t *testing.T) {
	resetRegionPolicy(t)
	path := setControlHome(t)
	release := holdSocket(t, path)
	defer release()
	dir := filepath.Dir(path)
	writeRegionFile(t, dir, "provider_state.json", `{"connection_recovery":"on"}`)
	writeRegionFile(t, dir, controlQueueFile, `[{"op":"set","key":"connection_region","value":"ir"}]`)
	state := startRegionProvider(t, true)
	check := func() {
		t.Helper()
		if _, err := os.Stat(filepath.Join(dir, controlQueueFile)); err != nil {
			t.Fatal(err)
		}
		if connect.IngressCountryCode() != "ir" || globalConnectionRecovery.Enabled() {
			t.Fatal("candidate took ownership")
		}
	}
	check()
	owner := &hotSwapControlSocketOwner{ctx: t.Context(), state: state}
	if err := owner.start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(owner.finish)
	check()
}

func TestRegionRetiredWriterCannotRestoreGrant(t *testing.T) {
	resetRegionPolicy(t)
	dir := regionStateDir(t)
	writeRegionFile(t, dir, "provider_state.json", `{"connection_recovery":"on"}`)
	parent := startRegionProvider(t, false)
	parent.setHandoff(true)
	writeRegionFile(t, dir, "provider_state.json", `{"connection_region":"ir","connection_recovery":"off"}`)
	for _, req := range []controlRequest{{Cmd: "get", Key: connectionRegionKey}, {Cmd: "set", Key: "node_name", Value: "late"}, {Cmd: "clear", Key: "node_name"}, {Cmd: "audit", Action: "on"}} {
		if handleControlRequest(parent, req).OK {
			t.Errorf("retired writer accepted %+v", req)
		}
	}
	got, err := loadControlState()
	if err != nil || connectionRecoveryValue(got) != "off" || connectionRegionValue(got) != "ir" {
		t.Fatal("successor settings lost", err)
	}
}

func TestRegionQueueMovesDuringRead(t *testing.T) {
	resetRegionPolicy(t)
	dir := regionStateDir(t)
	writeRegionFile(t, dir, controlQueueFile, `[{"op":"set","key":"connection_region","value":"ir"}]`)
	first := true
	code := readStoredRegion(dir, func(path string) (*controlState, error) {
		state, err := loadControlStateFrom(path)
		if first {
			first = false
			mergePendingControlOverrides(newControlState())
		}
		return state, err
	})
	if code != "ir" {
		t.Fatalf("region lost across merge: %q", code)
	}
}

// A damaged claim only decides the region while it is the newest file that
// speaks for it: an older readable op cannot hide it, a later one replaces it.
func TestRegionDamagedClaimOrder(t *testing.T) {
	for _, newest := range []string{"damaged", "valid", "queue"} {
		resetRegionPolicy(t)
		dir := regionStateDir(t)
		writeRegionFile(t, dir, "provider_state.json", `{"version":2,"values":{}}`)
		first := filepath.Base(controlClaimPath(dir, 1, "0123456789abcdef0123456789abcdef"))
		second := filepath.Base(controlClaimPath(dir, 2, "0123456789abcdef0123456789abcdef"))
		writeRegionFile(t, dir, first, `[{"op":"set","key":"connection_region","value":"off"}]`)
		want := unknownRegion
		switch newest {
		case "damaged":
			writeRegionFile(t, dir, second, `[{"op":"set","key":"connection_region","value":"ir"`)
		case "valid":
			writeRegionFile(t, dir, second, `[{"op":"set","key":"connection_region","value":"ir"}]`)
			want = "ir"
		case "queue":
			writeRegionFile(t, dir, second, `[{"op":"set","key":"connection_region","value":"ir"`)
			writeRegionFile(t, dir, "pending_overrides.json", `[{"op":"set","key":"connection_region","value":"off"}]`)
			want = ""
		}
		if code := storedConnectionRegion(dir); code != want {
			t.Fatalf("newest %s: %q, want %q", newest, code, want)
		}
	}
}

func TestRegionFailedClaimAndDamagedWithdrawal(t *testing.T) {
	for _, damaged := range []bool{true, false} {
		resetRegionPolicy(t)
		dir := regionStateDir(t)
		writeRegionFile(t, dir, "provider_state.json", `{"connection_recovery":"on"}`)
		data := `[{"op":"set","key":"connection_region","value":"ir"},{"op":"clear","key":"connection_recovery"}]`
		if damaged {
			writeRegionFile(t, dir, filepath.Base(controlClaimPath(dir, 1, "0123456789abcdef0123456789abcdef")), data[:len(data)-2])
			if storedConnectionRegion(dir) == "" {
				t.Fatal("command ignored damaged claim")
			}
		} else {
			writeRegionFile(t, dir, controlQueueFile, data)
			old := controlClaimRename
			t.Cleanup(func() { controlClaimRename = old })
			controlClaimRename = func(string, string) error { return os.ErrPermission }
		}
		state := startRegionProvider(t, false)
		if connect.IngressCountryCode() == "" || globalConnectionRecovery.Enabled() {
			t.Fatalf("unsafe startup, damaged=%v", damaged)
		}
		if handleControlRequest(state, controlRequest{Cmd: "set", Key: connectionRegionKey, Value: " "}).OK || connect.IngressCountryCode() == "" {
			t.Fatal("blank setting disabled protection")
		}
	}
}

// A sign-in command that got no answer says what to try and that it never uses
// a relay. An answer of the platform, such as a rejected code, needs no steps.
func TestAuthStepsWithoutAnAnswer(t *testing.T) {
	resetRegionPolicy(t)
	_ = connect.SetIngressCountryCode("ir")
	var out strings.Builder
	printAuthSteps(&out, errors.New("timeout"), true)
	for _, want := range []string{"Wait", "connection-region off", "never uses a relay"} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("no %q in:\n%s", want, &out)
		}
	}
	for _, unwanted := range []string{"set connection-recovery on lets", "extender-seed-mirrors"} {
		if strings.Contains(out.String(), unwanted) {
			t.Errorf("offers %q, which does nothing here", unwanted)
		}
	}
	out.Reset()
	printAuthSteps(&out, &connect.HttpStatusError{StatusCode: 401}, false)
	printAuthSteps(&out, context.Canceled, false)
	if out.Len() != 0 {
		t.Errorf("steps after an answer: %s", &out)
	}
}
