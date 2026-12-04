package miner

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/urnetwork/sdk"

	"github.com/urfoundation/sn/miner/bandwidth"
)

func TestUniqueClientsRolling1hAnd24hAndLifetime(t *testing.T) {
	testExtenderState(t)
	dir := filepath.Dir(lifetimeMetricsPath())
	t0 := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)

	tr := newClientIdentityTracker(dir)
	tr.now = func() time.Time { return t0 }

	// Client A seen at t0 (will be >24h old at t0+25h).
	tr.Observe("11111111-1111-1111-1111-111111111111", t0)
	// Client B seen at t0+20h (inside 24h at t0+25h, outside 1h).
	tr.Observe("22222222-2222-2222-2222-222222222222", t0.Add(20*time.Hour))
	// Client C seen at t0+24h30m (inside 1h and 24h at t0+25h).
	tr.Observe("33333333-3333-3333-3333-333333333333", t0.Add(24*time.Hour+30*time.Minute))
	// Long-running Client D first seen at t0, still active at t0+24h45m.
	tr.Observe("44444444-4444-4444-4444-444444444444", t0)
	tr.Observe("44444444-4444-4444-4444-444444444444", t0.Add(24*time.Hour+45*time.Minute))
	tr.Flush()

	at := t0.Add(25 * time.Hour)
	snap := tr.Snapshot(at)
	if snap.Lifetime != 4 || snap.Day != 3 || snap.Hour != 2 {
		t.Fatalf("snapshot = %+v, want Lifetime=4 Day=3 Hour=2", snap)
	}

	// Reload from bbolt in a fresh tracker and verify exact persistence.
	reloaded := newClientIdentityTracker(dir)
	reloaded.now = func() time.Time { return at }
	reloaded.initialize()
	rsnap := reloaded.Snapshot(at)
	if rsnap.Lifetime != 4 || rsnap.Day != 3 || rsnap.Hour != 2 {
		t.Fatalf("reloaded snapshot = %+v, want Lifetime=4 Day=3 Hour=2", rsnap)
	}

	// Advance another 2 hours: C and D fall out of 1h window, B falls out of 24h window.
	later := at.Add(2 * time.Hour) // t0 + 27h (B was at +20h -> still in 24h; C/D outside 1h)
	lsnap := reloaded.Snapshot(later)
	if lsnap.Lifetime != 4 || lsnap.Day != 3 || lsnap.Hour != 0 {
		t.Fatalf("later snapshot = %+v, want Lifetime=4 Day=3 Hour=0", lsnap)
	}
}

func TestUniqueClientsNormalizationAndNoRawIDOnDisk(t *testing.T) {
	testExtenderState(t)
	dir := filepath.Dir(lifetimeMetricsPath())
	now := time.Date(2026, 12, 2, 10, 0, 0, 0, time.UTC)
	rawID := "ABCDEF12-3456-7890-ABCD-EF1234567890"

	tr := newClientIdentityTracker(dir)
	tr.now = func() time.Time { return now }
	tr.Observe("", now)
	tr.Observe("   ", now)
	tr.Observe(zeroClientIDString, now)
	tr.Observe(rawID, now)
	tr.Observe("  abcdef12-3456-7890-abcd-ef1234567890  ", now.Add(5*time.Second))
	tr.Flush()

	snap := tr.Snapshot(now.Add(10 * time.Second))
	if snap.Lifetime != 1 || snap.Day != 1 || snap.Hour != 1 {
		t.Fatalf("snapshot = %+v, want 1/1/1", snap)
	}

	// Close store briefly to inspect raw file bytes and confirm privacy hashing.
	closeProviderStore()
	dbBytes, err := os.ReadFile(filepath.Join(dir, providerStoreFileName))
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(bytes.ToLower(dbBytes), bytes.ToLower([]byte(rawID))) {
		t.Fatal("raw client source ID must never be written to provider_state.db")
	}
}

func TestUniqueClientsContractAndBillingObservers(t *testing.T) {
	testExtenderState(t)
	peerID, err := sdk.ParseId("55555555-5555-5555-5555-555555555555")
	if err != nil {
		t.Fatal(err)
	}
	localID, err := sdk.ParseId("99999999-9999-9999-9999-999999999999")
	if err != nil {
		t.Fatal(err)
	}
	contract1, err := sdk.ParseId("10000000-0000-0000-0000-000000000001")
	if err != nil {
		t.Fatal(err)
	}
	contract2, err := sdk.ParseId("10000000-0000-0000-0000-000000000002")
	if err != nil {
		t.Fatal(err)
	}
	otherPeer, err := sdk.ParseId("66666666-6666-6666-6666-666666666666")
	if err != nil {
		t.Fatal(err)
	}

	// Ingress contract: peer is SourceId. Egress contract: same peer is DestinationId.
	observeContractUniqueClient(true, &sdk.ContractDetails{
		ContractId:           contract1,
		Status:               sdk.ContractStatusOpen,
		ContractTransferPath: sdk.NewTransferPath(peerID, localID, nil),
	})
	observeContractUniqueClient(false, &sdk.ContractDetails{
		ContractId:           contract2,
		Status:               sdk.ContractStatusOpen,
		ContractTransferPath: sdk.NewTransferPath(localID, peerID, nil),
	})
	if got := uniqueClients.Snapshot(time.Now()).Lifetime; got != 1 {
		t.Fatalf("same peer across ingress and egress must count once, got %d", got)
	}

	// Billing sampler open contracts feed another distinct client.
	ingressList := sdk.NewContractDetailsList()
	ingressList.Add(&sdk.ContractDetails{
		ContractId:           contract1,
		Status:               sdk.ContractStatusOpen,
		ContractTransferPath: sdk.NewTransferPath(otherPeer, localID, nil),
	})
	sampler := &proxyBillingSampler{bw: &bandwidth.ProxyBandwidth{}}
	sampler.sampleClients(&fakeUniqueClientBillingSource{ingress: ingressList})
	if got := uniqueClients.Snapshot(time.Now()).Lifetime; got != 2 {
		t.Fatalf("billing sampler open contract should record second peer, got %d", got)
	}
}

type fakeUniqueClientBillingSource struct {
	ingress *sdk.ContractDetailsList
	egress  *sdk.ContractDetailsList
}

func (f *fakeUniqueClientBillingSource) GetProviderPacketStats() *sdk.PacketStats { return nil }
func (f *fakeUniqueClientBillingSource) GetProviderIngressContractStats() *sdk.ContractStats {
	return nil
}
func (f *fakeUniqueClientBillingSource) GetProviderEgressContractStats() *sdk.ContractStats {
	return nil
}
func (f *fakeUniqueClientBillingSource) GetProviderIngressContractDetails() *sdk.ContractDetailsList {
	return f.ingress
}
func (f *fakeUniqueClientBillingSource) GetProviderEgressContractDetails() *sdk.ContractDetailsList {
	return f.egress
}

func TestSnapshotAndControlSocketLifetimeResets(t *testing.T) {
	testExtenderState(t)
	minerSnapshot.reset()
	t.Cleanup(func() { minerSnapshot.reset() })

	// Register a live bandwidth registry so snapshot.Traffic is populated.
	reg := bandwidth.NewRegistry()
	bw := reg.Register(0)
	bw.BillableRx.Store(100)
	bw.TotalRx.Store(250)
	controlRuntime.mu.Lock()
	prevReg := controlRuntime.registry
	controlRuntime.registry = reg
	controlRuntime.mu.Unlock()
	t.Cleanup(func() {
		controlRuntime.mu.Lock()
		controlRuntime.registry = prevReg
		controlRuntime.mu.Unlock()
	})

	lifetimeStore.initialize()
	lifetimeStore.AddTraffic(1200, 3400)
	lifetimeStore.Flush()

	uniqueClients.initialize()
	uniqueClients.Observe("77777777-7777-7777-7777-777777777777", time.Now())
	uniqueClients.Observe("88888888-8888-8888-8888-888888888888", time.Now())
	uniqueClients.Flush()

	snap, err := buildMinerSnapshot()
	if err != nil {
		t.Fatal(err)
	}
	if snap.Traffic == nil || snap.Traffic.LifetimeBillableBytes == nil || snap.Traffic.LifetimeTotalBytes == nil {
		t.Fatalf("snapshot traffic missing lifetime totals: %+v", snap.Traffic)
	}
	if *snap.Traffic.LifetimeBillableBytes != 1200 || *snap.Traffic.LifetimeTotalBytes != 3400 {
		t.Fatalf("snapshot lifetime traffic = %d/%d, want 1200/3400",
			*snap.Traffic.LifetimeBillableBytes, *snap.Traffic.LifetimeTotalBytes)
	}
	if snap.UniqueClients == nil || snap.UniqueClients.Lifetime != 2 || snap.UniqueClients.Day != 2 || snap.UniqueClients.Hour != 2 {
		t.Fatalf("snapshot unique_clients = %+v, want 2/2/2", snap.UniqueClients)
	}

	// Verify JSON wire field names match urnet-tools expectations.
	wire, err := json.Marshal(snap)
	if err != nil {
		t.Fatal(err)
	}
	var decoded map[string]any
	if err := json.Unmarshal(wire, &decoded); err != nil {
		t.Fatal(err)
	}
	trMap := decoded["traffic"].(map[string]any)
	if trMap["lifetime_billable_bytes"].(float64) != 1200 || trMap["lifetime_total_bytes"].(float64) != 3400 {
		t.Fatalf("unexpected wire traffic fields: %v", trMap)
	}
	ucMap := decoded["unique_clients"].(map[string]any)
	if ucMap["lifetime"].(float64) != 2 || ucMap["hour"].(float64) != 2 || ucMap["day"].(float64) != 2 {
		t.Fatalf("unexpected wire unique_clients fields: %v", ucMap)
	}

	// Control socket guarded resets reject missing/wrong confirmation.
	state := newControlState()
	if resp := handleControlRequest(state, controlRequest{Cmd: "reset_lifetime_traffic", Value: "reset"}); resp.OK {
		t.Fatalf("lowercase reset must be rejected: %+v", resp)
	}
	if resp := handleControlRequest(state, controlRequest{Cmd: "reset_unique_clients", Value: ""}); resp.OK {
		t.Fatalf("empty unique-client reset must be rejected: %+v", resp)
	}

	// Confirmed resets clear persisted bbolt values.
	if resp := handleControlRequest(state, controlRequest{Cmd: "reset_lifetime_traffic", Value: "RESET"}); !resp.OK {
		t.Fatalf("confirmed traffic reset failed: %+v", resp)
	}
	if resp := handleControlRequest(state, controlRequest{Cmd: "reset_unique_clients", Value: "RESET"}); !resp.OK {
		t.Fatalf("confirmed unique-client reset failed: %+v", resp)
	}

	after, err := buildMinerSnapshot()
	if err != nil {
		t.Fatal(err)
	}
	if *after.Traffic.LifetimeBillableBytes != 0 || *after.Traffic.LifetimeTotalBytes != 0 {
		t.Fatalf("traffic after reset = %d/%d, want 0/0", *after.Traffic.LifetimeBillableBytes, *after.Traffic.LifetimeTotalBytes)
	}
	if after.UniqueClients.Lifetime != 0 || after.UniqueClients.Day != 0 || after.UniqueClients.Hour != 0 {
		t.Fatalf("unique_clients after reset = %+v, want 0/0/0", after.UniqueClients)
	}
}

func TestUniqueClientsRejectsRetiredSlotAndClosedContractDetails(t *testing.T) {
	testExtenderState(t)

	localID, err := sdk.ParseId("99999999-9999-9999-9999-999999999999")
	if err != nil {
		t.Fatal(err)
	}
	retiredPeer, err := sdk.ParseId("11111111-1111-1111-1111-111111111111")
	if err != nil {
		t.Fatal(err)
	}
	closedPeer, err := sdk.ParseId("22222222-2222-2222-2222-222222222222")
	if err != nil {
		t.Fatal(err)
	}
	tombstonePeer, err := sdk.ParseId("33333333-3333-3333-3333-333333333333")
	if err != nil {
		t.Fatal(err)
	}
	cRetired, err := sdk.ParseId("10000000-0000-0000-0000-000000000010")
	if err != nil {
		t.Fatal(err)
	}
	cClosed, err := sdk.ParseId("10000000-0000-0000-0000-000000000011")
	if err != nil {
		t.Fatal(err)
	}
	cTombstone, err := sdk.ParseId("10000000-0000-0000-0000-000000000012")
	if err != nil {
		t.Fatal(err)
	}

	totals := &contractOutcomeTotals{}
	retiredSlot := totals.register()
	retiredDir := &contractOutcomeDirection{totals: totals, slot: retiredSlot, feed: contractFeedIngress}
	totals.retire(retiredSlot)

	// Late detail on a retired slot must not record a unique client.
	retiredDir.ContractDetailsChanged(&sdk.ContractDetails{
		ContractId:           cRetired,
		Status:               sdk.ContractStatusOpen,
		ContractTransferPath: sdk.NewTransferPath(retiredPeer, localID, nil),
	})
	if got := uniqueClients.Snapshot(time.Now()).Lifetime; got != 0 {
		t.Fatalf("retired slot recorded unique client: lifetime=%d, want 0", got)
	}

	// Active slot: open then close contract, reset unique clients, then replay a duplicate tombstone.
	activeSlot := totals.register()
	activeDir := &contractOutcomeDirection{totals: totals, slot: activeSlot, feed: contractFeedIngress}
	activeDir.ContractDetailsChanged(&sdk.ContractDetails{
		ContractId:           cClosed,
		Status:               sdk.ContractStatusOpen,
		ContractTransferPath: sdk.NewTransferPath(closedPeer, localID, nil),
	})
	activeDir.ContractDetailsChanged(&sdk.ContractDetails{
		ContractId:           cClosed,
		Status:               sdk.ContractStatusClosed,
		ContractTransferPath: sdk.NewTransferPath(closedPeer, localID, nil),
	})
	if err := uniqueClients.Reset(time.Now()); err != nil {
		t.Fatal(err)
	}
	// Duplicate close tombstone for an already-closed contract must be ignored.
	activeDir.ContractDetailsChanged(&sdk.ContractDetails{
		ContractId:           cClosed,
		Status:               sdk.ContractStatusClosed,
		ContractTransferPath: sdk.NewTransferPath(closedPeer, localID, nil),
	})
	if got := uniqueClients.Snapshot(time.Now()).Lifetime; got != 0 {
		t.Fatalf("duplicate closed tombstone recorded unique client: lifetime=%d, want 0", got)
	}

	// First-seen tombstone on an active slot must remain eligible.
	activeDir.ContractDetailsChanged(&sdk.ContractDetails{
		ContractId:           cTombstone,
		Status:               sdk.ContractStatusClosed,
		ContractTransferPath: sdk.NewTransferPath(tombstonePeer, localID, nil),
	})
	if got := uniqueClients.Snapshot(time.Now()).Lifetime; got != 1 {
		t.Fatalf("first-seen tombstone on active slot not recorded: lifetime=%d, want 1", got)
	}
}

func TestUniqueClientsSnapshotResetConsistency(t *testing.T) {
	t0 := time.Date(2026, 12, 2, 10, 0, 0, 0, time.UTC)
	t1 := t0.Add(time.Hour)

	for iter := 0; iter < 500; iter++ {
		tr := newClientIdentityTracker("")
		if err := tr.Reset(t0); err != nil {
			t.Fatal(err)
		}
		for i := 0; i < 64; i++ {
			tr.Observe(fmt.Sprintf("client-pre-%03d", i), t0)
		}
		// Warm the snapshot cache before Reset so stale cache invalidation is exercised too.
		if pre := tr.Snapshot(t0); pre.Lifetime != 64 || !pre.Since.Equal(t0) {
			t.Fatalf("pre snapshot = %+v, want Lifetime=64 Since=%v", pre, t0)
		}

		var wg sync.WaitGroup
		var stop atomic.Bool
		var mixed atomic.Bool
		var mixedMsg atomic.Value
		ready := make(chan struct{})

		wg.Add(1)
		go func() {
			defer wg.Done()
			close(ready)
			for !stop.Load() {
				snap := tr.Snapshot(t1)
				if snap.Lifetime > 0 && snap.Since.Equal(t1) {
					mixed.Store(true)
					mixedMsg.Store(fmt.Sprintf("pre-reset count %d mixed with post-reset Since %v", snap.Lifetime, snap.Since))
					return
				}
				if snap.Lifetime == 0 && snap.Since.Equal(t0) {
					mixed.Store(true)
					mixedMsg.Store(fmt.Sprintf("post-reset count 0 mixed with pre-reset Since %v", snap.Since))
					return
				}
			}
		}()

		<-ready
		if err := tr.Reset(t1); err != nil {
			stop.Store(true)
			wg.Wait()
			t.Fatal(err)
		}
		stop.Store(true)
		wg.Wait()

		if mixed.Load() {
			t.Fatalf("iter %d: %v", iter, mixedMsg.Load())
		}
		post := tr.Snapshot(t1)
		if post.Lifetime != 0 || !post.Since.Equal(t1) {
			t.Fatalf("iter %d: post snapshot = %+v, want Lifetime=0 Since=%v", iter, post, t1)
		}
	}
}

func TestUniqueClientsResetClearsThrottleAndDigestTogether(t *testing.T) {
	// Pick a client ID whose key-cache shard precedes its digest shard so an
	// unsynchronized clearAllShards sweeps keys before seen.
	var targetID string
	for i := 0; i < 10000; i++ {
		cand := fmt.Sprintf("client-overlap-%05d", i)
		sum := sha256.Sum256([]byte(cand))
		if keyCacheShardIndex(cand) < 16 && sum[0] > 240 {
			targetID = cand
			break
		}
	}
	if targetID == "" {
		t.Fatal("failed to find client ID with key shard < digest shard")
	}

	now := time.Date(2026, 12, 2, 11, 0, 0, 0, time.UTC)
	tr := newClientIdentityTracker("")

	for iter := 0; iter < 500; iter++ {
		var stop atomic.Bool
		var wg sync.WaitGroup
		ready := make(chan struct{})
		wg.Add(1)
		go func() {
			defer wg.Done()
			close(ready)
			for !stop.Load() {
				tr.Observe(targetID, now)
			}
		}()
		<-ready
		if err := tr.Reset(now); err != nil {
			stop.Store(true)
			wg.Wait()
			t.Fatal(err)
		}
		stop.Store(true)
		wg.Wait()

		// First report after reset in the same second MUST be counted.
		tr.Observe(targetID, now)
		if got := tr.Snapshot(now).Lifetime; got != 1 {
			t.Fatalf("iter %d: post-reset same-second observation dropped (lifetime=%d, want 1)", iter, got)
		}
	}
}

func TestUniqueClientsRejectsPreResetObservationAndOlderResetBoundary(t *testing.T) {
	testExtenderState(t)
	dir := filepath.Dir(lifetimeMetricsPath())
	t1 := time.Date(2026, 12, 2, 12, 0, 0, 0, time.UTC)
	t2 := t1.Add(30 * time.Second)

	tr := newClientIdentityTracker(dir)
	tr.now = func() time.Time { return t2 }
	tr.Observe("before-reset", t1)
	tr.Flush()

	if err := tr.Reset(t2); err != nil {
		t.Fatal(err)
	}
	// Pre-reset observation arriving after reset completed must be ignored.
	tr.Observe("stale-pre-reset", t1)
	if got := tr.Snapshot(t2).Lifetime; got != 0 {
		t.Fatalf("pre-reset observation recorded after reset: lifetime=%d, want 0", got)
	}

	// An older reset timestamp must not move the reset boundary backwards.
	if err := tr.Reset(t1); err != nil {
		t.Fatal(err)
	}
	if got := tr.Snapshot(t2).Since; !got.Equal(t2) {
		t.Fatalf("older reset regressed boundary: since=%v, want %v", got, t2)
	}

	// Same-second observation at the reset boundary remains eligible.
	tr.Observe("post-reset-at-boundary", t2)
	if got := tr.Snapshot(t2).Lifetime; got != 1 {
		t.Fatalf("observation at reset boundary not recorded: lifetime=%d, want 1", got)
	}
}

// A reset boundary is a wall-clock instant. When the host clock is corrected
// backwards past it, the tracker used to reject every live observation until
// the clock caught up, and a second reset could not help because Reset keeps
// the older boundary.
func TestUniqueClientsAcceptLiveObservationsAfterABackwardClockCorrection(t *testing.T) {
	reset := time.Date(2026, 12, 3, 12, 0, 0, 0, time.UTC)
	corrected := reset.Add(-2 * time.Hour)

	tr := newClientIdentityTracker("")
	tr.now = func() time.Time { return reset }
	if err := tr.Reset(reset); err != nil {
		t.Fatalf("reset: %v", err)
	}

	// The clock is corrected two hours back after the reset.
	tr.now = func() time.Time { return corrected }
	tr.Observe("live-after-correction", corrected)
	if got := tr.Snapshot(corrected).Lifetime; got != 1 {
		t.Fatalf("live observation dropped after the clock correction: lifetime=%d, want 1", got)
	}

	// A timestamp from before the reset is not an observation: the corrected
	// clock cannot vouch for it, so it must not be counted.
	tr.Observe("pre-reset", reset.Add(-30*time.Second))
	if got := tr.Snapshot(corrected).Lifetime; got != 1 {
		t.Fatalf("a pre-reset timestamp was recorded after the correction: lifetime=%d, want 1", got)
	}

	// Another reset keeps the boundary where it was, which used to leave the
	// live path rejecting observations for as long as the offset lasted.
	if err := tr.Reset(corrected); err != nil {
		t.Fatalf("second reset: %v", err)
	}
	tr.Observe("live-after-second-reset", corrected)
	if got := tr.Snapshot(corrected).Lifetime; got != 1 {
		t.Fatalf("live observation dropped after a second reset: lifetime=%d, want 1", got)
	}
}

func TestClientIdentityTrackerBackwardClockCorrection(t *testing.T) {
	testExtenderState(t)
	dir := filepath.Dir(lifetimeMetricsPath())

	future := time.Date(2026, 12, 3, 12, 0, 0, 0, time.UTC)
	corrected := future.Add(-2 * time.Hour)

	tr := newClientIdentityTracker(dir)
	tr.now = func() time.Time { return future }
	tr.initialize()
	tr.Observe("clock-client", future)
	tr.Flush()

	// After a backward clock step, a far-future timestamp is excluded from
	// rolling windows until a real observation replaces it.
	tr.now = func() time.Time { return corrected }
	before := tr.Snapshot(corrected)
	if before.Lifetime != 1 || before.Hour != 0 || before.Day != 0 {
		t.Fatalf("before re-observation = %+v, want lifetime=1 hour=0 day=0", before)
	}

	// Re-observing at the corrected wall time replaces the future stamp in
	// memory and in bbolt.
	tr.Observe("clock-client", corrected)
	tr.Flush()

	after := tr.Snapshot(corrected)
	if after.Lifetime != 1 || after.Hour != 1 || after.Day != 1 {
		t.Fatalf("after re-observation = %+v, want lifetime=1 hour=1 day=1", after)
	}

	// Reload from bbolt and confirm the persisted timestamp is corrected, not future.
	reloaded := newClientIdentityTracker(dir)
	reloaded.now = func() time.Time { return corrected }
	reloaded.initialize()
	rsnap := reloaded.Snapshot(corrected)
	if rsnap.Lifetime != 1 || rsnap.Hour != 1 || rsnap.Day != 1 {
		t.Fatalf("reloaded at corrected time = %+v, want lifetime=1 hour=1 day=1", rsnap)
	}
	expired := reloaded.Snapshot(corrected.Add(65 * time.Minute))
	if expired.Lifetime != 1 || expired.Hour != 0 || expired.Day != 1 {
		t.Fatalf("reloaded after 65m = %+v, want lifetime=1 hour=0 day=1", expired)
	}

	// A small out-of-order duplicate within skew must not regress last-seen.
	t0 := corrected.Add(10 * time.Minute)
	reloaded.Observe("jitter-client", t0)
	reloaded.Observe("jitter-client", t0.Add(-30*time.Second))
	jsnap := reloaded.Snapshot(t0.Add(time.Hour - 10*time.Second))
	if jsnap.Hour != 1 {
		t.Fatalf("small duplicate regressed last-seen: hour=%d, want 1", jsnap.Hour)
	}
}

// mergeLoaded can replace a clock-ahead seen stamp with the client's real,
// older last sighting. It kept the recent copy of the ahead stamp, and
// Snapshot skips an ahead stamp only until the clock reaches it: the client
// then counted in the 1h and 24h windows with no observation behind it.
func TestUniqueClientsMergeLoadedDropsTheReplacedAheadStamp(t *testing.T) {
	now := time.Date(2026, 12, 3, 12, 0, 0, 0, time.UTC)
	ahead := now.Add(2 * time.Hour)
	tr := newClientIdentityTracker("")
	tr.now = func() time.Time { return now }

	tr.Observe("replaced-client", ahead)
	if got := tr.Snapshot(now).Day; got != 0 {
		t.Fatalf("ahead stamp counted before the clock reached it: day=%d, want 0", got)
	}

	// The load replaces the ahead stamp with the client's real last sighting,
	// two days old and outside the day window.
	digest := sha256.Sum256([]byte(normalizeClientSourceID("replaced-client")))
	tr.mergeLoaded(map[[32]byte]int64{digest: now.Add(-48 * time.Hour).Unix()}, now)
	if got := tr.Snapshot(now).Lifetime; got != 1 {
		t.Fatalf("lifetime=%d, want 1", got)
	}
	if got := tr.Snapshot(ahead).Day; got != 0 {
		t.Fatalf("the replaced ahead stamp counted once the clock reached it: day=%d, want 0", got)
	}

	// A replacement inside the day window still counts.
	recentID := "recent-client"
	tr.Observe(recentID, ahead)
	recentDigest := sha256.Sum256([]byte(normalizeClientSourceID(recentID)))
	tr.mergeLoaded(map[[32]byte]int64{recentDigest: now.Add(-time.Hour).Unix()}, now)
	if got := tr.Snapshot(now).Day; got != 1 {
		t.Fatalf("day=%d, want 1 (the replacement inside the window)", got)
	}
}

// A forward clock step must not cost the rolling windows their entries. The
// snapshot taken during the step evicts everything, and once the clock is
// corrected back the same clients are inside the window again.
func TestUniqueClientsSnapshotSurvivesAClockStepBack(t *testing.T) {
	t0 := time.Date(2026, 12, 2, 12, 0, 0, 0, time.UTC)
	tr := newClientIdentityTracker("")
	tr.now = func() time.Time { return t0 }
	tr.Observe("11111111-1111-1111-1111-111111111111", t0)
	tr.Observe("22222222-2222-2222-2222-222222222222", t0.Add(-2*time.Hour))

	if snap := tr.Snapshot(t0); snap.Lifetime != 2 || snap.Day != 2 || snap.Hour != 1 {
		t.Fatalf("before the step: %+v, want lifetime=2 day=2 hour=1", snap)
	}
	// The clock runs a day and a half ahead and a snapshot lands there.
	if snap := tr.Snapshot(t0.Add(36 * time.Hour)); snap.Lifetime != 2 || snap.Day != 0 || snap.Hour != 0 {
		t.Fatalf("during the step: %+v, want lifetime=2 day=0 hour=0", snap)
	}
	// Corrected back: both clients are inside their windows again.
	if snap := tr.Snapshot(t0.Add(time.Minute)); snap.Lifetime != 2 || snap.Day != 2 || snap.Hour != 1 {
		t.Fatalf("after the step: %+v, want lifetime=2 day=2 hour=1", snap)
	}
	// A later honest snapshot still evicts what has really aged out.
	if snap := tr.Snapshot(t0.Add(25 * time.Hour)); snap.Lifetime != 2 || snap.Day != 0 || snap.Hour != 0 {
		t.Fatalf("a day later: %+v, want lifetime=2 day=0 hour=0", snap)
	}
}

// A corrected sighting older than the eviction floor replaces the ahead one, so
// the ahead stamp must leave the rolling windows too.
func TestUniqueClientsCorrectedSightingBelowTheFloorDropsTheAheadStamp(t *testing.T) {
	t0 := time.Date(2026, 12, 2, 12, 0, 0, 0, time.UTC)
	ahead := t0.Add(36 * time.Hour)
	tr := newClientIdentityTracker("")
	tr.now = func() time.Time { return t0 }
	const id = "11111111-1111-1111-1111-111111111111"
	tr.Observe(id, ahead)
	if snap := tr.Snapshot(ahead); snap.Day != 1 {
		t.Fatalf("during the step: %+v, want day=1", snap)
	}
	tr.Observe(id, t0)
	if snap := tr.Snapshot(ahead); snap.Lifetime != 1 || snap.Day != 0 || snap.Hour != 0 {
		t.Fatalf("after the correction: %+v, want lifetime=1 day=0 hour=0", snap)
	}
}

// A store loaded while the clock runs ahead leaves entries out of the rolling
// map. Once the clock is corrected they are inside their windows again.
func TestUniqueClientsLoadDuringAClockStepKeepsTheWindows(t *testing.T) {
	t0 := time.Date(2026, 12, 2, 12, 0, 0, 0, time.UTC)
	ahead := t0.Add(36 * time.Hour)
	tr := newClientIdentityTracker("")
	tr.now = func() time.Time { return ahead }
	digest := sha256.Sum256([]byte(normalizeClientSourceID("11111111-1111-1111-1111-111111111111")))
	tr.mergeLoaded(map[[32]byte]int64{digest: t0.Unix()}, ahead)
	if snap := tr.Snapshot(t0.Add(time.Minute)); snap.Lifetime != 1 || snap.Day != 1 || snap.Hour != 1 {
		t.Fatalf("after the correction: %+v, want lifetime=1 day=1 hour=1", snap)
	}
	if snap := tr.Snapshot(ahead); snap.Day != 0 || snap.Hour != 0 {
		t.Fatalf("at the ahead time: %+v, want day=0 hour=0", snap)
	}
}
