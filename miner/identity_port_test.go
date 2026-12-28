package miner

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/connect"
)

func portRecoveryDir(t *testing.T) (networkJwtPath string) {
	t.Helper()
	dir := shortStateDir(t)
	t.Setenv("URNETWORK_STATE_DIR", dir)
	networkJwtPath = filepath.Join(dir, "jwt")
	if err := os.WriteFile(networkJwtPath, []byte("synthetic-sign-in"), 0600); err != nil {
		t.Fatal(err)
	}
	return networkJwtPath
}

func TestIdentityRecoveryVerdict(t *testing.T) {
	for _, tt := range []struct {
		msg     string
		limit   bool
		token   string
		missing bool
	}{
		{"Client does not exist.", false, "", true},
		{"Client does not exist.", true, "", false},
		{"Client does not exist.", false, "unexpected", false},
		{"401 Client does not exist.", false, "", false},
		{"Client does not exist", false, "", false},
		{"403", false, "", false},
	} {
		err := renewalRejection(&connect.AuthNetworkClientResult{ByClientJwt: tt.token, Error: &connect.AuthNetworkClientError{Message: tt.msg, ClientLimitExceeded: tt.limit}})
		if errors.Is(err, errClientMissing) != tt.missing {
			t.Fatal(tt)
		}
	}
}

func TestIdentityRecoveryRefusalClassification(t *testing.T) {
	for _, tt := range []struct {
		err        error
		refusal    bool
		retryAfter time.Duration
	}{
		{errIdentityLimit, true, 0},
		{&connect.HttpStatusError{StatusCode: 409}, true, 0},
		{&connect.HttpStatusError{StatusCode: 429, RetryAfter: 7 * time.Second}, true, 7 * time.Second},
		{&connect.HttpStatusError{StatusCode: 503, RetryAfter: 5 * time.Second}, false, 0},
		{&connect.HttpStatusError{StatusCode: 401}, false, 0},
		{context.DeadlineExceeded, false, 0},
	} {
		ra, ok := recoveryRefusal(tt.err)
		if ok != tt.refusal || ra != tt.retryAfter {
			t.Fatalf("recoveryRefusal(%v) = %v,%v want %v,%v", tt.err, ra, ok, tt.retryAfter, tt.refusal)
		}
	}
	if _, ok := renewalRefusal(&connect.HttpStatusError{StatusCode: 409}); ok {
		t.Fatal("renewal 409 set the create refusal hold")
	}
	if _, ok := renewalRefusal(&connect.HttpStatusError{StatusCode: 503, RetryAfter: 5 * time.Second}); ok {
		t.Fatal("renewal 503 set the create refusal hold")
	}
	if _, ok := renewalRefusal(&connect.HttpStatusError{StatusCode: 429}); !ok {
		t.Fatal("renewal 429 did not set the refusal hold")
	}
}

func TestStartupRenewalRetryBackoff(t *testing.T) {
	for _, code := range []int{403, 500, 503} {
		err := &connect.HttpStatusError{StatusCode: code}
		if d := startupRenewalRetryDelay(err, 1); d <= 0 || d > 15*time.Second {
			t.Fatalf("status %d attempt 1 delay = %s, want short ramp", code, d)
		}
		if d := startupRenewalRetryDelay(err, 0); d <= 0 || d > 15*time.Second {
			t.Fatalf("status %d attempt 0 delay = %s, want short ramp", code, d)
		}
		prev := time.Duration(0)
		for attempt := 4; attempt <= 9; attempt++ {
			d := startupRenewalRetryDelay(err, attempt)
			if d <= prev || d < 30*time.Second {
				t.Fatalf("status %d attempt %d delay = %s, want growth from 30s", code, attempt, d)
			}
			prev = d
		}
		d := startupRenewalRetryDelay(err, 100)
		if d < 10*time.Minute || d > 11*time.Minute {
			t.Fatalf("status %d attempt 100 delay = %s, want a 10 minute ceiling with jitter", code, d)
		}
	}
}

func TestIdentityRecoveryBudget(t *testing.T) {
	networkJwtPath := portRecoveryDir(t)
	now := time.Unix(1000, 0)
	r := newIdentityRecovery()
	r.spacingJitter = 0
	r.now = func() time.Time { return now }
	slotA := recoverySlot{networkJwtPath: networkJwtPath, clientJwtPath: filepath.Join(t.TempDir(), "a"), key: "a"}
	slotB := recoverySlot{networkJwtPath: networkJwtPath, clientJwtPath: filepath.Join(t.TempDir(), "b"), key: "b"}
	if granted, _ := r.reserve(slotA); !granted {
		t.Fatal("first turn refused")
	}
	b, err := r.readBudget(networkJwtPath)
	if err != nil {
		t.Fatal(err)
	}
	if spacing := b.Next.Sub(now); spacing != r.spacing {
		t.Fatalf("spacing = %s, want %s", spacing, r.spacing)
	}
	if granted, wait := r.reserve(slotB); granted || wait != r.spacing {
		t.Fatalf("second slot in line: granted=%v wait=%s", granted, wait)
	}
	now = now.Add(r.spacing)
	if granted, _ := r.reserve(slotA); granted {
		t.Fatal("one slot got two turns in a day")
	}
	if granted, _ := r.reserve(slotB); !granted {
		t.Fatal("second slot got no turn after the spacing")
	}

	// Refusals double from 5 minutes to 1 hour; a longer Retry-After wins.
	holdSlot := recoverySlot{networkJwtPath: networkJwtPath, key: "hold", turn: &recoveryTurn{}}
	at := time.Unix(2000, 0)
	r.now = func() time.Time { return at }
	for i, want := range []time.Duration{5 * time.Minute, 10 * time.Minute, 20 * time.Minute, 40 * time.Minute, time.Hour, time.Hour} {
		got := r.recordRefusal(holdSlot, 0)
		if got != want {
			t.Fatalf("refusal %d hold=%s want %s", i+1, got, want)
		}
	}
	if got := r.recordRefusal(holdSlot, 3*time.Hour); got != 3*time.Hour {
		t.Fatalf("retry-after hold=%s", got)
	}
	at = at.Add(4 * time.Hour)
	r.recordSuccess(holdSlot)
	if got := r.recordRefusal(holdSlot, 0); got != 5*time.Minute {
		t.Fatalf("hold after success=%s", got)
	}

	// A clear refusal releases the slot; a lost reply waits 1h then 24h.
	lostPath := filepath.Join(t.TempDir(), "lost")
	if err := os.WriteFile(lostPath, []byte("synthetic-sign-in"), 0600); err != nil {
		t.Fatal(err)
	}
	lostSlot := recoverySlot{networkJwtPath: lostPath, key: "x", turn: &recoveryTurn{}}
	if granted, _ := r.reserve(lostSlot); !granted {
		t.Fatal("reserve before refusal refused")
	}
	r.recordRefusal(lostSlot, 0)
	b, _ = r.readBudget(lostPath)
	if _, ok := b.Slots[recoverySlotName("x")]; ok {
		t.Fatal("clear refusal kept the slot cooldown")
	}
	if wait := r.recordLost(lostSlot); wait != time.Hour {
		t.Fatalf("first lost wait=%s", wait)
	}
	if wait := r.recordLost(lostSlot); wait != 24*time.Hour {
		t.Fatalf("second lost wait=%s", wait)
	}

	// A corrupt budget grants nothing.
	if err := os.WriteFile(recoveryBudgetPathFor(networkJwtPath), []byte("bad"), 0600); err != nil {
		t.Fatal(err)
	}
	if granted, _ := r.reserve(slotA); granted {
		t.Fatal("corrupt budget allowed a create")
	}
}

func TestRecoveryManySlotsSpacing(t *testing.T) {
	networkJwtPath := portRecoveryDir(t)
	now := time.Unix(5000, 0)
	r := newIdentityRecovery()
	r.spacingJitter = 0
	r.now = func() time.Time { return now }
	start := now
	for i := 0; i < 100; i++ {
		slot := recoverySlot{networkJwtPath: networkJwtPath, key: string(rune('a'+i%26)) + string(rune('0'+i/26))}
		for {
			granted, wait := r.reserve(slot)
			if granted {
				break
			}
			if wait <= 0 {
				t.Fatal("closed window without wait")
			}
			now = now.Add(wait)
		}
		b, err := r.readBudget(networkJwtPath)
		if err != nil {
			t.Fatal(err)
		}
		if gap := b.Next.Sub(now); gap != r.spacing {
			t.Fatalf("slot %d spacing %s", i, gap)
		}
	}
	if elapsed := now.Sub(start); elapsed != 99*r.spacing {
		t.Fatalf("100 slots elapsed = %s, want %s", elapsed, 99*r.spacing)
	}
}

func TestRecoveryDispatchSpacingFollowsAdmission(t *testing.T) {
	networkJwtPath := portRecoveryDir(t)
	now := time.Unix(9000, 0)
	r := newIdentityRecovery()
	r.spacingJitter = 0
	r.now = func() time.Time { return now }
	slot := recoverySlot{turn: &recoveryTurn{}, networkJwtPath: networkJwtPath, clientJwtPath: filepath.Join(t.TempDir(), "a"), key: "a"}
	if granted, _ := r.reserve(slot); !granted {
		t.Fatal("no turn")
	}
	// The admission gate held the turn for a minute before it could send.
	now = now.Add(time.Minute)
	release, err := r.sendTurn(context.Background(), slot, func() bool { return true })
	if err != nil {
		t.Fatalf("sendTurn: %v", err)
	}
	release()
	b, err := r.readBudget(networkJwtPath)
	if err != nil {
		t.Fatal(err)
	}
	if want := now.Add(r.spacing); !b.Next.Equal(want) {
		t.Fatalf("Next = %s, want %s (spacing must start at dispatch)", b.Next, want)
	}
	if want := now.Add(r.slotCooldown); !b.Slots[recoverySlotName("a")].Equal(want) {
		t.Fatalf("slot cooldown = %s, want %s", b.Slots[recoverySlotName("a")], want)
	}

	// A refusal hold set after the turn was reserved stops the send and
	// gives the slot's day back.
	now = time.Unix(9500, 0)
	r2 := newIdentityRecovery()
	r2.spacingJitter = 0
	r2.now = func() time.Time { return now }
	slot2 := recoverySlot{turn: &recoveryTurn{}, networkJwtPath: networkJwtPath, clientJwtPath: filepath.Join(t.TempDir(), "b"), key: "b"}
	if granted, _ := r2.reserve(slot2); !granted {
		t.Fatal("no turn for second slot")
	}
	recordRecoveryHold(networkJwtPath, "", time.Hour, now)
	if _, err := r2.sendTurn(context.Background(), slot2, func() bool { return true }); !errors.Is(err, errProviderSlotRestart) {
		t.Fatalf("sendTurn during hold = %v, want restart", err)
	}
	b, err = r2.readBudget(networkJwtPath)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := b.Slots[recoverySlotName("b")]; ok {
		t.Fatal("a refused turn kept the slot cooldown")
	}
}

func TestRecoveryRefusalHoldSurvivesSuccess(t *testing.T) {
	networkJwtPath := portRecoveryDir(t)
	now := time.Unix(11000, 0)
	r := newIdentityRecovery()
	r.now = func() time.Time { return now }
	slot := recoverySlot{networkJwtPath: networkJwtPath, key: "a", turn: &recoveryTurn{}}
	recordRecoveryHold(networkJwtPath, "", time.Hour, now)
	r.recordSuccess(slot)
	b, err := r.readBudget(networkJwtPath)
	if err != nil {
		t.Fatal(err)
	}
	if b.Refusals != 1 {
		t.Fatalf("active hold refusal count cleared by success: %d", b.Refusals)
	}
	now = now.Add(2 * time.Hour)
	r.recordSuccess(slot)
	b, err = r.readBudget(networkJwtPath)
	if err != nil {
		t.Fatal(err)
	}
	if b.Refusals != 0 {
		t.Fatalf("expired hold refusal count = %d, want 0", b.Refusals)
	}
}

func TestRecoveryStartupCustody(t *testing.T) {
	for _, mode := range []string{"mismatched", "bad-id", "empty-token", "wrong-network", "corrupt", "hold"} {
		t.Run(mode, func(t *testing.T) {
			setHotRestart(t, true)
			dir := shortStateDir(t)
			t.Setenv("URNETWORK_STATE_DIR", dir)
			networkPath := filepath.Join(dir, "jwt")
			storePath := filepath.Join(dir, ".client_jwts.json")
			restoreStore := withGlobalStore(t, storePath)
			defer restoreStore()
			now := time.Now()
			network := connect.NewId().String()
			account := createFakeJWTWithClaims(map[string]interface{}{
				"network_id": network,
				"exp":        float64(now.Add(48 * time.Hour).Unix()),
			})
			if err := os.WriteFile(networkPath, []byte(account), 0600); err != nil {
				t.Fatal(err)
			}
			id := connect.NewId()
			oldToken := createFakeJWTWithClaims(map[string]interface{}{
				"network_id": network,
				"client_id":  id.String(),
				"exp":        float64(now.Add(time.Hour).Unix()),
			})
			entry := clientJWTEntry{ByClientJWT: oldToken, ClientID: id.String(), NetworkID: network, MintedAt: now}
			key := "direct"
			switch mode {
			case "mismatched":
				entry.ByClientJWT = createFakeJWTWithClaims(map[string]interface{}{
					"network_id": network,
					"client_id":  connect.NewId().String(),
					"exp":        float64(now.Add(time.Hour).Unix()),
				})
			case "bad-id":
				entry.ClientID = "broken"
			case "empty-token":
				entry.ByClientJWT = ""
			case "wrong-network":
				entry.ByClientJWT = createFakeJWTWithClaims(map[string]interface{}{
					"network_id": connect.NewId().String(),
					"client_id":  id.String(),
					"exp":        float64(now.Add(time.Hour).Unix()),
				})
			case "corrupt":
				if err := os.WriteFile(storePath, []byte("{"), 0600); err != nil {
					t.Fatal(err)
				}
				key = "new"
			case "hold":
				recordRecoveryHold(networkPath, "", time.Hour, now)
				key = "new"
			}
			if mode != "corrupt" && mode != "hold" {
				if err := loadGlobalClientJWTStore().Put(key, entry); err != nil {
					t.Fatal(err)
				}
			}
			orig := renewClientJWTFn
			defer func() { renewClientJWTFn = orig }()
			renewals := 0
			renewClientJWTFn = func(_ context.Context, _, _ string, clientID connect.Id, _ string, _ *connect.ClientStrategy) (string, error) {
				renewals++
				if clientID != id {
					t.Fatalf("wrong renewal target %v", clientID)
				}
				return oldToken, nil
			}
			mint := newFakeMint()
			cfg := clientJWTProvideConfig{
				NetworkJwtPath: networkPath,
				ClientJwtPath:  filepath.Join(dir, ".provider.jwt"),
				IdentityKey:    key,
				ApiUrl:         "https://api.invalid.example",
				Description:    "test",
				Mint:           mint.mint,
			}
			got, gotID, reused, err := provideClientJWT(context.Background(), cfg)
			switch mode {
			case "mismatched", "empty-token":
				if err != nil || !reused || gotID != id || got != oldToken || renewals == 0 || mint.calls != 0 {
					t.Fatalf("%s: token=%q id=%v reused=%v err=%v renewals=%d mints=%d", mode, got, gotID, reused, err, renewals, mint.calls)
				}
			case "bad-id":
				if err != nil || !reused || gotID != id || got != oldToken || mint.calls != 0 {
					t.Fatalf("bad-id: token=%q id=%v reused=%v err=%v mints=%d", got, gotID, reused, err, mint.calls)
				}
				saved, ok := loadGlobalClientJWTStore().Get(key)
				if !ok || saved.ClientID != id.String() {
					t.Fatalf("repair did not persist: %+v ok=%v", saved, ok)
				}
			default:
				var deferred *storedRenewalFailure
				if !errors.As(err, &deferred) || reused || mint.calls != 0 {
					t.Fatalf("%s: token=%q reused=%v err=%v mints=%d, want deferred failure", mode, got, reused, err, mint.calls)
				}
			}
		})
	}
}

func TestRecoveryConfirmationSafety(t *testing.T) {
	for _, mode := range []string{"account", "wrong-network", "rate", "expired", "wrong-id", "replace", "salvage"} {
		t.Run(mode, func(t *testing.T) {
			setHotRestart(t, true)
			dir := shortStateDir(t)
			t.Setenv("URNETWORK_STATE_DIR", dir)
			networkPath := filepath.Join(dir, "jwt")
			storePath := filepath.Join(dir, ".client_jwts.json")
			restoreStore := withGlobalStore(t, storePath)
			defer restoreStore()
			now := time.Now()
			network := connect.NewId().String()
			account := createFakeJWTWithClaims(map[string]interface{}{
				"network_id": network,
				"exp":        float64(now.Add(48 * time.Hour).Unix()),
			})
			if err := os.WriteFile(networkPath, []byte(account), 0600); err != nil {
				t.Fatal(err)
			}
			id := connect.NewId()
			oldToken := createFakeJWTWithClaims(map[string]interface{}{
				"network_id": network,
				"client_id":  id.String(),
				"exp":        float64(now.Add(time.Hour).Unix()),
			})
			entry := clientJWTEntry{ByClientJWT: oldToken, ClientID: id.String(), NetworkID: network, MintedAt: now}
			if err := loadGlobalClientJWTStore().Put("direct", entry); err != nil {
				t.Fatal(err)
			}
			d := &damagedStoredIdentity{Account: account, Confirm: true, Entry: entry}
			calls := 0
			decision, salvaged, err := handleDamagedSavedIdentity(
				context.Background(), d, account, networkPath, "direct", loadGlobalClientJWTStore(),
				func(context.Context, string, connect.Id) (string, error) {
					calls++
					switch mode {
					case "wrong-network":
						return createFakeJWTWithClaims(map[string]interface{}{"network_id": connect.NewId().String(), "client_id": id.String(), "exp": float64(now.Add(time.Hour).Unix())}), nil
					case "rate":
						return "", &connect.HttpStatusError{StatusCode: 429, RetryAfter: time.Hour}
					case "expired":
						return createFakeJWTWithClaims(map[string]interface{}{"network_id": network, "client_id": id.String(), "exp": float64(now.Add(-time.Hour).Unix())}), nil
					case "wrong-id":
						return createFakeJWTWithClaims(map[string]interface{}{"network_id": network, "client_id": connect.NewId().String(), "exp": float64(now.Add(time.Hour).Unix())}), nil
					case "replace":
						return "", errClientMissing
					case "salvage":
						return createFakeJWTWithClaims(map[string]interface{}{"network_id": network, "client_id": id.String(), "exp": float64(now.Add(24 * time.Hour).Unix())}), nil
					default:
						return "", errClientMissing
					}
				},
				func(ctx context.Context, _ time.Duration) error { return ctx.Err() },
				func() bool { return mode != "account" },
			)
			defer identityRecoveryClear("direct")
			switch mode {
			case "replace":
				if decision != replaceDamagedIdentity || err != nil || calls != 1 {
					t.Fatalf("replace: decision=%v calls=%d err=%v", decision, calls, err)
				}
				if _, ok := identityWaitingKeys.Load("direct"); !ok {
					t.Fatal("a confirmed loss stopped waiting for its turn")
				}
			case "salvage":
				if decision != salvagedDamagedIdentity || err != nil || salvaged.ClientID != id.String() {
					t.Fatalf("salvage: decision=%v err=%v entry=%+v", decision, err, salvaged)
				}
				if stored, _ := loadGlobalClientJWTStore().Get("direct"); stored.ByClientJWT != salvaged.ByClientJWT {
					t.Fatal("salvaged login was not stored")
				}
			default:
				if decision != retryDamagedIdentity || err == nil {
					t.Fatalf("%s: decision=%v err=%v", mode, decision, err)
				}
				if mode == "account" && calls != 0 {
					t.Fatal("renewal ran before the account changed check")
				}
				if mode == "rate" {
					b, err := readRecoveryBudgetFile(recoveryBudgetPathFor(networkPath), time.Now())
					if err != nil || b.Refusals != 1 {
						t.Fatalf("missing hold: %+v %v", b, err)
					}
				}
			}
		})
	}
}

func TestRecoveryDamagedStartupExemption(t *testing.T) {
	for _, mode := range []string{"cancel", "defer", "salvage"} {
		t.Run(mode, func(t *testing.T) {
			dir := shortStateDir(t)
			t.Setenv("URNETWORK_STATE_DIR", dir)
			networkPath := filepath.Join(dir, "jwt")
			if err := os.WriteFile(networkPath, []byte("synthetic-sign-in"), 0600); err != nil {
				t.Fatal(err)
			}
			restoreStore := withGlobalStore(t, filepath.Join(dir, ".client_jwts.json"))
			defer restoreStore()
			now := time.Now()
			network := connect.NewId().String()
			id := connect.NewId()
			account := createFakeJWTWithClaims(map[string]interface{}{"network_id": network, "exp": float64(now.Add(48 * time.Hour).Unix())})
			oldToken := createFakeJWTWithClaims(map[string]interface{}{"network_id": network, "client_id": id.String(), "exp": float64(now.Add(time.Hour).Unix())})
			entry := clientJWTEntry{ByClientJWT: oldToken, ClientID: id.String(), NetworkID: network, MintedAt: now}
			if err := loadGlobalClientJWTStore().Put("direct", entry); err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			key := "direct"
			defer identityRecoveryClear(key)
			checkWaiting := func() {
				if _, ok := identityWaitingKeys.Load(key); !ok || !identityRecoveryExempted(key, time.Now()) {
					t.Error("startup exposed slot during recovery")
				}
			}
			d := &damagedStoredIdentity{Account: account, Confirm: true, Entry: entry}
			decision, _, err := handleDamagedSavedIdentity(ctx, d, account, networkPath, key, loadGlobalClientJWTStore(),
				func(context.Context, string, connect.Id) (string, error) {
					checkWaiting()
					if mode == "salvage" {
						return createFakeJWTWithClaims(map[string]interface{}{"network_id": network, "client_id": id.String(), "exp": float64(now.Add(24 * time.Hour).Unix())}), nil
					}
					return "", errClientMissing
				},
				func(ctx context.Context, _ time.Duration) error {
					checkWaiting()
					if mode == "cancel" {
						cancel()
					}
					if mode == "defer" {
						return nil
					}
					return ctx.Err()
				},
				func() bool { return mode != "defer" && ctx.Err() == nil || mode == "salvage" })
			if mode == "cancel" {
				if decision != retryDamagedIdentity || !errors.Is(err, context.Canceled) {
					t.Fatal("confirmation ignored cancellation")
				}
			} else if mode == "salvage" {
				if decision != salvagedDamagedIdentity {
					t.Fatal("renewal failed", err)
				}
			} else {
				if decision != retryDamagedIdentity || err == nil {
					t.Fatal("account change was not deferred")
				}
			}
			if _, ok := identityWaitingKeys.Load(key); ok || identityRecoveryExempted(key, time.Now()) {
				t.Fatal("waiting state outlived a decision that did not replace")
			}
		})
	}
}

func TestRecoveryReaperFinalCheck(t *testing.T) {
	resetReapTestGlobals(t)
	base := time.Date(2026, 12, 28, 12, 0, 0, 0, time.UTC)
	pool := newReapTestPool(t,
		"198.51.100.10:443", "198.51.100.11:443", "198.51.100.12:443")
	entries := []minerDegradedProxyEntry{
		{Key: "198.51.100.10:443", Address: "198.51.100.10:443", DownFor: 40 * time.Minute, TotalRxBytes: 500, TotalTxBytes: 500},
		{Key: "198.51.100.11:443", Address: "198.51.100.11:443", DownFor: 40 * time.Minute, TotalRxBytes: 0, TotalTxBytes: 0},
		{Key: "198.51.100.12:443", Address: "198.51.100.12:443", DownFor: 40 * time.Minute, TotalRxBytes: 400, TotalTxBytes: 400},
	}
	reaper := newTestReaper(pool, base, entries)
	// The slot starts waiting for its identity while the reaper is deciding:
	// the final check before cancellation must release it.
	reaper.stillDegraded = func(key string) bool {
		if key == "198.51.100.11:443" {
			waitingForIdentity(key)
		}
		return true
	}
	t.Cleanup(func() { identityRecoveryClear("198.51.100.11:443") })
	result := reaper.cycle()
	if result.Reaped != 0 || len(pool.cancelledKeys()) != 0 {
		t.Fatalf("reaped %d cancelled=%v, want none for a slot waiting on its identity", result.Reaped, pool.cancelledKeys())
	}
}

func TestRecoveryProgressLineNamesCounts(t *testing.T) {
	dir := shortStateDir(t)
	t.Setenv("URNETWORK_STATE_DIR", dir)
	r := newIdentityRecovery()
	r.noteRejected("direct")
	line := r.progressLine()
	if !strings.Contains(line, "1 rejected") || !strings.Contains(line, "1 remaining") {
		t.Fatalf("progress line = %q", line)
	}
	identityRecoveryClear("direct")
}

// A repeated missing-client answer for the same saved client under an owning
// account sign-in reaches the confirmation path instead of deferring forever.
// The saved login is still kept until that confirmation completes.
func TestRecoveryMissingClientRepeatsToConfirmation(t *testing.T) {
	setHotRestart(t, true)
	dir := shortStateDir(t)
	t.Setenv("URNETWORK_STATE_DIR", dir)
	networkPath := filepath.Join(dir, "jwt")
	restoreStore := withGlobalStore(t, filepath.Join(dir, ".client_jwts.json"))
	defer restoreStore()
	now := time.Now()
	network := connect.NewId().String()
	account := createFakeJWTWithClaims(map[string]interface{}{"network_id": network, "exp": float64(now.Add(48 * time.Hour).Unix())})
	if err := os.WriteFile(networkPath, []byte(account), 0600); err != nil {
		t.Fatal(err)
	}
	id := connect.NewId()
	expired := createFakeJWTWithClaims(map[string]interface{}{
		"network_id": network,
		"client_id":  id.String(),
		"exp":        float64(now.Add(-time.Hour).Unix()),
	})
	if err := loadGlobalClientJWTStore().Put("direct", clientJWTEntry{ByClientJWT: expired, ClientID: id.String(), NetworkID: network, MintedAt: now.Add(-25 * time.Hour)}); err != nil {
		t.Fatal(err)
	}
	orig := renewClientJWTFn
	defer func() { renewClientJWTFn = orig }()
	renewClientJWTFn = func(context.Context, string, string, connect.Id, string, *connect.ClientStrategy) (string, error) {
		return "", errClientMissing
	}
	mint := newFakeMint()
	cfg := clientJWTProvideConfig{
		NetworkJwtPath: networkPath,
		ClientJwtPath:  filepath.Join(dir, ".provider.jwt"),
		IdentityKey:    "direct",
		ApiUrl:         "https://api.invalid.example",
		Description:    "test",
		Mint:           mint.mint,
	}
	got, gotID, reused, err := provideClientJWT(context.Background(), cfg)
	var deferred *storedRenewalFailure
	if !errors.As(err, &deferred) || !errors.Is(err, errClientMissing) || reused || got != "" || gotID != (connect.Id{}) || mint.calls != 0 {
		t.Fatalf("first provideClientJWT = token=%q id=%v reused=%v err=%v mints=%d, want the saved login deferred", got, gotID, reused, err, mint.calls)
	}
	got, gotID, reused, err = provideClientJWT(context.Background(), cfg)
	var damaged *damagedStoredIdentity
	if !errors.As(err, &damaged) || !damaged.Confirm || damaged.Entry.ClientID != id.String() || damaged.Account != account || reused || got != "" || gotID != (connect.Id{}) || mint.calls != 0 {
		t.Fatalf("repeated provideClientJWT = token=%q id=%v reused=%v err=%v mints=%d, want the confirmation path", got, gotID, reused, err, mint.calls)
	}
	if saved, ok := loadGlobalClientJWTStore().Get("direct"); !ok || saved.ByClientJWT != expired || saved.ClientID != id.String() {
		t.Fatalf("saved login = %+v ok=%v, want the expired token kept", saved, ok)
	}
}

// A client bearer for a sibling can get the same missing-client answer for an
// active client, so it never proves loss: repeated answers stay deferred and
// never reach the confirmation path or a replacement.
func TestRecoveryMissingClientSiblingBearerStaysDeferred(t *testing.T) {
	setHotRestart(t, true)
	dir := shortStateDir(t)
	t.Setenv("URNETWORK_STATE_DIR", dir)
	networkPath := filepath.Join(dir, "jwt")
	restoreStore := withGlobalStore(t, filepath.Join(dir, ".client_jwts.json"))
	defer restoreStore()
	now := time.Now()
	network := connect.NewId().String()
	sibling := createFakeJWTWithClaims(map[string]interface{}{
		"network_id": network,
		"client_id":  connect.NewId().String(),
		"exp":        float64(now.Add(48 * time.Hour).Unix()),
	})
	if err := os.WriteFile(networkPath, []byte(sibling), 0600); err != nil {
		t.Fatal(err)
	}
	id := connect.NewId()
	expired := createFakeJWTWithClaims(map[string]interface{}{
		"network_id": network,
		"client_id":  id.String(),
		"exp":        float64(now.Add(-time.Hour).Unix()),
	})
	if err := loadGlobalClientJWTStore().Put("direct", clientJWTEntry{ByClientJWT: expired, ClientID: id.String(), NetworkID: network, MintedAt: now.Add(-25 * time.Hour)}); err != nil {
		t.Fatal(err)
	}
	orig := renewClientJWTFn
	defer func() { renewClientJWTFn = orig }()
	renewClientJWTFn = func(context.Context, string, string, connect.Id, string, *connect.ClientStrategy) (string, error) {
		return "", errClientMissing
	}
	mint := newFakeMint()
	cfg := clientJWTProvideConfig{
		NetworkJwtPath: networkPath,
		ClientJwtPath:  filepath.Join(dir, ".provider.jwt"),
		IdentityKey:    "direct",
		ApiUrl:         "https://api.invalid.example",
		Description:    "test",
		Mint:           mint.mint,
	}
	for attempt := 1; attempt <= 3; attempt++ {
		_, _, reused, err := provideClientJWT(context.Background(), cfg)
		var deferred *storedRenewalFailure
		var damaged *damagedStoredIdentity
		if errors.As(err, &damaged) || !errors.As(err, &deferred) || !errors.Is(err, errClientMissing) || reused || mint.calls != 0 {
			t.Fatalf("attempt %d: err=%v reused=%v mints=%d, want a deferred failure that never confirms loss", attempt, err, reused, mint.calls)
		}
	}
	if saved, ok := loadGlobalClientJWTStore().Get("direct"); !ok || saved.ByClientJWT != expired || saved.ClientID != id.String() {
		t.Fatalf("saved login = %+v ok=%v, want the expired token kept", saved, ok)
	}
}

// A missing-client answer for a login whose own token names the same client
// and network keeps the saved login on doubt; a sibling bearer can get the
// same answer while the client is alive. The expired token is kept, never
// returned as a successful login.
func TestRecoveryMissingClientKeepsLoginOnDoubt(t *testing.T) {
	setHotRestart(t, true)
	dir := shortStateDir(t)
	t.Setenv("URNETWORK_STATE_DIR", dir)
	networkPath := filepath.Join(dir, "jwt")
	restoreStore := withGlobalStore(t, filepath.Join(dir, ".client_jwts.json"))
	defer restoreStore()
	now := time.Now()
	network := connect.NewId().String()
	account := createFakeJWTWithClaims(map[string]interface{}{"network_id": network, "exp": float64(now.Add(48 * time.Hour).Unix())})
	if err := os.WriteFile(networkPath, []byte(account), 0600); err != nil {
		t.Fatal(err)
	}
	id := connect.NewId()
	expired := createFakeJWTWithClaims(map[string]interface{}{
		"network_id": network,
		"client_id":  id.String(),
		"exp":        float64(now.Add(-time.Hour).Unix()),
	})
	if err := loadGlobalClientJWTStore().Put("direct", clientJWTEntry{ByClientJWT: expired, ClientID: id.String(), NetworkID: network, MintedAt: now.Add(-25 * time.Hour)}); err != nil {
		t.Fatal(err)
	}
	orig := renewClientJWTFn
	defer func() { renewClientJWTFn = orig }()
	renewClientJWTFn = func(context.Context, string, string, connect.Id, string, *connect.ClientStrategy) (string, error) {
		return "", errClientMissing
	}
	mint := newFakeMint()
	cfg := clientJWTProvideConfig{
		NetworkJwtPath: networkPath,
		ClientJwtPath:  filepath.Join(dir, ".provider.jwt"),
		IdentityKey:    "direct",
		ApiUrl:         "https://api.invalid.example",
		Description:    "test",
		Mint:           mint.mint,
	}
	got, gotID, reused, err := provideClientJWT(context.Background(), cfg)
	var deferred *storedRenewalFailure
	if !errors.As(err, &deferred) || !errors.Is(err, errClientMissing) || reused || got != "" || gotID != (connect.Id{}) || mint.calls != 0 {
		t.Fatalf("provideClientJWT = token=%q id=%v reused=%v err=%v mints=%d, want the saved login kept and the login deferred", got, gotID, reused, err, mint.calls)
	}
	if saved, ok := loadGlobalClientJWTStore().Get("direct"); !ok || saved.ByClientJWT != expired || saved.ClientID != id.String() {
		t.Fatalf("saved login = %+v ok=%v, want the expired token kept", saved, ok)
	}
}

// A 429 on a same-ID renewal records an account refusal hold for new clients.
func TestRecoveryRenewalRateLimitRecordsHold(t *testing.T) {
	setHotRestart(t, true)
	dir := shortStateDir(t)
	t.Setenv("URNETWORK_STATE_DIR", dir)
	networkPath := filepath.Join(dir, "jwt")
	restoreStore := withGlobalStore(t, filepath.Join(dir, ".client_jwts.json"))
	defer restoreStore()
	now := time.Now()
	network := connect.NewId().String()
	account := createFakeJWTWithClaims(map[string]interface{}{"network_id": network, "exp": float64(now.Add(48 * time.Hour).Unix())})
	if err := os.WriteFile(networkPath, []byte(account), 0600); err != nil {
		t.Fatal(err)
	}
	id := connect.NewId()
	expired := createFakeJWTWithClaims(map[string]interface{}{
		"network_id": network,
		"client_id":  id.String(),
		"exp":        float64(now.Add(-time.Hour).Unix()),
	})
	if err := loadGlobalClientJWTStore().Put("direct", clientJWTEntry{ByClientJWT: expired, ClientID: id.String(), NetworkID: network, MintedAt: now.Add(-25 * time.Hour)}); err != nil {
		t.Fatal(err)
	}
	orig := renewClientJWTFn
	defer func() { renewClientJWTFn = orig }()
	renewClientJWTFn = func(context.Context, string, string, connect.Id, string, *connect.ClientStrategy) (string, error) {
		return "", &connect.HttpStatusError{StatusCode: 429, RetryAfter: 7 * time.Second}
	}
	mint := newFakeMint()
	cfg := clientJWTProvideConfig{
		NetworkJwtPath: networkPath,
		ClientJwtPath:  filepath.Join(dir, ".provider.jwt"),
		IdentityKey:    "direct",
		ApiUrl:         "https://api.invalid.example",
		Description:    "test",
		Mint:           mint.mint,
	}
	_, _, reused, err := provideClientJWT(context.Background(), cfg)
	var deferred *storedRenewalFailure
	if !errors.As(err, &deferred) || reused || mint.calls != 0 {
		t.Fatalf("provideClientJWT = reused=%v err=%v mints=%d, want deferred", reused, err, mint.calls)
	}
	b, err := readRecoveryBudgetFile(recoveryBudgetPathFor(networkPath), time.Now())
	if err != nil || b.Refusals != 1 || !b.HoldUntil.After(time.Now()) {
		t.Fatalf("renewal 429 hold = %+v err=%v", b, err)
	}
}

// An unsuccessful renewal with no account token mints through custody instead
// of returning a saved token that names another client.
func TestRecoveryUnsuccessfulRenewalReachesMint(t *testing.T) {
	setHotRestart(t, true)
	dir := shortStateDir(t)
	t.Setenv("URNETWORK_STATE_DIR", dir)
	defer withGlobalStore(t, filepath.Join(dir, ".client_jwts.json"))()
	now := time.Now()
	network := connect.NewId().String()
	storedID := connect.NewId()
	claimedID := connect.NewId()
	saved := createFakeJWTWithClaims(map[string]interface{}{
		"network_id": network,
		"client_id":  claimedID.String(),
		"exp":        float64(now.Add(time.Hour).Unix()),
	})
	entry := clientJWTEntry{ByClientJWT: saved, ClientID: storedID.String(), NetworkID: network, MintedAt: now}
	if err := loadGlobalClientJWTStore().Put("direct", entry); err != nil {
		t.Fatal(err)
	}
	mint := newFakeMint()
	cfg := clientJWTProvideConfig{
		ClientJwtPath: filepath.Join(dir, ".provider.jwt"),
		IdentityKey:   "direct",
		ApiUrl:        "https://api.invalid.example",
		Description:   "test",
		Mint:          mint.mint,
	}
	got, gotID, reused, err := provideClientJWT(context.Background(), cfg)
	if err != nil || reused || mint.calls != 1 || got != mint.jwt || gotID != mint.id {
		t.Fatalf("provideClientJWT = token=%q id=%v reused=%v err=%v mints=%d, want the custody mint", got, gotID, reused, err, mint.calls)
	}
}
