package miner

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/urnetwork/connect"
)

const savedClientId = "00000000-0000-0000-0000-000000000101"

// A state directory that already holds this provider's key registers a client
// for a new slot without any flag. Legacy key adoption allocates nothing, and
// neither does a slot with a saved 3.23-fix identity unless the platform says
// that client does not exist.
func TestSlotRegistrationNeedsNoFlagOnceTheKeyExists(t *testing.T) {
	stop := errors.New("synthetic handoff")
	hooks := providerRegistrationHooks{afterAuthenticated: func(string, connect.Id, []byte) error { return stop }}
	proxy := &connect.ProxySettings{Network: "tcp", Address: "192.0.2.10:1080"}
	// flag is --allow-client-registration, or the container's auto default,
	// which reaches the run as the same permission. It does not replace a
	// saved identity either.
	for _, test := range []struct {
		name                     string
		adopt, saved, gone, flag bool
	}{
		{name: "plain"},
		{name: "plain with the flag", flag: true},
		{name: "adopt", adopt: true},
		{name: "saved 3.23 identity", saved: true},
		{name: "saved identity the platform no longer has", saved: true, gone: true},
		{name: "saved 3.23 identity with the flag", saved: true, flag: true},
		{name: "saved identity the platform no longer has with the flag", saved: true, gone: true, flag: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			adopt, saved, gone := test.adopt, test.saved, test.gone
			fixture := newProviderRegistrationFixture(t)
			if err := fixture.run(t.Context(), true, hooks); !errors.Is(err, stop) {
				t.Fatal("the first flagged start did not register", err)
			}
			if saved {
				store := `{"` + legacyImportStoreKey(proxy) + `":{"by_client_jwt":"` + providerRegistrationTestToken(t, savedClientId, "saved") +
					`","client_id":"` + savedClientId + `","network_id":"00000000-0000-0000-0000-000000000301"}}`
				if err := os.WriteFile(filepath.Join(fixture.dir, legacyClientJwtStoreName), []byte(store), 0600); err != nil {
					t.Fatal(err)
				}
			}
			settings := fixture.settings(test.flag, proxy)
			settings.adoptLegacyProviderKey = adopt
			settings.noLegacyImport = true
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			// the platform's answer about the saved client; a held slot ends
			// the run here, after its answer
			asked := 0
			settings.clientGone = newLegacyClientGoneCheck()
			settings.clientGone.spacing = 0
			settings.clientGone.ask = func(context.Context, string, string, connect.Id, *connect.ClientStrategy) error {
				asked++
				if gone {
					return nil
				}
				cancel()
				return errSavedClientExists
			}
			err := settings.run(context.WithValue(ctx, providerRegistrationHooksKey{}, hooks), &providerRefusedWriter{})
			// the new slot's proxy is unreachable here, so the request never
			// arrives; a permitted slot has recorded it before sending
			records, globErr := filepath.Glob(filepath.Join(fixture.dir, "*.jwt.registration"))
			want := 2
			if adopt || saved && !gone {
				want = 1
			}
			if (asked != 0) != saved {
				t.Fatal("asked about the saved client", asked, "times")
			}
			backups, _ := filepath.Glob(filepath.Join(fixture.dir, ".client_jwts.replaced-*"))
			if (len(backups) == 1) != gone {
				t.Fatal("backups", backups)
			}
			if globErr != nil || len(records) != want {
				t.Fatalf("registration records=%d want %d, err %v", len(records), want, err)
			}
		})
	}
}

// Only the exact "does not exist" answer counts.
func TestSavedClientAnswers(t *testing.T) {
	for name, test := range map[string]struct {
		status int
		body   string
		gone   bool
		exists bool
	}{
		"gone":          {200, `{"error":{"message":"Client does not exist."}}`, true, false},
		"working":       {200, `{"by_client_jwt":"reissued"}`, false, true},
		"other refusal": {200, `{"error":{"message":"Device does not exist."}}`, false, false},
		"client limit":  {200, `{"error":{"message":"Client does not exist.","client_limit_exceeded":true}}`, false, false},
		"empty":         {200, `{}`, false, false},
		"rate limited":  {429, "Client does not exist.", false, false},
		"server error":  {502, "Client does not exist.", false, false},
		"not json":      {200, "<html>", false, false},
		"no network":    {0, "", false, false},
	} {
		t.Run(name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(test.status)
				_, _ = w.Write([]byte(test.body))
			}))
			defer server.Close()
			if test.status == 0 {
				server.Close()
			}
			timeout := 10 * time.Second
			if test.status == 0 {
				// the strategy retries a dead server until the deadline
				timeout = time.Second
			}
			ctx, cancel := context.WithTimeout(t.Context(), timeout)
			defer cancel()
			err := askSavedClientGone(ctx, server.URL, providerRegistrationTestToken(t, "", "bootstrap"), connect.NewId(), nil)
			if (err == nil) != test.gone || errors.Is(err, errSavedClientExists) != test.exists {
				t.Fatal("answer", err)
			}
		})
	}
}

// A held slot asks again, less often each time, until the client is gone. The
// saved entry is copied aside and the store is left as it was.
func TestSavedClientIsAskedAgainWithBackoff(t *testing.T) {
	dir := t.TempDir()
	networkPath := filepath.Join(dir, "jwt")
	if err := os.WriteFile(networkPath, []byte(providerRegistrationTestToken(t, "", "bootstrap")), 0600); err != nil {
		t.Fatal(err)
	}
	saved := json.RawMessage(`{"by_client_jwt":"` + providerRegistrationTestToken(t, savedClientId, "saved") +
		`","client_id":"` + savedClientId + `","network_id":"00000000-0000-0000-0000-000000000301","kept":true}`)
	answers := []error{errSavedClientExists, context.DeadlineExceeded, errors.New("refused: rate limit"), nil}
	var waits []time.Duration
	check := newLegacyClientGoneCheck()
	check.spacing = 0
	check.after = func(wait time.Duration) <-chan time.Time {
		waits = append(waits, wait)
		done := make(chan time.Time, 1)
		done <- time.Time{}
		return done
	}
	check.ask = func(context.Context, string, string, connect.Id, *connect.ClientStrategy) error {
		answer := answers[0]
		answers = answers[1:]
		return answer
	}
	if !check.confirm(t.Context(), "", networkPath, dir, saved, nil, "slot") || len(answers) != 0 {
		t.Fatal("not confirmed", len(answers))
	}
	// jitter keeps each wait in [delay/2, delay) of 5, 10 and 20 minutes
	if len(waits) != 3 {
		t.Fatal("waits", waits)
	}
	for i, delay := range []time.Duration{5 * time.Minute, 10 * time.Minute, 20 * time.Minute} {
		if waits[i] < delay/2 || delay <= waits[i] {
			t.Fatal("waits", waits)
		}
	}
	backup, err := os.ReadFile(filepath.Join(dir, ".client_jwts.replaced-"+savedClientId+".json"))
	if err != nil || string(backup) != string(saved) {
		t.Fatal("backup", err)
	}
}

// Another network's answer says nothing about this client, so it is not asked.
func TestSavedClientOfAnotherNetworkIsNotAsked(t *testing.T) {
	dir := t.TempDir()
	networkPath := filepath.Join(dir, "jwt")
	if err := os.WriteFile(networkPath, []byte(providerRegistrationTestToken(t, "", "bootstrap")), 0600); err != nil {
		t.Fatal(err)
	}
	check := newLegacyClientGoneCheck()
	check.ask = func(context.Context, string, string, connect.Id, *connect.ClientStrategy) error {
		t.Fatal("asked")
		return nil
	}
	for _, saved := range []string{``, `{}`, `{"by_client_jwt":"x","client_id":"` + savedClientId + `","network_id":"00000000-0000-0000-0000-000000000999"}`} {
		if check.confirm(t.Context(), "", networkPath, dir, json.RawMessage(saved), nil, "slot") {
			t.Fatal("confirmed", saved)
		}
	}
}

// Held slots ask one at a time.
func TestSavedClientRequestsDoNotOverlap(t *testing.T) {
	dir := t.TempDir()
	networkPath := filepath.Join(dir, "jwt")
	if err := os.WriteFile(networkPath, []byte(providerRegistrationTestToken(t, "", "bootstrap")), 0600); err != nil {
		t.Fatal(err)
	}
	saved := json.RawMessage(`{"by_client_jwt":"` + providerRegistrationTestToken(t, savedClientId, "saved") +
		`","client_id":"` + savedClientId + `","network_id":"00000000-0000-0000-0000-000000000301"}`)
	var inFlight, overlapped atomic.Int32
	check := newLegacyClientGoneCheck()
	check.spacing = 0
	check.ask = func(context.Context, string, string, connect.Id, *connect.ClientStrategy) error {
		if 1 < inFlight.Add(1) {
			overlapped.Add(1)
		}
		runtime.Gosched()
		inFlight.Add(-1)
		return nil
	}
	var slots sync.WaitGroup
	for range 64 {
		slots.Add(1)
		go func() {
			defer slots.Done()
			if !check.confirm(t.Context(), "", networkPath, dir, saved, nil, "slot") {
				t.Error("not confirmed")
			}
		}()
	}
	slots.Wait()
	if overlapped.Load() != 0 {
		t.Fatal("requests overlapped", overlapped.Load())
	}
}

// An old 3.23-fix saved a proxy's login under the bare address. The start moves
// it to the identity key, so the slot is seen as saved and keeps its client.
func TestStartFindsTheLoginSavedUnderTheProxyAddress(t *testing.T) {
	withTempHome(t)
	const address = "192.0.2.10:1080"
	file := filepath.Join(t.TempDir(), "proxies.txt")
	if err := os.WriteFile(file, []byte(address+":u:p\n"), 0600); err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	defer withGlobalStore(t, filepath.Join(dir, legacyClientJwtStoreName))()
	if err := loadGlobalClientJWTStore().Put(address, clientJWTEntry{ByClientJWT: "saved", ClientID: savedClientId}); err != nil {
		t.Fatal(err)
	}
	cfg := defaultProxyManagerConfig()
	cfg.ProxyFile = file
	launch, _, _, err := newProxyManager(cfg).desired(true)
	if err != nil || len(launch) != 1 || launch[0].Key() == address {
		t.Fatal("launch", len(launch), err)
	}
	raw, saved := legacySavedSlots(dir)(legacyImportStoreKey(launch[0]))
	var entry clientJWTEntry
	if !saved || json.Unmarshal(raw, &entry) != nil || entry.ClientID != savedClientId {
		t.Fatalf("saved=%v entry=%s", saved, raw)
	}
	if _, saved := legacySavedSlots(dir)(address); saved {
		t.Fatal("the login is still under the bare address")
	}
}
