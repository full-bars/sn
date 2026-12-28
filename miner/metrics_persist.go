package miner

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"sync"
	"sync/atomic"
	"time"

	"github.com/urfoundation/sn/miner/bandwidth"
	"github.com/urnetwork/connect"
)

// metrics_persist.go gives the miner's cumulative Prometheus counters a life
// longer than the process that counts them. They are plain atomics seeded at
// zero, so a restart (rolling upgrade, reboot, crash, hotswap) reset every
// urnet_*_total series and lost the per-node traffic history a restart-
// surviving attribution needs. This file restores those totals from a
// versioned JSON store in the miner's state directory before /metrics serves,
// and writes them back on a cadence and on shutdown. A HotSwap takeover
// catches the promoted process up to the parent's last flush, because the
// candidate registers its slots before the parent yields.
//
// The miner's counter surface is its own: per-proxy byte totals keyed by the
// bandwidth registry's index (proxyIdentityBandwidthIndex, stable across
// restarts for one proxy identity), and the control socket's command counts.
// There is no process-global aggregate to save, because the aggregate the
// traffic writer publishes is the sum over the registry. It is reconstructed
// instead: a restored registry entry is seeded with its stored totals, and
// retiredTotals adds the stored totals of the indices this process does not
// run, so the aggregate continues without counting a live proxy twice.
//
// What is NOT persisted, and why: gauges (they describe the current process),
// client counts, session ages, and Go runtime counters (GC cycles belong to
// this process). Only monotonic totals are stored.
//
// The store is deliberately separate from proxy.state and from the earnings
// lifetime store (metrics_seams.go seamLifetime). This is the raw counter
// surface /metrics exposes; folding it into an accounting ledger would double
// count what that ledger's own collectors add up.

const (
	// metricsCounterStoreVersion is bumped when the on-disk shape changes in a
	// way an older reader would misinterpret. A store written by a NEWER
	// version is left alone rather than guessed at; a store written by an
	// older one is read, because every field is additive and absent fields
	// simply stay zero.
	metricsCounterStoreVersion = 1

	// metricsCounterStoreName is the store's file name in the miner's state
	// directory.
	metricsCounterStoreName = ".metrics-counters.json"

	// defaultMetricsCounterFlushInterval is how often the store is rewritten.
	// It bounds what a SIGKILL can lose; 45s keeps that small without turning
	// a quiet node's state file into a write-rate item.
	defaultMetricsCounterFlushInterval = 45 * time.Second

	// metricsCounterProxyRetention drops per-proxy entries that have not been
	// live or flushed for this long. A proxy absent for a month is not coming
	// back with the same identity in any way that its old byte count should
	// follow.
	metricsCounterProxyRetention = 30 * 24 * time.Hour

	// metricsCounterProxyMaxEntries caps the per-proxy map even inside the
	// retention window. A node churning URL-sourced proxies can see thousands
	// of addresses; the oldest non-live entries are dropped first, so a live
	// proxy is never pruned by the cap.
	metricsCounterProxyMaxEntries = 2048

	// metricsCounterUnchangedRewriteAge is how stale the store may grow while
	// nothing changes. An idle node skips the write entirely (every write is a
	// temp file, an fsync, a rename and a directory fsync, which is what wears
	// an SD card), but saved_at is what an operator checks for liveness, so an
	// unchanged store is still refreshed this often.
	metricsCounterUnchangedRewriteAge = 24 * time.Hour

	// metricsCounterFinalLockWait bounds how long a save with no later tick
	// waits for the other process to finish its own save.
	metricsCounterFinalLockWait = 250 * time.Millisecond
	metricsCounterFinalLockStep = 10 * time.Millisecond
)

var (
	errMetricsCountersNewer   = errors.New("metrics counters: store written by a newer version")
	errMetricsCountersInvalid = errors.New("metrics counters: invalid store")
	errMetricsCountersBusy    = errors.New("metrics counters: store is locked")
)

// minerMetricsProxyCounters is one registry index's cumulative byte totals.
// LastSeen is restamped on every flush for a live entry, which is why the
// unchanged check ignores it.
type minerMetricsProxyCounters struct {
	TotalRx    uint64 `json:"total_rx"`
	TotalTx    uint64 `json:"total_tx"`
	BillableRx uint64 `json:"billable_rx"`
	BillableTx uint64 `json:"billable_tx"`
	// The engine's per-contract totals travel with billable because the two are
	// a cross-check: if only billable survived a restart, every restart would
	// reopen a drift between them that is a bookkeeping artifact, not traffic
	// the platform settled differently.
	ContractUsedIngress uint64 `json:"contract_used_ingress"`
	ContractUsedEgress  uint64 `json:"contract_used_egress"`
	// The IPv6 part of the four byte totals.
	TotalRxV6    uint64 `json:"total_rx_v6,omitempty"`
	TotalTxV6    uint64 `json:"total_tx_v6,omitempty"`
	BillableRxV6 uint64 `json:"billable_rx_v6,omitempty"`
	BillableTxV6 uint64 `json:"billable_tx_v6,omitempty"`
	LastSeen     int64  `json:"last_seen_unix"`
}

// minerMetricsControlCounters is the control socket's cumulative command
// counts, the miner's counterpart of the v33 provider's own counters.
type minerMetricsControlCounters struct {
	Acked uint64 `json:"acked"`
	Set   uint64 `json:"set"`
	Get   uint64 `json:"get"`
	Clear uint64 `json:"clear"`
}

// minerMetricsByteTotals is a sum of the byte fields, without LastSeen.
type minerMetricsByteTotals struct {
	TotalRx             uint64
	TotalTx             uint64
	BillableRx          uint64
	BillableTx          uint64
	ContractUsedIngress uint64
	ContractUsedEgress  uint64
}

func (t minerMetricsByteTotals) isZero() bool {
	return t.TotalRx == 0 && t.TotalTx == 0 && t.BillableRx == 0 && t.BillableTx == 0 &&
		t.ContractUsedIngress == 0 && t.ContractUsedEgress == 0
}

// minerMetricsV6Totals is the sum of the four IPv6 byte fields this process
// counted. It lives only in memory: the process-wide IPv6 series count only the
// running process. The store keeps the IPv6 part of each proxy's totals in
// minerMetricsProxyCounters.
type minerMetricsV6Totals struct {
	TotalRx    uint64
	TotalTx    uint64
	BillableRx uint64
	BillableTx uint64
}

func (t minerMetricsV6Totals) isZero() bool {
	return t.TotalRx == 0 && t.TotalTx == 0 && t.BillableRx == 0 && t.BillableTx == 0
}

// minerMetricsV6Retired is the IPv6 byte figure one retired registry record
// keeps contributing, and the record it came from. The record identifies the
// figure: the same record published live again adds its live counters instead,
// and a replacement record for the same index counts its bytes from zero.
type minerMetricsV6Retired struct {
	record *bandwidth.ProxyBandwidth
	totals minerMetricsV6Totals
}

// minerMetricsV6RetiredIndex is one registry index's IPv6 retirement state.
// total sums the final figures of every record that retired at this index, so
// a record that replaces a departed proxy adds to its predecessor's bytes
// instead of overwriting them. records remembers the most recent retirements by
// identity, because a record published live again contributes its live
// counters and the figure it contributed while retired has to leave total for
// as long as it is live.
type minerMetricsV6RetiredIndex struct {
	total   minerMetricsV6Totals
	records []minerMetricsV6Retired
}

// retiredV6Records is how many retired records of one index are remembered by
// identity. The entries past it stay counted in the index total; they only
// lose the live-again test, which reaches one publication back at most.
const retiredV6Records = 4

// minerMetricsCountersFile is the on-disk shape. PID and SavedAt are written
// for operators and for diagnosing a concurrent writer; they never decide
// whether a stored value is valid.
type minerMetricsCountersFile struct {
	Version int                               `json:"version"`
	SavedAt time.Time                         `json:"saved_at"`
	PID     int                               `json:"pid"`
	Proxies map[int]minerMetricsProxyCounters `json:"proxies,omitempty"`
	Control minerMetricsControlCounters       `json:"control"`
	// ClientIpv6 is connect.ClientIpv6Counters, the clients' IPv6 dial counts.
	ClientIpv6 map[string]uint64 `json:"client_ipv6,omitempty"`
	// Retired is the running total of entries a prune removed from Proxies.
	// Without it urnet_*_total would step DOWN when an index ages out or the
	// entry cap evicts it, and Prometheus reads a decrease as a counter reset,
	// reporting most of the node's lifetime total as new traffic.
	Retired minerMetricsByteTotals `json:"retired,omitempty"`
	// RetiredByProxy identifies the part of Retired that a live slot may
	// still hold in its counters. Older files only have the aggregate.
	RetiredByProxy map[int]minerMetricsProxyCounters `json:"retired_by_proxy,omitempty"`
}

// minerMetricsCounterSnapshot is what the store reads from the live process:
// the bandwidth registry keyed by its index, plus the control counters.
type minerMetricsCounterSnapshot struct {
	Proxies map[int]minerMetricsProxyCounters
	Control minerMetricsControlCounters
	// ClientIpv6 is the live clients' IPv6 dial counts.
	ClientIpv6 map[string]uint64
}

// metricsCounterStore owns the store's path, its clock, its write and its
// snapshot. All four are injectable so a test never sleeps, never touches the
// real state directory, and can count the exact number of writes.
type metricsCounterStore struct {
	mu   sync.Mutex
	path string

	now        func() time.Time
	write      func(path string, data []byte, perm os.FileMode) error
	snapshot   func() minerMetricsCounterSnapshot
	addControl func(minerMetricsControlCounters)
	// addClientIpv6 adds stored client dial counts into the live counters.
	addClientIpv6 func(map[string]uint64, bool)

	// base holds the pre-process totals per registry index: the seed for a
	// freshly registered proxy and the history a retired proxy keeps
	// contributing to the aggregate.
	base     map[int]minerMetricsProxyCounters
	restored bool
	// startedOver is set when restore found a damaged store. The next flush
	// replaces it, so its totals are gone and history starts over from zero.
	startedOver bool

	// savedUsageTotal and savedUsageDirect are the traffic of other processes,
	// the part of usage history this process does not count itself: what
	// restore found on disk plus what another writer (a draining HotSwap
	// parent) has stored since. They only grow.
	savedUsageTotal, savedUsageDirect usageHistoryCounters
	// usageSeenTotal and usageSeenDirect are the sums of the store as this
	// process last read or wrote it. Growth beyond them is another writer's;
	// this process's own bytes and prunes never add to savedUsage.
	usageSeenTotal, usageSeenDirect usageHistoryCounters

	// retired holds the totals of entries a prune removed from base. base no
	// longer carries them, so retiredTotals has to add them or the exported
	// lifetime total would fall.
	retired        minerMetricsByteTotals
	retiredByProxy map[int]minerMetricsProxyCounters
	// excludedRetired is the retired history that this live slot never held.
	// The remainder of retiredByProxy is already in the live counter.
	excludedRetired map[int]minerMetricsProxyCounters
	// expiredOverlap is the part of an expired record that a live slot still
	// holds in its counters.
	expiredOverlap map[int]minerMetricsProxyCounters

	// retiredV6Seen is the IPv6 bytes the records of each registry index
	// carried when they left, keyed by index. The base totals outlive a
	// departure through base and retired; the IPv6 counters are held only by
	// the live entry, so this is their only carrier. In memory on purpose: the
	// IPv6 counters are not persisted and the counter file format does not
	// change.
	retiredV6Seen map[int]*minerMetricsV6RetiredIndex

	// applied is how much of the STORED totals this process has already folded
	// into its live counters. A catch-up adds only the difference, so it can
	// run twice (takeover and post-drain) without double counting, and it can
	// add at all instead of taking the max, which discarded whichever side was
	// smaller: the parent's drain bytes or this process's own.
	inheritedPending map[int]minerMetricsProxyCounters
	pending          map[int]minerMetricsProxyCounters
	generation       map[int]uint64
	revision         uint64
	applied          map[int]minerMetricsProxyCounters
	known            map[int]minerMetricsProxyCounters
	appliedControl   minerMetricsControlCounters
	appliedClient    map[string]uint64

	// wait pauses between final save attempts.
	wait    func(time.Duration)
	waitNow func() time.Time

	// flushMu serialises flushes inside this process, so the periodic writer
	// and a shutdown flush cannot interleave their read-merge-write sequences.
	flushMu sync.Mutex

	stop   chan struct{}
	done   chan struct{}
	cancel context.CancelFunc
}

func newMetricsCounterStore(path string) *metricsCounterStore {
	return &metricsCounterStore{
		path:             path,
		now:              time.Now,
		wait:             time.Sleep,
		waitNow:          time.Now,
		write:            writeMetricsCounterBytes,
		snapshot:         metricsCounterLiveSnapshot,
		addControl:       addMinerControlCounters,
		addClientIpv6:    connect.AddClientIpv6Counters,
		base:             map[int]minerMetricsProxyCounters{},
		applied:          map[int]minerMetricsProxyCounters{},
		known:            map[int]minerMetricsProxyCounters{},
		pending:          map[int]minerMetricsProxyCounters{},
		inheritedPending: map[int]minerMetricsProxyCounters{},
		excludedRetired:  map[int]minerMetricsProxyCounters{},
		expiredOverlap:   map[int]minerMetricsProxyCounters{},
	}
}

// arm sets the store's path. It reports false when the store is already armed,
// so a second startup call (a hotswap takeover) does not restart the writer.
func (s *metricsCounterStore) arm(path string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.path != "" {
		return false
	}
	s.path = path
	return true
}

// storePath returns the current path, "" while the store is not armed.
func (s *metricsCounterStore) storePath() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.path
}

// load reads and validates the store.
func (s *metricsCounterStore) load() (minerMetricsCountersFile, error) {
	var file minerMetricsCountersFile
	path := s.storePath()
	if path == "" {
		return file, fmt.Errorf("metrics counters: empty path")
	}
	raw, err := readMetricsCounterBytes(path)
	if err != nil {
		return file, err
	}
	var header struct {
		Version int `json:"version"`
	}
	if err := json.Unmarshal(raw, &header); err != nil {
		return file, fmt.Errorf("%w: parse %s: %v", errMetricsCountersInvalid, path, err)
	}
	if header.Version > metricsCounterStoreVersion {
		return file, errMetricsCountersNewer
	}
	if header.Version < 1 {
		return file, fmt.Errorf("%w: parse %s: unknown version %d", errMetricsCountersInvalid, path, header.Version)
	}
	if err := json.Unmarshal(raw, &file); err != nil {
		return file, fmt.Errorf("%w: parse %s: %v", errMetricsCountersInvalid, path, err)
	}
	return file, nil
}

// restore seeds the pre-process totals and the control counters from disk. A
// missing or unreadable store is not a fatal error: the miner starts from zero
// exactly as it did before this feature, and the caller logs the reason. It
// must run before /metrics serves so the first scrape already sees the
// continued series. The second call is a no-op, because the totals are added
// into this process's counters and a second add would double them.
func (s *metricsCounterStore) restore() error {
	s.mu.Lock()
	if s.restored {
		s.mu.Unlock()
		return nil
	}
	s.mu.Unlock()

	file, err := s.load()
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			// Nothing to restore. Latch: a store that does not exist yet is
			// created by the first flush, not by a retry here.
			s.mu.Lock()
			s.restored = true
			s.mu.Unlock()
			return nil
		}
		if errors.Is(err, errMetricsCountersInvalid) {
			s.mu.Lock()
			s.startedOver = true
			s.mu.Unlock()
		}
		// Leave restored false: a transient read failure must not permanently
		// prevent a later restore from continuing the series.
		return err
	}

	s.mu.Lock()
	s.base = file.Proxies
	s.retired = file.Retired
	s.setRetiredByProxyLocked(file.RetiredByProxy)
	s.savedUsageTotal, s.savedUsageDirect = savedUsageTotals(file)
	s.usageSeenTotal, s.usageSeenDirect = s.savedUsageTotal, s.savedUsageDirect
	// The control counters are process-global and restore has just added the
	// stored value to them, so the baseline a catch-up adds on top is what
	// restore applied, not the live value it now reads.
	s.appliedControl = maxMinerControlCounters(s.appliedControl, file.Control)
	s.appliedClient = maxClientCounts(s.appliedClient, file.ClientIpv6)
	// Latch only after a successful load. Latching before it made a transient
	// read failure permanent for the life of the process.
	s.restored = true
	s.mu.Unlock()
	if s.addControl != nil {
		s.addControl(file.Control)
	}
	if s.addClientIpv6 != nil {
		s.addClientIpv6(file.ClientIpv6, false)
	}
	return nil
}

// savedUsageTotals sums a stored file the way usage history counts: every
// per-identity total plus what a prune moved into the retired sum, and the part
// of both that belongs to the direct slot at index 0. That is the store's own
// aggregate for a restored file (retiredTotals with no live slot), so the saved
// part of a history row and the exported urnet_*_total series start together.
func savedUsageTotals(file minerMetricsCountersFile) (total, direct usageHistoryCounters) {
	add := func(sum *usageHistoryCounters, totalRx, totalTx, billableRx, billableTx uint64) {
		for i, value := range [...]uint64{totalRx, totalTx, billableRx, billableTx} {
			sum[i] = saturatingAddUint64(sum[i], value)
		}
	}
	for _, c := range file.Proxies {
		add(&total, c.TotalRx, c.TotalTx, c.BillableRx, c.BillableTx)
	}
	add(&total, file.Retired.TotalRx, file.Retired.TotalTx, file.Retired.BillableRx, file.Retired.BillableTx)
	for _, c := range []minerMetricsProxyCounters{file.Proxies[0], file.RetiredByProxy[0]} {
		add(&direct, c.TotalRx, c.TotalTx, c.BillableRx, c.BillableTx)
	}
	return total, direct
}

// creditSavedUsageLocked adds what another writer stored since the last read or
// write of the store. It does nothing before a successful restore: history then
// has no saved part, and adding one later would read as new traffic. Caller
// holds s.mu and s.flushMu.
func (s *metricsCounterStore) creditSavedUsageLocked(file minerMetricsCountersFile) {
	if !s.restored {
		return
	}
	total, direct := savedUsageTotals(file)
	for i := range total {
		s.savedUsageTotal[i] = saturatingAddUint64(s.savedUsageTotal[i], subFloor(total[i], s.usageSeenTotal[i]))
		s.savedUsageDirect[i] = saturatingAddUint64(s.savedUsageDirect[i], subFloor(direct[i], s.usageSeenDirect[i]))
	}
	s.usageSeenTotal, s.usageSeenDirect = total, direct
}

// historyReady reports whether usage history can write rows, which needs the
// saved totals a restore provides, or the knowledge that there are none left. A
// store that a flush leaves alone (a newer version, a read error) can still
// bring its totals back, and history waits for those.
func (s *metricsCounterStore) historyReady() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.restored || s.startedOver
}

// savedUsage returns the totals of other processes, zero before restore ran.
func (s *metricsCounterStore) savedUsage() (total, direct usageHistoryCounters) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.savedUsageTotal, s.savedUsageDirect
}

// catchUp raises this process's counters to what another writer has already
// stored, and is the takeover counterpart of restore. A HotSwap candidate
// registers its slots before the parent yields, so the restore that runs at
// takeover only fills the base: those entries were created while the base was
// empty and count from zero, and because they are live the aggregate skips
// their stored totals. Raising them to the parent's numbers continues the
// series instead of dropping the parent's history for exactly the proxies this
// process runs.
//
// Every raise only moves a counter up, and takes the stored value instead of
// adding it, so a catch-up that runs after another writer flushed again, or
// runs twice over the same store, cannot double count.
func (s *metricsCounterStore) catchUp() error {
	path := s.storePath()
	if path == "" {
		return nil
	}
	s.flushMu.Lock()
	defer s.flushMu.Unlock()
	release, err := tryFileLock(path)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			if _, dirErr := os.Stat(filepath.Dir(path)); errors.Is(dirErr, fs.ErrNotExist) {
				return nil
			}
		}
		return err
	}
	defer release()

	file, err := s.load()
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		return err
	}

	// Registration and retirement take the registry locks before s.mu.
	// Copy the pointers without s.mu, then retry if either changed the
	// baselines before we could apply the import to that snapshot.
	var live map[int]*bandwidth.ProxyBandwidth
	for {
		s.mu.Lock()
		revision := s.revision
		s.mu.Unlock()
		live = catchUpLiveSnapshot()

		// Keep the lifetime fold out until both the counters and their
		// baselines reflect the import.
		lifetimeFoldMu.Lock()
		s.mu.Lock()
		if revision == s.revision {
			break
		}
		s.mu.Unlock()
		lifetimeFoldMu.Unlock()
	}

	var imported map[*bandwidth.ProxyBandwidth]lifetimeTrafficBaseline
	s.creditSavedUsageLocked(file)
	s.base = file.Proxies
	s.retired = file.Retired
	s.setRetiredByProxyLocked(file.RetiredByProxy)
	for index, bw := range live {
		if bw == nil {
			continue
		}
		overlap := s.liveRetirementOverlap(index)
		counters := addMetricsProxyCounters(file.Proxies[index], overlap)
		delta := addCounterDelta(bw, counters, s.known[index])
		if !delta.isZero() {
			if imported == nil {
				imported = make(map[*bandwidth.ProxyBandwidth]lifetimeTrafficBaseline)
			}
			cur := imported[bw]
			cur.addSaturating(delta)
			imported[bw] = cur
		}
		s.applied[index] = addMetricsProxyCounters(s.applied[index], proxyCountersDelta(counters, s.known[index]))
		s.known[index] = maxMinerProxyCounters(s.known[index], counters)
	}
	controlDelta := controlCountersDelta(file.Control, s.appliedControl)
	s.appliedControl = maxMinerControlCounters(s.appliedControl, file.Control)
	clientDelta := clientCountsDelta(file.ClientIpv6, s.appliedClient)
	s.appliedClient = maxClientCounts(s.appliedClient, file.ClientIpv6)
	s.mu.Unlock()
	if len(imported) > 0 {
		advanceLifetimeTrafficBaselinesLocked(imported)
	}
	lifetimeFoldMu.Unlock()
	if s.addControl != nil {
		s.addControl(controlDelta)
	}
	if s.addClientIpv6 != nil {
		s.addClientIpv6(clientDelta, false)
	}
	return nil
}

// raiseMinerControlCounters takes each control counter to at least the stored
// value. It is the raise counterpart of addMinerControlCounters, so a catch-up
// after a restore that already added the same counts changes nothing.
func raiseMinerControlCounters(c minerMetricsControlCounters) {
	raiseInt64(&controlCmdsAcked, c.Acked)
	raiseInt64(&controlCmdsSet, c.Set)
	raiseInt64(&controlCmdsGet, c.Get)
	raiseInt64(&controlCmdsClear, c.Clear)
}

// raiseMetricsProxyBandwidth takes a live entry's totals to at least the
// stored ones, and never lowers bytes this process already counted.
func raiseMetricsProxyBandwidth(bw *bandwidth.ProxyBandwidth, counters minerMetricsProxyCounters) {
	if bw == nil {
		return
	}
	raiseUint64(&bw.TotalRx, counters.TotalRx)
	raiseUint64(&bw.TotalTx, counters.TotalTx)
	raiseUint64(&bw.BillableRx, counters.BillableRx)
	raiseUint64(&bw.BillableTx, counters.BillableTx)
	raiseUint64(&bw.ContractUsedIngress, counters.ContractUsedIngress)
	raiseUint64(&bw.ContractUsedEgress, counters.ContractUsedEgress)
	raiseUint64(&bw.TotalRxV6, counters.TotalRxV6)
	raiseUint64(&bw.TotalTxV6, counters.TotalTxV6)
	raiseUint64(&bw.BillableRxV6, counters.BillableRxV6)
	raiseUint64(&bw.BillableTxV6, counters.BillableTxV6)
}

// raiseUint64 moves *v up to want, and never down. The compare-and-swap loop
// keeps a byte a connection counted concurrently: an add that lands between
// the load and the swap only makes the loop retry with the higher value.
func raiseUint64(v *atomic.Uint64, want uint64) {
	for {
		cur := v.Load()
		if cur >= want {
			return
		}
		if v.CompareAndSwap(cur, want) {
			return
		}
	}
}

// addCounterDelta adds the part of stored that this process has not already
// folded in and returns the imported billable and moved byte deltas. subFloor
// keeps a store that went backwards from lowering a counter.
func addCounterDelta(bw *bandwidth.ProxyBandwidth, stored, applied minerMetricsProxyCounters) lifetimeTrafficBaseline {
	if bw == nil {
		return lifetimeTrafficBaseline{}
	}
	totalRx := subFloor(stored.TotalRx, applied.TotalRx)
	totalTx := subFloor(stored.TotalTx, applied.TotalTx)
	billableRx := subFloor(stored.BillableRx, applied.BillableRx)
	billableTx := subFloor(stored.BillableTx, applied.BillableTx)
	v6 := proxyCountersDelta(stored, applied)
	bw.WithTrafficUpdate(func() {
		bw.TotalRxV6.Add(v6.TotalRxV6)
		bw.TotalTxV6.Add(v6.TotalTxV6)
		bw.BillableRxV6.Add(v6.BillableRxV6)
		bw.BillableTxV6.Add(v6.BillableTxV6)
		bw.RecordInheritedV6(v6.BillableRxV6, v6.BillableTxV6, v6.TotalRxV6, v6.TotalTxV6)
		bw.TotalRx.Add(totalRx)
		bw.TotalTx.Add(totalTx)
		bw.BillableRx.Add(billableRx)
		bw.BillableTx.Add(billableTx)
		bw.RecordInherited(billableRx, billableTx, totalRx, totalTx)
	})
	bw.ContractUsedIngress.Add(subFloor(stored.ContractUsedIngress, applied.ContractUsedIngress))
	bw.ContractUsedEgress.Add(subFloor(stored.ContractUsedEgress, applied.ContractUsedEgress))
	return lifetimeTrafficBaseline{
		billableRx: billableRx,
		billableTx: billableTx,
		movedRx:    totalRx,
		movedTx:    totalTx,
	}
}

func subFloor(v, applied uint64) uint64 {
	if v <= applied {
		return 0
	}
	return v - applied
}

// controlCountersDelta is addCounterDelta for the control counters, which are
// added through a signed atomic.
func controlCountersDelta(stored, applied minerMetricsControlCounters) minerMetricsControlCounters {
	return minerMetricsControlCounters{
		Acked: subFloor(stored.Acked, applied.Acked),
		Set:   subFloor(stored.Set, applied.Set),
		Get:   subFloor(stored.Get, applied.Get),
		Clear: subFloor(stored.Clear, applied.Clear),
	}
}

// maxMinerControlCounters keeps the larger of two control totals, so a flush
// cannot move the stored counters backwards.
func maxMinerControlCounters(a, b minerMetricsControlCounters) minerMetricsControlCounters {
	return minerMetricsControlCounters{
		Acked: maxU64(a.Acked, b.Acked),
		Set:   maxU64(a.Set, b.Set),
		Get:   maxU64(a.Get, b.Get),
		Clear: maxU64(a.Clear, b.Clear),
	}
}

// The client dial counts are merged as the control counters are: add what this
// process counted since its last save, and never lower a stored count.
func clientCountsDelta(stored, applied map[string]uint64) map[string]uint64 {
	out := map[string]uint64{}
	for key, v := range stored {
		if v > applied[key] {
			out[key] = v - applied[key]
		}
	}
	return out
}

func addClientCounts(a, b map[string]uint64) map[string]uint64 {
	out := map[string]uint64{}
	for key, v := range a {
		out[key] = v
	}
	for key, v := range b {
		out[key] = saturatingAddUint64(out[key], v)
	}
	return out
}

func maxClientCounts(a, b map[string]uint64) map[string]uint64 {
	out := map[string]uint64{}
	for key, v := range a {
		out[key] = v
	}
	for key, v := range b {
		out[key] = max(out[key], v)
	}
	return out
}

func maxU64(a, b uint64) uint64 {
	if a > b {
		return a
	}
	return b
}

// raiseInt64 is raiseUint64 for the control counters, which are signed
// atomics. A value already at or above want is left alone.
func raiseInt64(v *atomic.Int64, want uint64) {
	for {
		cur := v.Load()
		if 0 <= cur && uint64(cur) >= want {
			return
		}
		next := want
		if next > maxInt64Value {
			next = maxInt64Value
		}
		if v.CompareAndSwap(cur, int64(next)) {
			return
		}
	}
}

// maxInt64Value caps a stored uint64 counter raise, which cannot be represented
// as the int64 the control counters use.
const maxInt64Value uint64 = 1<<63 - 1

// flush adds this process's unsaved deltas to the latest durable totals.
// The sidecar stays in place across atomic replacement of the counter file.
func (s *metricsCounterStore) flush() error {
	s.flushMu.Lock()
	defer s.flushMu.Unlock()

	path := s.storePath()
	if path == "" {
		return nil
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	release, err := tryFileLock(path)
	if err != nil {
		if errors.Is(err, errFileLockBusy) {
			return fmt.Errorf("%w: %w", errMetricsCountersBusy, err)
		}
		return err
	}
	defer release()

	prior, priorErr := s.load()
	if priorErr != nil && !errors.Is(priorErr, fs.ErrNotExist) && !errors.Is(priorErr, errMetricsCountersInvalid) {
		return priorErr
	}
	now := s.now()
	var snap minerMetricsCounterSnapshot
	for {
		s.mu.Lock()
		revision := s.revision
		s.mu.Unlock()
		snap = s.snapshot()
		s.mu.Lock()
		if revision == s.revision {
			break
		}
		s.mu.Unlock()
	}
	live := make(map[int]struct{}, len(snap.Proxies))
	applied := make(map[int]minerMetricsProxyCounters, len(s.applied))
	for index, counters := range s.applied {
		applied[index] = counters
	}
	// Only changes after this sample can invalidate it.
	s.generation = make(map[int]uint64)
	defer func() {
		s.mu.Lock()
		s.generation = nil
		s.mu.Unlock()
	}()
	pending := make(map[int]minerMetricsProxyCounters, len(s.pending))
	for index, counters := range s.pending {
		pending[index] = counters
	}
	if priorErr == nil {
		// Before this write adds our own bytes to the store.
		s.creditSavedUsageLocked(prior)
	} else {
		prior.Proxies = s.base
		prior.Retired = s.retired
		prior.RetiredByProxy = s.retiredByProxy
	}
	merged := make(map[int]minerMetricsProxyCounters, len(prior.Proxies)+len(snap.Proxies))
	for index, counters := range prior.Proxies {
		merged[index] = counters
	}
	control := prior.Control
	client := prior.ClientIpv6
	for index, counters := range snap.Proxies {
		old := merged[index]
		old = addMetricsProxyCounters(old, proxyCountersDelta(counters, s.applied[index]))
		old.LastSeen = max(old.LastSeen, now.Unix())
		merged[index] = old
		live[index] = struct{}{}
	}
	for index, delta := range pending {
		old := merged[index]
		lastSeen := max(old.LastSeen, delta.LastSeen)
		old = addMetricsProxyCounters(old, delta)
		old.LastSeen = lastSeen
		merged[index] = old
	}
	if priorErr == nil {
		delta := controlCountersDelta(snap.Control, s.appliedControl)
		control.Acked += delta.Acked
		control.Set += delta.Set
		control.Get += delta.Get
		control.Clear += delta.Clear
		client = addClientCounts(client, clientCountsDelta(snap.ClientIpv6, s.appliedClient))
	} else {
		control = snap.Control
		client = snap.ClientIpv6
	}
	s.mu.Unlock()

	proxies := pruneMetricsProxyCounters(merged, live, now)
	file := minerMetricsCountersFile{
		Version:    metricsCounterStoreVersion,
		SavedAt:    now.UTC(),
		PID:        os.Getpid(),
		Proxies:    proxies,
		Control:    control,
		ClientIpv6: client,
		Retired:    prior.Retired,
	}
	// A record's LastSeen is its latest retirement, so the live map's
	// retention window and cap apply to it too. Retired keeps the bytes.
	records := make(map[int]minerMetricsProxyCounters, len(prior.RetiredByProxy))
	for index, counters := range prior.RetiredByProxy {
		records[index] = counters
	}
	for index, counters := range merged {
		if _, kept := proxies[index]; kept {
			continue
		}
		record := addMetricsProxyCounters(records[index], counters)
		record.LastSeen = now.Unix()
		records[index] = record
		file.Retired = addMinerMetricsByteTotals(file.Retired, metricsProxyByteTotals(counters))
	}
	if records = pruneMetricsProxyCounters(records, live, now); len(records) > 0 {
		file.RetiredByProxy = records
	}
	if priorErr != nil || !metricsCountersUnchanged(file, prior, now) {
		blob, err := json.MarshalIndent(file, "", "  ")
		if err != nil {
			return fmt.Errorf("marshal: %w", err)
		}
		if err := s.write(path, append(blob, '\n'), 0o600); err != nil {
			return err
		}
	}

	// Record only the sampled local counts. Any part of the merged store
	// beyond these baselines still needs to reach a live counter at catch-up.
	s.mu.Lock()
	s.usageSeenTotal, s.usageSeenDirect = savedUsageTotals(file)
	s.base = proxies
	for index, saved := range pending {
		s.pending[index] = proxyCountersDelta(s.pending[index], saved)
		if s.pending[index] == (minerMetricsProxyCounters{}) {
			delete(s.pending, index)
		}
		s.creditInheritedPending(index, saved)
	}
	s.retired = file.Retired
	s.setRetiredByProxyLocked(file.RetiredByProxy)
	for index, counters := range snap.Proxies {
		if s.generation[index] != 0 {
			saved := proxyCountersDelta(counters, applied[index])
			s.pending[index] = proxyCountersDelta(s.pending[index], saved)
			if s.pending[index] == (minerMetricsProxyCounters{}) {
				delete(s.pending, index)
			}
			s.creditInheritedPending(index, saved)
			continue
		}
		s.liveRetirementOverlap(index)
		s.known[index] = addMetricsProxyCounters(s.known[index], proxyCountersDelta(counters, applied[index]))
		s.applied[index] = maxMinerProxyCounters(s.applied[index], counters)
	}
	s.appliedControl = maxMinerControlCounters(s.appliedControl, snap.Control)
	s.appliedClient = maxClientCounts(s.appliedClient, snap.ClientIpv6)
	s.mu.Unlock()
	return nil
}

// flushFinal is flush for a handoff or a shutdown, where no later tick will
// retry. It waits a bounded time for the other process to release the store.
func (s *metricsCounterStore) flushFinal() error {
	deadline := s.waitNow().Add(metricsCounterFinalLockWait)
	for {
		err := s.flush()
		if !errors.Is(err, errMetricsCountersBusy) {
			return err
		}
		remaining := deadline.Sub(s.waitNow())
		if remaining <= 0 {
			return err
		}
		s.wait(min(metricsCounterFinalLockStep, remaining))
	}
}

// setRetiredByProxyLocked adopts the stored records. A slot whose record has
// expired starts its exclusion over, or it would hide a later retirement.
func (s *metricsCounterStore) setRetiredByProxyLocked(records map[int]minerMetricsProxyCounters) {
	for index := range s.retiredByProxy {
		if _, ok := records[index]; !ok {
			if held := s.liveRetirementOverlap(index); held != (minerMetricsProxyCounters{}) {
				s.expiredOverlap[index] = held
			}
			delete(s.excludedRetired, index)
		}
	}
	s.retiredByProxy = records
}

// proxySeed returns the stored totals a registry entry for index starts from.
func (s *metricsCounterStore) proxySeed(index int) (minerMetricsProxyCounters, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	counters, ok := s.base[index]
	s.known[index] = counters
	if pending, exists := s.pending[index]; exists {
		counters = addMetricsProxyCounters(counters, pending)
		ok = true
	}
	// A replacement slot starts at the current seed. Its retired history
	// stays entirely in Retired, even if its predecessor had held some live.
	s.applied[index] = counters
	s.inheritedPending[index] = s.pending[index]
	if s.generation != nil {
		s.generation[index]++
	}
	s.revision++
	s.excludedRetired[index] = s.retiredByProxy[index]
	delete(s.expiredOverlap, index)
	return counters, ok
}

// liveRetirementOverlap tracks how much retired history a live slot already
// holds. Any retirement beyond its applied baseline stays in the aggregate.
func (s *metricsCounterStore) liveRetirementOverlap(index int) minerMetricsProxyCounters {
	excluded := s.retirementOffset(index)
	s.excludedRetired[index] = excluded
	return s.retiredOverlap(index)
}

// retiredOverlap is the retired history a live slot at index holds.
func (s *metricsCounterStore) retiredOverlap(index int) minerMetricsProxyCounters {
	return addMetricsProxyCounters(s.expiredOverlap[index],
		proxyCountersDelta(s.retiredByProxy[index], s.retirementOffset(index)))
}

func (s *metricsCounterStore) retirementOffset(index int) minerMetricsProxyCounters {
	return maxMinerProxyCounters(s.excludedRetired[index], proxyCountersDelta(s.retiredByProxy[index], s.applied[index]))
}

// creditInheritedPending advances only the saved counts the current record inherited. Caller holds s.mu.
func (s *metricsCounterStore) creditInheritedPending(index int, saved minerMetricsProxyCounters) {
	inherited := s.inheritedPending[index]
	remaining := proxyCountersDelta(inherited, saved)
	credit := proxyCountersDelta(inherited, remaining)
	s.inheritedPending[index] = remaining
	s.known[index] = addMetricsProxyCounters(s.known[index], credit)
}

func proxyCountersDelta(a, b minerMetricsProxyCounters) minerMetricsProxyCounters {
	return minerMetricsProxyCounters{
		TotalRx:             subFloor(a.TotalRx, b.TotalRx),
		TotalTx:             subFloor(a.TotalTx, b.TotalTx),
		BillableRx:          subFloor(a.BillableRx, b.BillableRx),
		BillableTx:          subFloor(a.BillableTx, b.BillableTx),
		ContractUsedIngress: subFloor(a.ContractUsedIngress, b.ContractUsedIngress),
		ContractUsedEgress:  subFloor(a.ContractUsedEgress, b.ContractUsedEgress),
		TotalRxV6:           subFloor(a.TotalRxV6, b.TotalRxV6),
		TotalTxV6:           subFloor(a.TotalTxV6, b.TotalTxV6),
		BillableRxV6:        subFloor(a.BillableRxV6, b.BillableRxV6),
		BillableTxV6:        subFloor(a.BillableTxV6, b.BillableTxV6),
	}
}

func addMetricsProxyCounters(a, b minerMetricsProxyCounters) minerMetricsProxyCounters {
	return minerMetricsProxyCounters{
		TotalRx:             saturatingAddUint64(a.TotalRx, b.TotalRx),
		TotalTx:             saturatingAddUint64(a.TotalTx, b.TotalTx),
		BillableRx:          saturatingAddUint64(a.BillableRx, b.BillableRx),
		BillableTx:          saturatingAddUint64(a.BillableTx, b.BillableTx),
		ContractUsedIngress: saturatingAddUint64(a.ContractUsedIngress, b.ContractUsedIngress),
		ContractUsedEgress:  saturatingAddUint64(a.ContractUsedEgress, b.ContractUsedEgress),
		TotalRxV6:           saturatingAddUint64(a.TotalRxV6, b.TotalRxV6),
		TotalTxV6:           saturatingAddUint64(a.TotalTxV6, b.TotalTxV6),
		BillableRxV6:        saturatingAddUint64(a.BillableRxV6, b.BillableRxV6),
		BillableTxV6:        saturatingAddUint64(a.BillableTxV6, b.BillableTxV6),
	}
}

// maxMinerProxyCounters keeps the larger of two per-index totals.
func maxMinerProxyCounters(a, b minerMetricsProxyCounters) minerMetricsProxyCounters {
	return minerMetricsProxyCounters{
		TotalRx:             maxU64(a.TotalRx, b.TotalRx),
		TotalTx:             maxU64(a.TotalTx, b.TotalTx),
		BillableRx:          maxU64(a.BillableRx, b.BillableRx),
		BillableTx:          maxU64(a.BillableTx, b.BillableTx),
		ContractUsedIngress: maxU64(a.ContractUsedIngress, b.ContractUsedIngress),
		ContractUsedEgress:  maxU64(a.ContractUsedEgress, b.ContractUsedEgress),
		TotalRxV6:           maxU64(a.TotalRxV6, b.TotalRxV6),
		TotalTxV6:           maxU64(a.TotalTxV6, b.TotalTxV6),
		BillableRxV6:        maxU64(a.BillableRxV6, b.BillableRxV6),
		BillableTxV6:        maxU64(a.BillableTxV6, b.BillableTxV6),
	}
}

// addMinerMetricsByteTotals sums two byte totals.
func addMinerMetricsByteTotals(a, b minerMetricsByteTotals) minerMetricsByteTotals {
	return minerMetricsByteTotals{
		TotalRx:             a.TotalRx + b.TotalRx,
		TotalTx:             a.TotalTx + b.TotalTx,
		BillableRx:          a.BillableRx + b.BillableRx,
		BillableTx:          a.BillableTx + b.BillableTx,
		ContractUsedIngress: a.ContractUsedIngress + b.ContractUsedIngress,
		ContractUsedEgress:  a.ContractUsedEgress + b.ContractUsedEgress,
	}
}

func metricsProxyByteTotals(c minerMetricsProxyCounters) minerMetricsByteTotals {
	return minerMetricsByteTotals{
		TotalRx: c.TotalRx, TotalTx: c.TotalTx,
		BillableRx: c.BillableRx, BillableTx: c.BillableTx,
		ContractUsedIngress: c.ContractUsedIngress, ContractUsedEgress: c.ContractUsedEgress,
	}
}

// catchUpLiveSnapshot is the live-registry read catchUp uses. It is a variable
// so a test can register a slot in the window the ordering fix is about;
// production never assigns it.
var catchUpLiveSnapshot = func() map[int]*bandwidth.ProxyBandwidth {
	return controlRuntime.bandwidthSnapshot()
}

// retiredTotals sums the stored totals of every index this process does not
// run. A live index is skipped because its registry entry was seeded with the
// same totals, so counting both would double it.
func (s *metricsCounterStore) retiredTotals(live map[int]struct{}) minerMetricsByteTotals {
	s.mu.Lock()
	defer s.mu.Unlock()
	totals := s.retired
	for index := range live {
		overlap := metricsProxyByteTotals(s.retiredOverlap(index))
		totals.TotalRx = subFloor(totals.TotalRx, overlap.TotalRx)
		totals.TotalTx = subFloor(totals.TotalTx, overlap.TotalTx)
		totals.BillableRx = subFloor(totals.BillableRx, overlap.BillableRx)
		totals.BillableTx = subFloor(totals.BillableTx, overlap.BillableTx)
		totals.ContractUsedIngress = subFloor(totals.ContractUsedIngress, overlap.ContractUsedIngress)
		totals.ContractUsedEgress = subFloor(totals.ContractUsedEgress, overlap.ContractUsedEgress)
	}
	for index, counters := range s.base {
		if _, ok := live[index]; !ok {
			totals = addMinerMetricsByteTotals(totals, metricsProxyByteTotals(counters))
		}
	}
	// Retired bytes not saved yet are exported too, or the totals would dip at
	// a registry replacement and a rate query would read the dip as a reset.
	for index, counters := range s.pending {
		if _, ok := live[index]; !ok {
			totals = addMinerMetricsByteTotals(totals, metricsProxyByteTotals(counters))
		}
	}
	return totals
}

// retireProxyCounters holds unsaved bytes from a registry that is being replaced.
func (s *metricsCounterStore) retireProxyCounters(index int, bw *bandwidth.ProxyBandwidth) {
	if bw == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	live := proxyCountersOf(bw)
	delta := proxyCountersDelta(live, s.applied[index])
	s.pending[index] = addMetricsProxyCounters(s.pending[index], delta)
	pending := s.pending[index]
	pending.LastSeen = s.now().Unix()
	s.pending[index] = pending
	s.applied[index] = live
	if s.generation != nil {
		s.generation[index]++
	}
	s.revision++
}

// retireProxyV6 records the IPv6 bytes a departing registry entry carried. It
// is the IPv6 counterpart of the base retirement: the bytes a departed proxy
// keeps contributing are its final ones, so the exported IPv6 totals do not
// step down and the IPv4 share (base minus IPv6) stays inside the base total.
//
// The runtime state publishes its registry under its own lock and calls this
// inside it, so the live set and the retired bytes move together. Nothing takes
// this store's lock and then the runtime's, which keeps the order one-way.
func (s *metricsCounterStore) retireProxyV6(index int, record *bandwidth.ProxyBandwidth) {
	if record == nil {
		return
	}
	// One coherent read of the pairs: an IPv6 credit writes the base and the
	// IPv6 counter together.
	lanes := record.LocalTrafficLanes()
	live := minerMetricsV6Totals{
		TotalRx:    lanes.TotalRxV6,
		TotalTx:    lanes.TotalTxV6,
		BillableRx: lanes.BillableRxV6,
		BillableTx: lanes.BillableTxV6,
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.retiredV6Seen == nil {
		s.retiredV6Seen = map[int]*minerMetricsV6RetiredIndex{}
	}
	retired := s.retiredV6Seen[index]
	if retired == nil {
		retired = &minerMetricsV6RetiredIndex{}
		s.retiredV6Seen[index] = retired
	}
	// The index total is a high-water mark per record: the same record retired
	// twice adds only the growth since its previous retirement, a replacement
	// record for the same index adds its own figure, and neither replaces the
	// bytes a different record already contributed.
	seen := minerMetricsV6Totals{}
	at := -1
	for i := range retired.records {
		if retired.records[i].record == record {
			seen = retired.records[i].totals
			at = i
			break
		}
	}
	observed := maxMinerMetricsV6Totals(seen, live)
	retired.total = addMinerMetricsV6Totals(retired.total, subMinerMetricsV6Totals(observed, seen))
	if 0 <= at {
		retired.records[at].totals = observed
		return
	}
	if len(retired.records) >= retiredV6Records {
		// Drop the oldest identity in place, so the backing array does not keep
		// a pointer to a record that is already folded into total.
		copy(retired.records, retired.records[1:])
		retired.records = retired.records[:len(retired.records)-1]
	}
	retired.records = append(retired.records, minerMetricsV6Retired{record: record, totals: observed})
}

// retiredV6Totals is the IPv6 bytes carried from the entries this process
// retired. Every record that retired at an index contributes, so a replacement
// record never discards its predecessor's bytes. A retired record that a later
// registry publishes live again adds its live counters instead of this figure,
// so it is counted once either way.
func (s *metricsCounterStore) retiredV6Totals(live map[int]*bandwidth.ProxyBandwidth) minerMetricsV6Totals {
	var totals minerMetricsV6Totals
	s.mu.Lock()
	defer s.mu.Unlock()
	for index, retired := range s.retiredV6Seen {
		sum := retired.total
		if record, ok := live[index]; ok {
			// The record is live at this index, so its live counters are the
			// figures the reader adds. Leave its retired figure out of the sum
			// while that is true.
			for i := range retired.records {
				if retired.records[i].record == record {
					sum = subMinerMetricsV6Totals(sum, retired.records[i].totals)
					break
				}
			}
		}
		totals = addMinerMetricsV6Totals(totals, sum)
	}
	return totals
}

// addMinerMetricsV6Totals sums two IPv6 byte totals.
func addMinerMetricsV6Totals(a, b minerMetricsV6Totals) minerMetricsV6Totals {
	return minerMetricsV6Totals{
		TotalRx:    a.TotalRx + b.TotalRx,
		TotalTx:    a.TotalTx + b.TotalTx,
		BillableRx: a.BillableRx + b.BillableRx,
		BillableTx: a.BillableTx + b.BillableTx,
	}
}

// maxMinerMetricsV6Totals keeps the larger figure of each IPv6 quantity.
func maxMinerMetricsV6Totals(a, b minerMetricsV6Totals) minerMetricsV6Totals {
	return minerMetricsV6Totals{
		TotalRx:    maxU64(a.TotalRx, b.TotalRx),
		TotalTx:    maxU64(a.TotalTx, b.TotalTx),
		BillableRx: maxU64(a.BillableRx, b.BillableRx),
		BillableTx: maxU64(a.BillableTx, b.BillableTx),
	}
}

// subMinerMetricsV6Totals returns hi minus lo, each quantity floored at zero.
func subMinerMetricsV6Totals(hi, lo minerMetricsV6Totals) minerMetricsV6Totals {
	diff := func(a, b uint64) uint64 {
		if a <= b {
			return 0
		}
		return a - b
	}
	return minerMetricsV6Totals{
		TotalRx:    diff(hi.TotalRx, lo.TotalRx),
		TotalTx:    diff(hi.TotalTx, lo.TotalTx),
		BillableRx: diff(hi.BillableRx, lo.BillableRx),
		BillableTx: diff(hi.BillableTx, lo.BillableTx),
	}
}

func (s *metricsCounterStore) setBase(base map[int]minerMetricsProxyCounters) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.base = base
}

// startFlush runs the periodic writer. Calling it twice is a no-op, so a
// process that restores and then takes over a hotswap cannot start two
// writers.
func (s *metricsCounterStore) startFlush(interval time.Duration) {
	if s.storePath() == "" {
		return
	}
	if interval <= 0 {
		interval = defaultMetricsCounterFlushInterval
	}
	s.mu.Lock()
	if s.stop != nil {
		s.mu.Unlock()
		return
	}
	stop := make(chan struct{})
	done := make(chan struct{})
	// The writer is a long-running loop, so it runs under the supervisor: a
	// panic in one flush restarts the writer with backoff instead of ending
	// persistence for the rest of the process. stopFlush cancels this context,
	// so a shutdown that lands while the writer is panicking or backing off
	// ends the supervisor instead of waiting out the backoff.
	ctx, cancel := context.WithCancel(context.Background())
	s.stop, s.done, s.cancel = stop, done, cancel
	s.mu.Unlock()

	ref := newLoopRef("metrics_counter_flush")
	// Failures repeat every tick, so the last reported message is kept across
	// runs: a restart must not re-log an unchanged failure.
	var lastErr string
	go func() {
		defer close(done)
		superviseLoop(ctx, ref, func() {
			ticker := time.NewTicker(interval)
			defer ticker.Stop()
			for {
				select {
				case <-ticker.C:
					err := s.flush()
					if err == nil {
						lastErr = ""
						continue
					}
					// A state directory that cannot be written fails every tick.
					// Report the first failure and then only a CHANGE, so a
					// read-only home does not fill the log with one line per
					// interval.
					if msg := err.Error(); msg != lastErr {
						tlog("[metrics] counter flush failed: %v\n", err)
						lastErr = msg
					}
				case <-stop:
					cancel()
					return
				}
			}
		}, nil)
	}()
}

// stopFlush stops the periodic writer and waits for it to exit. It does not
// write.
func (s *metricsCounterStore) stopFlush() {
	s.mu.Lock()
	stop, done, cancel := s.stop, s.done, s.cancel
	s.stop, s.done, s.cancel = nil, nil, nil
	s.mu.Unlock()
	if stop == nil {
		return
	}
	close(stop)
	if cancel != nil {
		// Ends the supervisor even if the writer is mid-panic or in backoff.
		cancel()
	}
	<-done
}

// metricsCountersUnchanged reports whether writing next would leave the store
// saying the same thing prior already does. saved_at, the writer's pid and
// every proxy's last_seen are stamped afresh on each flush, so they are left
// out of the comparison; a store older than metricsCounterUnchangedRewriteAge
// is rewritten anyway so those stamps do not go stale on an idle node.
func metricsCountersUnchanged(next, prior minerMetricsCountersFile, now time.Time) bool {
	if prior.SavedAt.IsZero() || now.Sub(prior.SavedAt) >= metricsCounterUnchangedRewriteAge {
		return false
	}
	next.SavedAt, prior.SavedAt = time.Time{}, time.Time{}
	next.PID, prior.PID = 0, 0
	next.Proxies = withoutMetricsProxyLastSeen(next.Proxies)
	prior.Proxies = withoutMetricsProxyLastSeen(prior.Proxies)
	a, errA := json.Marshal(next)
	b, errB := json.Marshal(prior)
	return errA == nil && errB == nil && bytes.Equal(a, b)
}

func withoutMetricsProxyLastSeen(in map[int]minerMetricsProxyCounters) map[int]minerMetricsProxyCounters {
	if len(in) == 0 {
		return nil
	}
	out := make(map[int]minerMetricsProxyCounters, len(in))
	for index, counters := range in {
		counters.LastSeen = 0
		out[index] = counters
	}
	return out
}

// pruneMetricsProxyCounters drops entries beyond the retention window and, if
// the cap is still exceeded, the oldest non-live entries. A live entry is never
// dropped.
func pruneMetricsProxyCounters(in map[int]minerMetricsProxyCounters, live map[int]struct{}, now time.Time) map[int]minerMetricsProxyCounters {
	cutoff := now.Add(-metricsCounterProxyRetention).Unix()
	out := make(map[int]minerMetricsProxyCounters, len(in))
	for index, counters := range in {
		if _, ok := live[index]; !ok && counters.LastSeen < cutoff {
			continue
		}
		out[index] = counters
	}
	if len(out) <= metricsCounterProxyMaxEntries {
		return out
	}
	prunable := make([]int, 0, len(out))
	for index := range out {
		if _, ok := live[index]; !ok {
			prunable = append(prunable, index)
		}
	}
	sort.Slice(prunable, func(i, j int) bool {
		if out[prunable[i]].LastSeen != out[prunable[j]].LastSeen {
			return out[prunable[i]].LastSeen < out[prunable[j]].LastSeen
		}
		return prunable[i] < prunable[j]
	})
	for _, index := range prunable {
		if len(out) <= metricsCounterProxyMaxEntries {
			break
		}
		delete(out, index)
	}
	return out
}

// metricsCounterLiveSnapshot reads the miner's live cumulative counters: the
// bandwidth registry and the control socket counters.
func metricsCounterLiveSnapshot() minerMetricsCounterSnapshot {
	snap := minerMetricsCounterSnapshot{
		ClientIpv6: connect.ClientIpv6Counters(),
		Proxies:    map[int]minerMetricsProxyCounters{},
		Control: minerMetricsControlCounters{
			Acked: clampToUint64(controlCmdsAcked.Load()),
			Set:   clampToUint64(controlCmdsSet.Load()),
			Get:   clampToUint64(controlCmdsGet.Load()),
			Clear: clampToUint64(controlCmdsClear.Load()),
		},
	}
	for index, bw := range controlRuntime.bandwidthSnapshot() {
		if bw == nil {
			continue
		}
		snap.Proxies[index] = proxyCountersOf(bw)
	}
	return snap
}

// proxyCountersOf reads a record's counters, each total with its IPv6 part.
func proxyCountersOf(bw *bandwidth.ProxyBandwidth) minerMetricsProxyCounters {
	lanes := bw.TrafficLanes()
	return minerMetricsProxyCounters{
		TotalRx:             lanes.TotalRx,
		TotalTx:             lanes.TotalTx,
		BillableRx:          lanes.BillableRx,
		BillableTx:          lanes.BillableTx,
		ContractUsedIngress: bw.ContractUsedIngress.Load(),
		ContractUsedEgress:  bw.ContractUsedEgress.Load(),
		TotalRxV6:           lanes.TotalRxV6,
		TotalTxV6:           lanes.TotalTxV6,
		BillableRxV6:        lanes.BillableRxV6,
		BillableTxV6:        lanes.BillableTxV6,
	}
}

// addMinerControlCounters adds a restored store's control counts into this
// process's counters.
func addMinerControlCounters(c minerMetricsControlCounters) {
	controlCmdsAcked.Add(int64(clampU64(c.Acked)))
	controlCmdsSet.Add(int64(clampU64(c.Set)))
	controlCmdsGet.Add(int64(clampU64(c.Get)))
	controlCmdsClear.Add(int64(clampU64(c.Clear)))
}

// clampU64 keeps a stored counter representable as the int64 the atomics use.
// Without it a corrupt or absurd store converts to a negative and subtracts.
func clampU64(v uint64) uint64 {
	if v > maxInt64Value {
		return maxInt64Value
	}
	return v
}

func clampToUint64(v int64) uint64 {
	if v < 0 {
		return 0
	}
	return uint64(v)
}

// readMetricsCounterBytes reads the stored counters from the provider store
// once it holds them, and from the file before that. An absent record is
// fs.ErrNotExist either way, which restore treats as "nothing to restore".
func readMetricsCounterBytes(path string) ([]byte, error) {
	if settingArmed(settingMetricsCounter) && path == mustStatePathQuiet(metricsCounterStoreName) {
		return readSetting(settingMetricsCounter)
	}
	return os.ReadFile(path)
}

// writeMetricsCounterBytes is the store's default write: one store transaction
// once the store holds the counters, the atomic file write before that. The
// store transaction replaces the temp file, fsync, rename and directory fsync
// of the file write; it is atomic and durable on its own.
func writeMetricsCounterBytes(path string, data []byte, perm os.FileMode) error {
	if settingArmed(settingMetricsCounter) && path == mustStatePathQuiet(metricsCounterStoreName) {
		return writeSetting(settingMetricsCounter, data)
	}
	return writeMetricsCounterFileAtomic(path, data, perm)
}

// writeMetricsCounterFileAtomic replaces path with data: temp file, fsync,
// rename, then a best-effort directory fsync so the rename is durable. This is
// the write the unchanged check exists to avoid.
func writeMetricsCounterFileAtomic(path string, data []byte, perm os.FileMode) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	removeStaleMetricsCounterTemps(dir)
	tmp, err := os.CreateTemp(dir, ".metrics-counters-*.tmp")
	if err != nil {
		return err
	}
	tmpPath := tmp.Name()
	// Close and remove on every return path: a panic between here and the
	// rename would otherwise leak the descriptor and, on Windows, leave the
	// temp file undeletable.
	defer func() {
		_ = tmp.Close()
		_ = os.Remove(tmpPath)
	}()
	if _, err := tmp.Write(data); err != nil {
		return err
	}
	if err := tmp.Sync(); err != nil {
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	// CreateTemp already opens at 0600, which is the mode this store wants. A
	// filesystem that cannot chmod (CIFS, FAT) must not fail the write.
	_ = os.Chmod(tmpPath, perm)
	if err := os.Rename(tmpPath, path); err != nil {
		return err
	}
	// Best effort: a directory fsync is what makes the rename durable, but the
	// call is unavailable or meaningless on some platforms. The data is
	// already fsynced; failing here would report a write that did happen.
	if d, err := os.Open(dir); err == nil {
		_ = d.Sync()
		_ = d.Close()
	}
	return nil
}

// removeStaleMetricsCounterTemps deletes temp files a killed writer left
// behind. Only files older than ten minutes are touched, so a concurrent
// process's in-progress write is never removed under it.
func removeStaleMetricsCounterTemps(dir string) {
	stale, err := filepath.Glob(filepath.Join(dir, ".metrics-counters-*.tmp"))
	if err != nil {
		return
	}
	cutoff := time.Now().Add(-10 * time.Minute)
	for _, path := range stale {
		if info, err := os.Stat(path); err == nil && info.ModTime().Before(cutoff) {
			_ = os.Remove(path)
		}
	}
}

// --- process wiring ---

// metricsCounters is the process-wide store. Its path is armed by
// startMetricsCounterPersistence and stays "" (every operation a no-op) until
// then, so tests that serve /metrics never touch the real state directory.
var metricsCounters = newMetricsCounterStore("")

// metricsCounterProxySeedFunc is installed on a new bandwidth registry so each
// proxy's counters start from the totals the previous process recorded.
func metricsCounterProxySeedFunc(index int) bandwidth.ProxySeed {
	counters, ok := metricsCounters.proxySeed(index)
	if !ok {
		return bandwidth.ProxySeed{}
	}
	return bandwidth.ProxySeed{
		TotalRx:             counters.TotalRx,
		TotalTx:             counters.TotalTx,
		BillableRx:          counters.BillableRx,
		BillableTx:          counters.BillableTx,
		ContractUsedIngress: counters.ContractUsedIngress,
		ContractUsedEgress:  counters.ContractUsedEgress,
		TotalRxV6:           counters.TotalRxV6,
		TotalTxV6:           counters.TotalTxV6,
		BillableRxV6:        counters.BillableRxV6,
		BillableTxV6:        counters.BillableTxV6,
	}
}

// startMetricsCounterPersistence arms the store at the miner's state-dir path,
// restores the previous process's totals and starts the periodic writer. It is
// called from the metrics startup path, before the /metrics listener binds, so
// the first scrape already sees the continued series. A second call (a hotswap
// takeover) restores nothing and keeps the one writer.
func startMetricsCounterPersistence() {
	// The counters are read below, so the store has to hold them first. A
	// refusal by the schema guard is the run's to report (run.go); here it only
	// means the counters stay on their file.
	if err := startProviderSettings(); err != nil {
		tlog("[metrics] counters stay on their file: %v\n", err)
	}
	path := mustStatePathQuiet(metricsCounterStoreName)
	if path == "" {
		return
	}
	armed := metricsCounters.arm(path)
	if err := metricsCounters.restore(); err != nil {
		tlog("[metrics] counters not restored from %s: %v (starting from zero)\n", path, err)
	}
	if armed {
		metricsCounters.startFlush(defaultMetricsCounterFlushInterval)
	}
}

// flushMetricsCounters writes the current totals. It is safe to call when the
// store is not armed, and safe to call concurrently with the periodic writer
// (the write is serialised and the unchanged check makes a redundant call
// free).
func flushMetricsCounters() {
	if err := metricsCounters.flushFinal(); err != nil {
		if !errors.Is(err, errMetricsCountersNewer) {
			tlog("[metrics] counter flush: %v\n", err)
		}
	}
}

// stopMetricsCounterPersistence stops the periodic writer and writes the final
// totals, for the clean-shutdown path.
func stopMetricsCounterPersistence() {
	metricsCounters.stopFlush()
	if err := metricsCounters.flushFinal(); err != nil && !errors.Is(err, errMetricsCountersNewer) {
		tlog("[metrics] final counter flush failed, pending counts may be lost: %v\n", err)
	}
}

// catchUpMetricsCounters catches this process up to whatever another writer has
// stored. It runs at a HotSwap takeover, after the store is armed and restored,
// because the candidate registered its slots while the parent was still the
// writer. A failure is logged, never fatal: the totals then simply continue from
// what this process counted.
func catchUpMetricsCounters() {
	if err := metricsCounters.catchUp(); err != nil {
		tlog("[metrics] counter catch-up after takeover: %v\n", err)
	}
}

// catchUpMetricsCountersAfterDrain re-runs the catch-up once the draining parent
// has finished. The parent writes the store again at the end of its drain, which
// is after this process took over, so without this the last seconds of traffic
// the parent counted would stay out of this process's totals until the next
// restart. The wait is the same drain window the audit reconcile uses, and the
// run's context ends it on a shutdown.
func catchUpMetricsCountersAfterDrain(ctx context.Context) {
	timer := time.NewTimer(HotSwapDrainTimeout + auditReconcileGrace)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return
	case <-timer.C:
	}
	refreshLifetimeStores()
	if err := metricsCounters.catchUp(); err != nil {
		tlog("[metrics] counter catch-up after the parent's drain: %v\n", err)
	}
	// There is no reliable parent-completion signal: a failed durable flush can
	// keep the parent alive beyond the expected drain window. Keep checking
	// until this run ends so late journals and transient replay errors recover.
	ticker := time.NewTicker(lifetimeCollectorInterval)
	defer ticker.Stop()
	reconcileLifetimeJournals(ctx, ticker.C)
}

func reconcileLifetimeJournals(ctx context.Context, ticks <-chan time.Time) {
	for {
		select {
		case <-ctx.Done():
			return
		case _, ok := <-ticks:
			if !ok {
				return
			}
			refreshLifetimeStores()
			if err := metricsCounters.catchUp(); err != nil {
				tlog("[metrics] counter catch-up during reconciliation: %v\n", err)
			}
		}
	}
}
