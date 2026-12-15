package miner

import (
	"context"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/connect"
)

var pruneTestNow = time.Date(2026, 12, 15, 12, 0, 0, 0, time.UTC)

func pruneTestStore(t *testing.T, entries map[string]clientJWTEntry) (*clientJWTStore, string) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "store.json")
	seed := newClientJWTStore(path)
	for k, e := range entries {
		if err := seed.Put(k, e); err != nil {
			t.Fatal(err)
		}
	}
	s := newClientJWTStore(path)
	s.pruneClock = func() time.Time { return pruneTestNow }
	return s, path
}

func captureImportant(t *testing.T) *[]string {
	t.Helper()
	var lines []string
	orig := importantLogHook
	importantLogHook = func(line string) { lines = append(lines, line) }
	t.Cleanup(func() { importantLogHook = orig })
	return &lines
}

// A configured proxy keeps its identity however old, through load and flush.
func TestJWTStoreConfiguredOldEntrySurvivesLoadAndFlush(t *testing.T) {
	old := pruneTestNow.Add(-200 * 24 * time.Hour)
	s, path := pruneTestStore(t, map[string]clientJWTEntry{
		"configured": {ByClientJWT: "a", ClientID: "c1", MintedAt: old},
		"gone":       {ByClientJWT: "b", ClientID: "c2", MintedAt: old},
	})
	s.SetConfigured([]string{"configured"})
	lines := captureImportant(t)

	if _, ok := s.Get("configured"); !ok {
		t.Fatal("old configured entry pruned at load")
	}
	if _, ok := s.Get("gone"); ok {
		t.Fatal("old unconfigured entry survived load")
	}
	if len(*lines) != 1 || !strings.Contains((*lines)[0], "1 pruned") {
		t.Fatalf("load must log the pruned count with the important log, got %v", *lines)
	}

	*lines = nil
	if err := s.Put("other", clientJWTEntry{ByClientJWT: "c", ClientID: "c3", MintedAt: pruneTestNow}); err != nil {
		t.Fatal(err)
	}
	reloaded := newClientJWTStore(path)
	if _, ok := reloaded.Get("configured"); !ok {
		t.Fatal("old configured entry dropped by a flush of another key")
	}
}

// With the configured set unknown nothing is pruned.
func TestJWTStoreUnknownConfiguredSetPrunesNothing(t *testing.T) {
	old := pruneTestNow.Add(-400 * 24 * time.Hour)
	s, _ := pruneTestStore(t, map[string]clientJWTEntry{
		"a": {ByClientJWT: "a", ClientID: "c1", MintedAt: old},
		"b": {ByClientJWT: "b", ClientID: "c2", MintedAt: old},
	})
	if _, ok := s.Get("a"); !ok {
		t.Fatal("entry pruned before the configured set is known")
	}
	if err := s.Put("c", clientJWTEntry{ClientID: "c3", MintedAt: pruneTestNow}); err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{"a", "b", "c"} {
		if _, ok := s.Get(key); !ok {
			t.Fatalf("entry %s pruned by a flush before the configured set is known", key)
		}
	}
}

// An unconfigured entry lives 90 days after its last use or mint, not 30.
func TestJWTStoreUnconfiguredPrunedAfter90DaysNotBefore(t *testing.T) {
	day := 24 * time.Hour
	s, _ := pruneTestStore(t, map[string]clientJWTEntry{
		"d89":  {ClientID: "c1", MintedAt: pruneTestNow.Add(-89 * day)},
		"d91":  {ClientID: "c2", MintedAt: pruneTestNow.Add(-91 * day)},
		"used": {ClientID: "c3", MintedAt: pruneTestNow.Add(-300 * day), LastUsedAt: pruneTestNow.Add(-10 * day)},
	})
	s.SetConfigured([]string{})
	captureImportant(t)
	if _, ok := s.Get("d89"); !ok {
		t.Error("entry of 89 days pruned, want kept")
	}
	if _, ok := s.Get("used"); !ok {
		t.Error("entry used 10 days ago pruned, want kept")
	}
	if _, ok := s.Get("d91"); ok {
		t.Error("entry of 91 days kept, want pruned")
	}
}

func TestJWTStoreFlushLogsPrunedCount(t *testing.T) {
	old := pruneTestNow.Add(-100 * 24 * time.Hour)
	s, _ := pruneTestStore(t, map[string]clientJWTEntry{
		"x": {ClientID: "c1", MintedAt: old},
		"y": {ClientID: "c2", MintedAt: old},
	})
	// load first with the set unknown, then learn it, then flush
	if _, ok := s.Get("x"); !ok {
		t.Fatal("setup")
	}
	s.SetConfigured([]string{})
	lines := captureImportant(t)
	if err := s.Put("z", clientJWTEntry{ClientID: "c3", MintedAt: pruneTestNow}); err != nil {
		t.Fatal(err)
	}
	if len(*lines) != 1 || !strings.Contains((*lines)[0], "pruned 2 stored identities") {
		t.Fatalf("flush must log the pruned count, got %v", *lines)
	}
}

// The direct identity is never pruned.
func TestJWTStoreDirectNeverPruned(t *testing.T) {
	s, _ := pruneTestStore(t, map[string]clientJWTEntry{
		directProxyKey: {ClientID: "c1", MintedAt: pruneTestNow.Add(-500 * 24 * time.Hour)},
	})
	s.SetConfigured([]string{})
	if _, ok := s.Get(directProxyKey); !ok {
		t.Fatal("direct entry pruned")
	}
}

// Touch is throttled, in memory, and persisted by the next flush.
func TestJWTStoreTouchThrottledAndPersistedByNextFlush(t *testing.T) {
	s, path := pruneTestStore(t, map[string]clientJWTEntry{
		"p": {ClientID: "c1", MintedAt: pruneTestNow.Add(-60 * 24 * time.Hour)},
	})
	if !s.Touch("p") {
		t.Fatal("first touch must stamp")
	}
	if s.Touch("p") {
		t.Fatal("second touch inside the interval must not stamp")
	}
	if s.Touch("missing") {
		t.Fatal("touch of a missing key must not stamp")
	}
	if err := s.Put("q", clientJWTEntry{ClientID: "c2", MintedAt: pruneTestNow}); err != nil {
		t.Fatal(err)
	}
	got, _ := newClientJWTStore(path).Get("p")
	if !got.LastUsedAt.Equal(pruneTestNow) {
		t.Fatalf("last_used_at=%v not persisted by the next flush", got.LastUsedAt)
	}
}

// The configured keys name both the identity key and the legacy address key.
func TestProxySettingsStoreKeysIncludeLegacyAddress(t *testing.T) {
	d := jwtRegressionSettings("198.51.100.7:1080", "u1")
	keys := proxySettingsStoreKeys([]*connect.ProxySettings{d, nil})
	want := map[string]bool{d.Key(): true, d.Address: true}
	if len(keys) != 2 || !want[keys[0]] || !want[keys[1]] {
		t.Fatalf("keys=%v, want %v", keys, want)
	}
}

// An old configured entry with an expired token is renewed with the same
// client_id: it survives a restart (load) and an unrelated flush first.
func TestProvideClientJWTRenewsOldConfiguredEntryWithSameClientID(t *testing.T) {
	setHotRestart(t, true)
	path := filepath.Join(t.TempDir(), "store.json")
	restoreStore := withGlobalStore(t, path)
	defer restoreStore()
	t.Setenv("URNETWORK_STATE_DIR", shortStateDir(t))

	networkJwt := createFakeJWTWithClaims(map[string]interface{}{
		"client_id":  testClientId,
		"network_id": "net-1",
	})
	settings := jwtRegressionSettings("198.51.100.7:1080", "u1")
	cfg := clientJWTTestConfig(t, networkJwt, settings)
	cfg.IdentityKey = jwtStoreKey(settings)

	expiredJwt := createFakeJWTWithClaims(map[string]interface{}{
		"client_id": testClientId,
		"exp":       float64(time.Now().Add(-100 * 24 * time.Hour).Unix()),
	})
	if err := loadGlobalClientJWTStore().Put(cfg.IdentityKey, clientJWTEntry{
		ByClientJWT: expiredJwt,
		ClientID:    testClientId,
		NetworkID:   "net-1",
		MintedAt:    time.Now().Add(-130 * 24 * time.Hour),
	}); err != nil {
		t.Fatal(err)
	}
	// the process restarts: a fresh store loads the file, then learns the set
	storeGlobalClientJWTStore(newClientJWTStore(path))
	loadGlobalClientJWTStore().SetConfigured(proxySettingsStoreKeys([]*connect.ProxySettings{settings}))
	if err := loadGlobalClientJWTStore().Put("other", clientJWTEntry{ClientID: "c9", MintedAt: time.Now()}); err != nil {
		t.Fatal(err)
	}

	renewedJwt := createFakeJWTWithClaims(map[string]interface{}{
		"client_id": testClientId,
		"exp":       float64(time.Now().Add(time.Hour).Unix()),
	})
	calls := 0
	origFn := renewClientJWTFn
	defer func() { renewClientJWTFn = origFn }()
	renewClientJWTFn = func(_ context.Context, _, _ string, clientId connect.Id, _ string, _ *connect.ClientStrategy) (string, error) {
		calls++
		if clientId.String() != testClientId {
			t.Errorf("renewal called with clientId=%q, want %q", clientId.String(), testClientId)
		}
		return renewedJwt, nil
	}
	mint := newFakeMint()
	cfg.Mint = mint.mint

	byJwt, id, reused, err := provideClientJWT(context.Background(), cfg)
	if err != nil {
		t.Fatalf("provideClientJWT err = %v", err)
	}
	if calls != 1 || !reused || id.String() != testClientId || byJwt != renewedJwt || mint.calls != 0 {
		t.Fatalf("calls=%d reused=%v id=%s mint=%d: want one renewal keeping client_id %s", calls, reused, id, mint.calls, testClientId)
	}
}

// The desired-set builder tells the store every configured proxy, including one
// the give-up backoff keeps out of the launch, so its old login survives the
// prune while a login for a proxy nobody configures any more does not.
func TestProxyManagerDesiredFeedsTheConfiguredSet(t *testing.T) {
	withTempHome(t)
	resetProxyAuthHistory()
	defer resetProxyAuthHistory()
	path := filepath.Join(t.TempDir(), "store.json")
	restoreStore := withGlobalStore(t, path)
	defer restoreStore()
	captureImportant(t)

	if err := writeProxyURLState(&ProxyURLState{Cache: map[string]ProxyURLEntry{
		"7.7.7.7:1080": {},
		"8.8.8.8:1080": {},
	}}); err != nil {
		t.Fatal(err)
	}
	if err := writeProxyState(&ProxyState{Proxies: map[string]ProxyEntry{}}); err != nil {
		t.Fatal(err)
	}
	globalProxyFailureHistory.SetBackoffUntil("7.7.7.7:1080", time.Now().Add(time.Hour))

	old := time.Now().Add(-200 * 24 * time.Hour)
	seed := loadGlobalClientJWTStore()
	for _, key := range []string{"7.7.7.7:1080", "8.8.8.8:1080", "9.9.9.9:1080"} {
		if err := seed.Put(key, clientJWTEntry{ByClientJWT: "j", ClientID: "c-" + key, MintedAt: old}); err != nil {
			t.Fatal(err)
		}
	}
	// the process restarts: the store loads after the desired set is read
	storeGlobalClientJWTStore(newClientJWTStore(path))

	m := newProxyManager(defaultProxyManagerConfig())
	if _, _, _, err := m.desired(false); err != nil {
		t.Fatal(err)
	}
	store := loadGlobalClientJWTStore()
	if _, ok := store.Get("7.7.7.7:1080"); !ok {
		t.Error("the login of a proxy held back by the give-up backoff was pruned")
	}
	if _, ok := store.Get("8.8.8.8:1080"); !ok {
		t.Error("the login of a launched proxy was pruned")
	}
	if _, ok := store.Get("9.9.9.9:1080"); ok {
		t.Error("the old login of a proxy nobody configures survived")
	}
}
