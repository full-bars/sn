package miner

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/urnetwork/connect"
)

func TestTlsHelloControlLiveAndReported(t *testing.T) {
	t.Setenv("URNETWORK_TLS_HELLO", "chrome")
	t.Cleanup(connect.ResetTlsClientHelloGate)
	state := newControlState()
	socket, cleanup := testControlSocket(t, state)
	defer cleanup()

	set := controlRequestJSON(t, socket, controlRequest{Cmd: "set", Key: "tls_hello", Value: " Go "})
	if !set.OK || set.Effect != controlEffectLive || set.NeedsRestart {
		t.Fatalf("set response = %+v", set)
	}
	persisted, err := loadControlState()
	if err != nil {
		t.Fatal(err)
	}
	if value, ok := persisted.get("tls_hello"); !ok || value != "off" {
		t.Fatalf("persisted tls_hello = %q (found %t), want off", value, ok)
	}
	check := func(hello string) {
		t.Helper()
		internals := controlRequestJSON(t, socket, controlRequest{Cmd: "internals"})
		want := nodeTlsHello{hello, connect.ChromeClientHelloReferenceVersion}
		if internals.Internals == nil || internals.Internals.TlsHello != want {
			t.Fatalf("internals = %+v, want hello %+v", internals.Internals, want)
		}
		metrics := minerExtraMetrics()
		sample := fmt.Sprintf("urnet_tls_hello_info{hello=%q,chrome_version=\"%d\"} 1\n", hello, want.ChromeVersion)
		if !strings.Contains(metrics, "# TYPE urnet_tls_hello_info gauge\n") || !strings.Contains(metrics, sample) {
			t.Errorf("metrics missing TLS hello gauge or sample %q", sample)
		}
	}
	check("go")

	if clear := controlRequestJSON(t, socket, controlRequest{Cmd: "clear", Key: "tls_hello"}); !clear.OK || clear.Effect != controlEffectLive {
		t.Fatalf("clear response = %+v", clear)
	}
	check("chrome")
}

func TestTlsHelloCommandReplay(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("URNETWORK_STATE_DIR", dir)
	t.Setenv("URNETWORK_TLS_HELLO", "chrome")
	t.Cleanup(connect.ResetTlsClientHelloGate)
	persisted := filepath.Join(dir, "provider_state.json")
	pending := filepath.Join(dir, "pending_overrides.json")

	for _, tc := range []struct {
		name, state, queue string
		chrome             bool
	}{
		{"persisted off", `{"tls_hello":"off"}`, `[]`, false},
		{"queued off on unreadable state", `{`, `[{"op":"set","key":"tls_hello","value":"go"}]`, false},
		{"queued on overrides persisted off", `{"tls_hello":"off"}`, `[{"op":"set","key":"tls_hello","value":"on"}]`, true},
		{"queued clear overrides persisted off", `{"tls_hello":"off"}`, `[{"op":"clear","key":"tls_hello"}]`, true},
		{"invalid queued value ignored", `{"tls_hello":"off"}`, `[{"op":"set","key":"tls_hello","value":"auto"}]`, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for path, contents := range map[string]string{persisted: tc.state, pending: tc.queue} {
				if err := os.WriteFile(path, []byte(contents), 0600); err != nil {
					t.Fatal(err)
				}
			}
			initTlsHelloForCommand()
			if got := connect.TlsClientHelloChrome(); got != tc.chrome {
				t.Fatalf("Chrome selected = %t, want %t", got, tc.chrome)
			}
			if data, err := os.ReadFile(pending); err != nil || string(data) != tc.queue {
				t.Fatalf("one-shot replay changed the queue: %q, %v", data, err)
			}
		})
	}

	if err := os.WriteFile(pending, []byte(`[{"op":"set","key":"tls_hello","value":"go"}]`), 0600); err != nil {
		t.Fatal(err)
	}
	state := newControlState()
	mergePendingControlOverrides(state)
	if value, ok := state.get("tls_hello"); !ok || value != "off" {
		t.Fatalf("provider merged tls_hello = %q (found %t), want off", value, ok)
	}
	if _, err := os.Stat(pending); !os.IsNotExist(err) {
		t.Fatalf("provider did not consume queue: %v", err)
	}
}

// helloAfterStoredAndQueue stores tls_hello=stored (when not empty), writes
// the queue and returns whether initTlsHelloForCommand selects Chrome.
func helloAfterStoredAndQueue(t *testing.T, env, stored, queue string, prep func(dir string, state *controlState)) bool {
	t.Helper()
	dir := withTempHome(t)
	t.Setenv("URNETWORK_TLS_HELLO", env)
	t.Cleanup(connect.ResetTlsClientHelloGate)
	state := newControlState()
	if stored != "" {
		if err := state.set("tls_hello", stored); err != nil {
			t.Fatal(err)
		}
	}
	if prep != nil {
		prep(dir, state)
	}
	if err := state.persist(); err != nil {
		t.Fatal(err)
	}
	if queue != "" {
		writeJSONFile(t, filepath.Join(dir, "pending_overrides.json"), queue)
	}
	connect.SetTlsClientHelloChrome(false)
	initTlsHelloForCommand()
	return connect.TlsClientHelloChrome()
}

// A queued value the merge refuses must not hide a valid stored override.
func TestTlsHelloReplayKeepsStoredValueOverARefusedQueuedValue(t *testing.T) {
	if chrome := helloAfterStoredAndQueue(t, "chrome", "off", `[{"op":"set","key":"tls_hello","value":"bogus"}]`, nil); chrome {
		t.Fatal("stored off, queued bogus, environment chrome: want Go's hello")
	}
}

// A queued clear hands the decision back to the environment.
func TestTlsHelloReplayAppliesAQueuedClear(t *testing.T) {
	if chrome := helloAfterStoredAndQueue(t, "go", "on", `[{"op":"clear","key":"tls_hello"}]`, nil); chrome {
		t.Fatal("stored on, queued clear, environment go: want Go's hello")
	}
}

// A claimed batch a later socket write superseded by key must not reach the
// hello decision.
func TestTlsHelloReplayHonoursKeySupersession(t *testing.T) {
	const id = "00112233445566778899aabbccddeeff"
	prep := func(dir string, state *controlState) {
		writeJSONFile(t, controlClaimPath(dir, 1, id), `[{"op":"set","key":"tls_hello","value":"on"}]`)
		state.supersededKeys = []supersededKeyOp{{Key: "tls_hello", Seq: 1}}
	}
	if chrome := helloAfterStoredAndQueue(t, "chrome", "off", "", prep); chrome {
		t.Fatal("stored off, claimed on superseded by a later socket write: want Go's hello")
	}
}

// A claimed batch without a receipt has not landed yet, so a one-shot command
// must replay its tls_hello value before choosing the client hello.
func TestTlsHelloReplayAppliesAnUncommittedClaim(t *testing.T) {
	prep := func(dir string, _ *controlState) {
		writeJSONFile(t, controlClaimPath(dir, 1, "00112233445566778899aabbccddeeff"), `[{"op":"set","key":"tls_hello","value":"off"}]`)
	}
	if chrome := helloAfterStoredAndQueue(t, "chrome", "", "", prep); chrome {
		t.Fatal("an uncommitted claimed tls_hello=off must beat the Chrome environment default")
	}
}

// A queued set that is valid and not superseded still wins.
func TestTlsHelloReplayStillAppliesAValidQueuedSet(t *testing.T) {
	if chrome := helloAfterStoredAndQueue(t, "go", "off", `[{"op":"set","key":"tls_hello","value":"chrome"}]`, nil); !chrome {
		t.Fatal("stored off, queued chrome: want the Chrome hello")
	}
}
