package miner

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"sync"
	"sync/atomic"
	"time"

	"github.com/urnetwork/connect"
)

// This file adds the live half of the proxy reload contract to the miner.
//
// The provider lineage (urnetwork-3.23-fix provider/proxy_reload.go) applies a
// reload trigger by diffing the desired set against the pool it is running and
// spawning/cancelling per-proxy goroutines. The miner port kept only the lock
// and trigger halves, so `urnet-tools proxy add` wrote the trigger and nothing
// read it: the CLI promised a hot reload and the running provider ignored the
// change until a restart (see miner/proxy_manager_reload.go's own comment).
//
// The reloader here is the miner-native equivalent, deliberately narrower than
// the provider's: it owns the diff and the lifecycle of the slots it started,
// and the caller supplies the two seams that only the provide run can know —
// how to compute the desired set (proxyManager.desired) and how to start one
// slot (the provideWithProxy closure). Trim, pressure, the OOM cap and the
// auth/probe registries stay with the code that already owns them: a slot
// cancelled here runs the same teardown it runs on any other cancellation.

// minerReloadSlot is one running proxy slot owned by the reloader.
type minerReloadSlot struct {
	settings   *connect.ProxySettings
	cancel     context.CancelFunc
	generation uint64
	// done closes when the slot's worker has returned from its provide run,
	// device and API teardown included. Nil when the spawner cannot say (the
	// plain spawn seam), in which case nothing waits on the slot.
	done <-chan struct{}
}

type minerRetiringSlot struct {
	slot string
	done <-chan struct{}
}

// minerRetireTimeout bounds how long a replacement waits for the worker it
// replaces to finish tearing down.
const minerRetireTimeout = 30 * time.Second

// minerDrainPollInterval is how often a removed proxy with clients is checked
// for its last client leaving.
var minerDrainPollInterval = 5 * time.Second

// minerReloadSummary reports what one reload changed, for the operator log.
type minerReloadSummary struct {
	Added   int
	Removed int
	// Lost counts identities that were being rotated and whose replacement
	// failed to start: the old slot was already cancelled, so the identity is
	// not being served. It must be visible, not folded into "rotated".
	Lost      int
	Rotated   int
	Unchanged int
	Skipped   int
}

// String renders the summary as the single line operators see after a reload.
func (s minerReloadSummary) String() string {
	return fmt.Sprintf("added %d, removed %d, rotated %d, unchanged %d, lost %d, skipped %d", s.Added, s.Removed, s.Rotated, s.Unchanged, s.Lost, s.Skipped)
}

// minerProxyReloader applies desired-set changes to a running miner.
//
// Reloads are serialised by mu. The desired set is recomputed on every reload
// rather than cached, so a reload always reflects the files and URL cache as
// they are now.
type minerProxyReloader struct {
	mu sync.Mutex

	// desired recomputes the proxy set the run should be serving. It must not
	// mutate the running pool; a non-nil error aborts the reload with the pool
	// untouched, which matters in Workflow A: a transient read error must not
	// be read as "no proxies" and cancel the whole fleet. It returns the desired
	// settings, the count of malformed lines skipped during ingest, and any error.
	desired func() ([]*connect.ProxySettings, int, error)

	// spawn starts one slot and returns the function that stops it. The
	// cancel must be safe to call more than once: removal, stop and the run's
	// own shutdown can all race to stop the same slot.
	spawn func(*connect.ProxySettings) (context.CancelFunc, error)
	// spawnGeneration is the lifecycle-aware form used by provide: the worker
	// receives the exact slot generation it must withdraw on exit.
	// It also returns a channel that closes when that worker has fully
	// returned, so a replacement for the same identity can wait for it.
	spawnGeneration func(*connect.ProxySettings, uint64) (context.CancelFunc, <-chan struct{}, error)

	// retiring holds every cancelled slot whose worker may still be tearing
	// down, by proxy key, with the platform slot it held. A new worker waits
	// for the workers that held its own key and its own platform slot: one
	// platform slot must never hold two sessions.
	retiring       map[string]minerRetiringSlot
	retiringBySlot map[string]map[string]struct{}
	// slotIdentity names the platform slot of a proxy, the same way the
	// worker's registration does (providerRegistrationSlot). The run installs
	// its startup-fixed resolver; nil falls back to network plus address.
	slotIdentity func(*connect.ProxySettings) string
	// retireTimeout bounds the retirement waits of one reload as a whole; zero
	// means minerRetireTimeout.
	retireTimeout time.Duration
	// stopCh is closed first thing by stop(), before it asks for mu, so a
	// reload that is holding mu inside a retirement wait ends the wait.
	stopCh   chan struct{}
	stopOnce sync.Once
	// entry queues reloads. A reload holds mu through its retirement waits, and
	// a plain mutex cannot be abandoned, so a reload that is only waiting its
	// turn waits here instead, where its context and a stop can end the wait.
	entry chan struct{}
	// owner is the run's context. The callers that have none of their own (the
	// audit unpark and the degraded reaper) reload under it, so the end of the
	// run ends their waits too.
	owner atomic.Pointer[context.Context]

	// running is keyed by proxy identity (ProxySettings.Key), the same key the
	// bandwidth registry and the earnings store use, so two accounts behind
	// one gateway stay distinct.
	running map[string]*minerReloadSlot

	// draining holds removed identities that still have clients and stay in
	// running until the last one leaves; their cancel runs at drain end. The
	// value is the slot generation that began draining, so a stale mark can
	// never block a later slot for the same identity.
	draining map[string]uint64

	// onChange, when set, is called with the identities still served - sorted -
	// after every successful reload and after stop. The provide run uses it to
	// keep the OOM cap and the control surface's running set truthful: once a
	// reload has added or cancelled a slot, the reloader is the only thing that
	// knows the live set.
	onChange func(keys []string)

	// onReload, when set, runs at the start of every reload, before the desired
	// proxy set is read. The provide run uses it for the native direct slot:
	// that slot is not a proxy identity and never enters `running`, but its
	// operator toggle travels on the same reload trigger as `proxy add`, so this
	// is where the control path reaches it (direct_slot.go). Running it before
	// the read means `provider direct off` still takes effect when proxy_url.json
	// is unreadable and the proxy diff below aborts. Held under mu like the rest
	// of the reload, so a direct stop cannot interleave with a proxy diff.
	onReload func()
	// onApplied, when set, is called after a reload has applied a new desired
	// set, with the settings it applied (nil entries filtered out). It runs
	// without mu held, so a callback that reads the reloader back cannot
	// deadlock it. The provide run uses it as the APPLY half of the h3
	// candidate set: the desired read is side-effect free, so the ranking and
	// any identity relaunch are driven from here (see applyH3CandidateSet).
	onApplied func(applied []*connect.ProxySettings)

	// addressOwners records which identity owns each host:port for this run.
	// providerSlotIdentities resolves a configured address to a slot hash once,
	// at start; a second identity appearing at a live address later would make
	// two slots share one credential file and one progress slot, so a runtime
	// add at an owned address is refused rather than silently re-identifying
	// the running slot.
	addressOwners sync.Map // address -> identity key

	// stopped makes stop() terminal: a reload that was already computing its
	// desired set when the yield landed must not re-spawn the pool.
	stopped        bool
	nextGeneration uint64
	// watchCancel ends the watcher, so stop() does not leave it polling a
	// trigger for a process that has yielded.
	watchCancel context.CancelFunc

	// lastSeq is the reload trigger sequence this process has already applied,
	// and seeded records that it has been read once. The baseline belongs to
	// the reloader, not to one watch() call: the supervisor restarts watch()
	// after a panic, and a fresh baseline on every restart would adopt the
	// sequence of the reload that panicked - or of a trigger written while the
	// watcher waited out a backoff of up to loopBackoffMax - as already
	// applied. The operator's `proxy add` would then be dropped with no log.
	// Only the first watch seeds it, and it advances only after a reload
	// really succeeded, so a restart retries the pending sequence.
	lastSeq int64
	seeded  bool

	// loggedRefusals holds, per identity key, the permanent refusal already
	// logged. An entry is logged again only when its refusal changes, or after
	// it left the desired list or started. A change elsewhere in the list does
	// not repeat it: a list loaded from a URL changes every few minutes.
	// Guarded by mu.
	loggedRefusals map[string]string
}

func newMinerProxyReloader(
	desired func() ([]*connect.ProxySettings, int, error),
	spawn func(*connect.ProxySettings) (context.CancelFunc, error),
) *minerProxyReloader {
	return &minerProxyReloader{
		desired:        desired,
		spawn:          spawn,
		running:        map[string]*minerReloadSlot{},
		draining:       map[string]uint64{},
		retiring:       map[string]minerRetiringSlot{},
		retiringBySlot: map[string]map[string]struct{}{},
		stopCh:         make(chan struct{}),
		entry:          make(chan struct{}, 1),
	}
}

// managerDesiredForReload is the desired read of a provide run. running returns
// the pool the reload is about to diff against.
func managerDesiredForReload(running func() []*connect.ProxySettings) ([]*connect.ProxySettings, int, error) {
	// The manager-backed desired set, read fresh (proxy.state +
	// URL cache + operator trim cap). Its error is the reload's
	// abort signal: a transient read failure must not be read as
	// "no proxies" and cancel the fleet.
	//
	// desiredForReload, not desired: this read's set IS applied
	// below, so a binding trim cap here is a live capacity
	// decision and belongs in the action ledger. The command
	// readers keep the silent read.
	pm := newProxyManager(defaultProxyManagerConfig())
	pm.running = running
	launch, _, _, err := pm.desiredForReload()
	if err != nil {
		return nil, 0, err
	}
	desired := make([]*connect.ProxySettings, 0, len(launch))
	for _, settings := range launch {
		if settings == nil {
			continue
		}
		desired = append(desired, settings)
	}
	// Identities the quality reaper cancelled are held out until
	// their window elapses (proxy_manager_degraded_reaper.go).
	// Without this the very next reload would re-add the proxy the
	// reaper just judged: the desired set still contains it,
	// because the reaper does not rewrite proxy.state or the URL
	// cache.
	return filterReapHeldProxySettings(desired, time.Now()), pm.Skipped(), nil
}

// runningLocked returns the settings of the running slots. The caller holds mu:
// reload calls the desired read under it.
func (r *minerProxyReloader) runningLocked() []*connect.ProxySettings {
	running := make([]*connect.ProxySettings, 0, len(r.running))
	for _, slot := range r.running {
		if slot.settings != nil && slot.settings.Address != "" {
			running = append(running, slot.settings)
		}
	}
	return running
}

// bindRunContext records the run that owns this reloader. reload() runs under
// it from then on.
func (r *minerProxyReloader) bindRunContext(ctx context.Context) {
	r.owner.Store(&ctx)
}

func (r *minerProxyReloader) owningContext() context.Context {
	if ctx := r.owner.Load(); ctx != nil {
		return *ctx
	}
	return context.Background()
}

// quiesce returns once any reload that was already running has finished. The
// run uses it before it believes its worker count has reached zero, because
// that reload may be the one starting the replacement.
func (r *minerProxyReloader) quiesce() {
	r.mu.Lock()
	r.mu.Unlock() //nolint:staticcheck // the empty section is the wait
}

// quiesceForRun is the run's wait for any reload in flight. When the run is
// ending, the reloader is told to stop first: a reload holding mu inside a
// retirement wait hears the stop and lets go, where quiescing alone would
// wait out its timeout. While the run is live, a worker returning is not the
// end, and the reload that may start its replacement must be left to finish.
func quiesceForRun(ctx context.Context, r *minerProxyReloader) {
	if r == nil {
		return
	}
	if ctx.Err() != nil {
		r.stop()
	}
	r.quiesce()
}

// retireLocked cancels a slot and drops it from the bookkeeping, remembering
// its worker so the identity is not started again before that worker is gone.
// The caller must hold mu.
func (r *minerProxyReloader) retireLocked(key string, slot *minerReloadSlot) {
	slot.cancel()
	delete(r.running, key)
	delete(r.draining, key)
	r.releaseAddress(slot.settings)
	if slot.done != nil {
		id := r.platformSlot(slot.settings)
		r.retiring[key] = minerRetiringSlot{slot: id, done: slot.done}
		if r.retiringBySlot[id] == nil {
			r.retiringBySlot[id] = map[string]struct{}{}
		}
		r.retiringBySlot[id][key] = struct{}{}
	}
}

// beginDrainLocked starts the graceful removal of one identity: it keeps
// serving its clients and stays in running until the last one leaves, then is
// retired. The identity stays in running meanwhile, so a reload that re-adds
// it finds it unchanged and a second identity at its address is still refused.
// The caller must hold mu.
func (r *minerProxyReloader) beginDrainLocked(key string, slot *minerReloadSlot) {
	if r.draining == nil {
		r.draining = map[string]uint64{}
	}
	r.draining[key] = slot.generation
	activeClients := int64(0)
	if bw := proxyEarnBandwidthFor(key); bw != nil {
		activeClients = bw.Clients.Load()
	}
	tlog("[proxy] draining %s (%d active clients)\n", proxyKeyDisplay(key), activeClients)
	ctx := r.owningContext()
	interval := minerDrainPollInterval
	if interval <= 0 {
		interval = 5 * time.Second
	}
	go func() {
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		for h3IdentityHasClients(key) {
			select {
			case <-ctx.Done():
				return
			case <-r.stopCh:
				return
			case <-ticker.C:
			}
		}
		r.mu.Lock()
		// The identity may have been re-added (drain called off) or replaced
		// by a new slot while this waited.
		if r.running[key] != slot {
			r.mu.Unlock()
			return
		}
		if generation, draining := r.draining[key]; !draining || generation != slot.generation {
			r.mu.Unlock()
			return
		}
		tlog("[proxy] drain complete: %s\n", proxyKeyDisplay(key))
		r.retireLocked(key, slot)
		keys := r.sortedRunningKeysLocked()
		r.mu.Unlock()
		r.notify(keys)
		// A drain can end long after the reload that started it. Reconcile
		// now so an identity desired but not running (a replacement for this
		// address, or a slot left down earlier) starts without waiting for an
		// unrelated trigger.
		if _, err := r.reloadContext(ctx); err != nil && !errors.Is(err, errProxyReloaderStopped) && ctx.Err() == nil {
			if nonRefusal := reloadNonRefusalError(err); nonRefusal != nil {
				tlog("[proxy] reload after drain of %s failed: %v\n", proxyKeyDisplay(key), nonRefusal)
			}
		}
	}()
}

// platformSlot is the identity the platform keys a session on for settings.
func (r *minerProxyReloader) platformSlot(settings *connect.ProxySettings) string {
	if r.slotIdentity != nil {
		return r.slotIdentity(settings)
	}
	return settings.Network + "\x00" + settings.Address
}

// retireBudget is the one deadline shared by every retirement wait of a
// reload. Per-slot timeouts would add up: ten stuck workers would hold the
// reloader, and with it shutdown, for ten timeouts.
type retireBudget struct {
	timeout time.Duration
	timer   *time.Timer
	expired bool
}

func (b *retireBudget) stop() {
	if b.timer != nil {
		b.timer.Stop()
	}
}

// awaitRetiredLocked waits for the retiring workers that held key or the
// platform slot of settings. It ends early when ctx is done or the reloader is
// stopped, and shares budget's deadline with the rest of the reload. An
// incomplete worker remains recorded so a later reload can retry without
// starting an overlapping session. Workers on other platform slots, even at the
// same address, are not waited for.
func (r *minerProxyReloader) awaitRetiredLocked(ctx context.Context, budget *retireBudget, key string, settings *connect.ProxySettings) error {
	slotKeys := r.retiringBySlot[r.platformSlot(settings)]
	keys := make([]string, 0, len(slotKeys)+1)
	keys = append(keys, key)
	for oldKey := range slotKeys {
		if oldKey != key {
			keys = append(keys, oldKey)
		}
	}
	sort.Strings(keys)
	for _, oldKey := range keys {
		retired, ok := r.retiring[oldKey]
		if !ok {
			continue
		}
		select {
		case <-retired.done:
		default:
			if budget.expired {
				return fmt.Errorf("previous worker for %s is still shutting down after %s", proxyKeyDisplay(oldKey), budget.timeout)
			}
			if budget.timer == nil {
				budget.timer = time.NewTimer(budget.timeout)
			}
			select {
			case <-retired.done:
			case <-ctx.Done():
				return ctx.Err()
			case <-r.stopCh:
				return errProxyReloaderStopped
			case <-budget.timer.C:
				budget.expired = true
				return fmt.Errorf("previous worker for %s is still shutting down after %s", proxyKeyDisplay(oldKey), budget.timeout)
			}
		}
		delete(r.retiring, oldKey)
		delete(r.retiringBySlot[retired.slot], oldKey)
		if len(r.retiringBySlot[retired.slot]) == 0 {
			delete(r.retiringBySlot, retired.slot)
		}
	}
	return nil
}

// sameProxyCredentials reports whether two settings carry identical
// credentials. Address/network are the diff key and are ignored here; only the
// credentials decide whether a running slot must be rotated. A nil-vs-set
// mismatch counts as different: keeping stale credentials is worse than one
// extra relaunch (the LA7 incident: 100 proxies re-pasted with new credentials,
// the tool reported "added 100", and the daemon kept dialing the old user).
func sameProxyCredentials(a, b *connect.ProxySettings) bool {
	switch {
	case a == nil || b == nil:
		return a == b
	case a.Auth == nil && b.Auth == nil:
		return true
	case a.Auth == nil || b.Auth == nil:
		return false
	default:
		return a.Auth.User == b.Auth.User && a.Auth.Password == b.Auth.Password
	}
}

// runningKeys returns the identities currently served, sorted, for tests and
// logs.
func (r *minerProxyReloader) runningKeys() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.sortedRunningKeysLocked()
}

// sortedRunningKeysLocked returns the running identities sorted by key. The
// caller must hold mu.
func (r *minerProxyReloader) sortedRunningKeysLocked() []string {
	keys := make([]string, 0, len(r.running))
	for key := range r.running {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	return keys
}

// notify publishes the running set to onChange. It must be called without mu
// held, so a callback that reads the reloader back cannot deadlock it.
func (r *minerProxyReloader) notify(keys []string) {
	if r.onChange != nil {
		r.onChange(keys)
	}
}

// reloadSeq returns the last applied trigger sequence and whether a baseline
// has been taken yet.
func (r *minerProxyReloader) reloadSeq() (int64, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.lastSeq, r.seeded
}

// seedReloadSeq records the first baseline this process reads. It is a no-op
// once seeded: only the first watch() may adopt a sequence, so a restart can
// never swallow a change the previous watcher did not apply.
func (r *minerProxyReloader) seedReloadSeq(seq int64) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.seeded {
		return
	}
	r.lastSeq = seq
	r.seeded = true
}

// advanceReloadSeq records seq as applied, after a reload really succeeded. The
// assignment is unconditional, like the local baseline it replaces: the trigger
// file is written as current+1, so if it is ever recreated from scratch the
// sequence goes backwards, and refusing to move the baseline with it would
// re-apply every tick until it climbed past the old value.
func (r *minerProxyReloader) advanceReloadSeq(seq int64) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.lastSeq = seq
}

// seed records an identity this run already launched itself, with the cancel
// that stops it. Without it the first diff would see the launched slot as
// missing from its own bookkeeping and spawn a second one for the same
// identity - and re-identifying a live slot is exactly what the platform
// session must not do.
func (r *minerProxyReloader) seed(settings *connect.ProxySettings, cancel context.CancelFunc) {
	r.seedWorker(settings, cancel, nil)
}

// seedWorker is seed for a slot whose worker can say when it has returned.
func (r *minerProxyReloader) seedWorker(settings *connect.ProxySettings, cancel context.CancelFunc, done <-chan struct{}) {
	if settings == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.nextGeneration++
	r.running[settings.Key()] = &minerReloadSlot{settings: settings, cancel: cancel, generation: r.nextGeneration, done: done}
	delete(r.draining, settings.Key())
	if settings.Address != "" {
		// Claim, but never refuse: the configured set may legitimately put two
		// identities behind one address (providerSlotIdentities keys those
		// distinctly at start). The first claim wins and the guard below only
		// governs identities added while this run is live.
		r.addressOwners.LoadOrStore(settings.Address, settings.Key())
	}
}

// seedGeneration returns the generation assigned to a slot seeded by the
// initial provide launch.
func (r *minerProxyReloader) seedGeneration(settings *connect.ProxySettings, cancel context.CancelFunc, done <-chan struct{}) uint64 {
	r.seedWorker(settings, cancel, done)
	r.mu.Lock()
	defer r.mu.Unlock()
	if settings == nil || r.running[settings.Key()] == nil {
		return 0
	}
	return r.running[settings.Key()].generation
}

// workerExited withdraws only the slot generation whose worker completed.
// A stale worker can never remove a replacement that has since rotated in.
func (r *minerProxyReloader) workerExited(key string, generation uint64) bool {
	r.mu.Lock()
	slot := r.running[key]
	if slot == nil || slot.generation != generation {
		r.mu.Unlock()
		return false
	}
	delete(r.running, key)
	delete(r.draining, key)
	r.releaseAddress(slot.settings)
	keys := r.sortedRunningKeysLocked()
	r.mu.Unlock()
	r.notify(keys)
	return true
}

// reserveAddress claims a host:port for one identity, refusing an address that
// already belongs to a DIFFERENT identity. The refused key is not stored, so
// the running claim stays the one that is actually serving. A runtime add at a
// live address would otherwise silently re-identify the running slot: the slot
// hash depends on whether its address is shared, and that classification is
// fixed at start (provider_slot_identity.go).
func (r *minerProxyReloader) reserveAddress(settings *connect.ProxySettings) error {
	if settings == nil || settings.Address == "" {
		return nil
	}
	key := settings.Key()
	if existing, loaded := r.addressOwners.LoadOrStore(settings.Address, key); loaded {
		if owner, _ := existing.(string); owner != key {
			return proxyAddressRefusal{err: fmt.Errorf("address %s is already served by identity %s in this run; a second identity at one address would share its slot identity (restart to re-key)", redactedProxyAddress(settings.Address), proxyKeyDisplay(owner))}
		}
	}
	return nil
}

// releaseAddress drops the claim when the identity holding it stops, so a
// later reload can put a different identity on the same address without a
// restart.
func (r *minerProxyReloader) releaseAddress(settings *connect.ProxySettings) {
	if settings == nil || settings.Address == "" {
		return
	}
	r.addressOwners.CompareAndDelete(settings.Address, settings.Key())
}

// reload recomputes the desired set and applies it to the running pool.
//
// The whole reload — read and apply — holds mu, so two reloads cannot compute
// concurrently and apply in reverse order with a stale set winning.
//
// A rotation cancels the old slot before spawning the replacement: one identity
// must never hold two platform sessions at once. A rotation therefore has a
// brief window where the identity is not served; if the replacement fails to
// start it is not served at all, and the summary says so (Lost) rather than
// implying a clean swap.
//
// A panic anywhere in the body — the desired read, the direct toggle, a slot's
// cancel — releases mu on the way out. The watcher is supervised and restarted
// after a panic, and the restart has to be able to reach the reloader: a lock
// left held would deadlock the retry of the very sequence the panic
// interrupted, which looks exactly like the trigger being lost.
func (r *minerProxyReloader) reload() (minerReloadSummary, error) {
	return r.reloadContext(r.owningContext())
}

// reloadContext is reload bound to ctx: the retirement waits end when ctx is
// done or the reloader is stopped, and the reconciliation stops there instead
// of starting more workers.
func (r *minerProxyReloader) reloadContext(ctx context.Context) (minerReloadSummary, error) {
	var summary minerReloadSummary

	// Wait for the turn where the wait can be abandoned: another reload may be
	// holding mu inside a retirement wait for a full timeout.
	select {
	case r.entry <- struct{}{}:
		defer func() { <-r.entry }()
	case <-ctx.Done():
		return summary, ctx.Err()
	case <-r.stopCh:
		return summary, errProxyReloaderStopped
	}

	r.mu.Lock()
	locked := true
	defer func() {
		if locked {
			r.mu.Unlock()
		}
	}()
	if r.stopped {
		return summary, errProxyReloaderStopped
	}

	// The operator's native direct toggle first, before the desired proxy set
	// is read: the direct slot is not part of that diff, and a failed proxy
	// read must not leave a `direct off` unapplied (direct_slot.go, onReload).
	if r.onReload != nil {
		r.onReload()
	}

	desired, skipped, err := r.desired()
	if err != nil {
		// Leave the pool exactly as it is. A failed read is not permission to
		// stop serving.
		return summary, fmt.Errorf("reload aborted, running set left as-is: %w", err)
	}
	summary.Skipped = skipped

	wanted := make(map[string]*connect.ProxySettings, len(desired))
	for _, settings := range desired {
		if settings == nil {
			continue
		}
		wanted[settings.Key()] = settings
	}
	for key := range r.loggedRefusals {
		if _, ok := wanted[key]; !ok {
			delete(r.loggedRefusals, key)
		}
	}

	// A desired identity at an address this run still serves is a replacement,
	// not a drain: the old slot must release the address claim in this same
	// reload or the addition is refused. A changed username at one address is
	// exactly this case, because the username is part of the identity key.
	wantedAddress := make(map[string]string, len(wanted))
	for key, settings := range wanted {
		if settings.Address != "" {
			wantedAddress[settings.Address] = key
		}
	}

	// Stop what is gone first. A changed username at a live address is a removal
	// of the old identity plus an addition of the new one, and the addition is
	// refused while the old identity still owns the address. Retiring before
	// adding also means a failed addition can no longer be the reason a removal
	// was skipped or came late.
	for key, slot := range r.running {
		if _, ok := wanted[key]; ok {
			continue
		}
		if slot.settings != nil && slot.settings.Address != "" {
			if nextKey, ok := wantedAddress[slot.settings.Address]; ok && nextKey != key {
				// Retire at once, as a credential rotation does: draining
				// would keep the address claim and the replacement would be
				// refused for as long as this slot serves its clients. Check
				// this before the draining skip so a slot already draining is
				// still retired for a replacement at its address.
				r.retireLocked(key, slot)
				summary.Removed++
				continue
			}
		}
		if generation, draining := r.draining[key]; draining && generation == slot.generation {
			continue
		}
		if h3IdentityHasClients(key) {
			// A removed proxy keeps serving its live clients until they
			// leave; the slot is retired once it is idle.
			r.beginDrainLocked(key, slot)
			summary.Removed++
			continue
		}
		r.retireLocked(key, slot)
		summary.Removed++
	}

	timeout := r.retireTimeout
	if timeout <= 0 {
		timeout = minerRetireTimeout
	}
	budget := &retireBudget{timeout: timeout}
	defer budget.stop()

	var errs []error
	for key, settings := range wanted {
		if err := reloadInterrupted(ctx, r.stopCh); err != nil {
			errs = append(errs, err)
			break
		}
		slot, ok := r.running[key]
		if ok && sameProxyCredentials(slot.settings, settings) {
			// The identity is desired again before its clients left: call off
			// the drain and keep serving the slot it already has.
			delete(r.draining, key)
			summary.Unchanged++
			continue
		}
		if ok {
			// Rotate: cancel first so the identity cannot hold two sessions.
			r.retireLocked(key, slot)
		}
		r.nextGeneration++
		generation := r.nextGeneration
		var cancel context.CancelFunc
		var done <-chan struct{}
		spawnErr := r.awaitRetiredLocked(ctx, budget, key, settings)
		if spawnErr == nil {
			// The wait can end because the worker finished at the same moment
			// the caller gave up; a slot must not start after that.
			spawnErr = reloadInterrupted(ctx, r.stopCh)
		}
		switch {
		case spawnErr != nil:
		case r.spawnGeneration != nil:
			cancel, done, spawnErr = r.spawnGeneration(settings, generation)
		default:
			cancel, spawnErr = r.spawn(settings)
		}
		if spawnErr != nil {
			// A cancel returned alongside an error would otherwise leak.
			if cancel != nil {
				cancel()
			}
			wrappedErr := fmt.Errorf("start %s: %w", proxyKeyDisplay(key), spawnErr)
			if errors.Is(spawnErr, errProxyReloadRefused) {
				if r.loggedRefusals == nil {
					r.loggedRefusals = map[string]string{}
				}
				if message := wrappedErr.Error(); r.loggedRefusals[key] != message {
					r.loggedRefusals[key] = message
					tlog("[proxy] reload refused: %v (logged once; not retrying until the proxies change)\n", wrappedErr)
				}
			}
			errs = append(errs, wrappedErr)
			if ok {
				// The old slot is gone and the replacement is not running.
				summary.Lost++
				errs = append(errs, fmt.Errorf("identity %s is no longer served after a failed rotation", proxyKeyDisplay(key)))
			}
			// Keep reconciling: one bad identity must not freeze every other
			// operator change.
			continue
		}
		delete(r.loggedRefusals, key)
		r.running[key] = &minerReloadSlot{settings: settings, cancel: cancel, generation: generation, done: done}
		delete(r.draining, key)
		if ok {
			summary.Rotated++
		} else {
			summary.Added++
		}
	}

	keys := r.sortedRunningKeysLocked()
	r.mu.Unlock()
	locked = false

	// Publish the applied set: the OOM cap and the control surface's running
	// set both describe what this run is really serving.
	r.notify(keys)

	// The apply half: the desired read this reload just did is side-effect
	// free, so the ranking and any relaunch it implies are driven from here,
	// with the pool already reconciled and no lock held.
	if r.onApplied != nil {
		applied := make([]*connect.ProxySettings, 0, len(desired))
		for _, settings := range desired {
			if settings != nil {
				applied = append(applied, settings)
			}
		}
		r.onApplied(applied)
	}

	return summary, errors.Join(errs...)
}

// reloadInterrupted reports why a reload must stop reconciling, if it must.
func reloadInterrupted(ctx context.Context, stopCh <-chan struct{}) error {
	select {
	case <-stopCh:
		return errProxyReloaderStopped
	default:
	}
	return ctx.Err()
}

// installProvideH3Relauncher publishes the provide run's per-identity relaunch
// facility for the life of the run, and returns the function that clears it.
//
// It is the run's wiring for F-04: the h3 relaunch pass only ever starts when a
// relauncher is published, and before this existed `set h3 ...` reported a live
// change and did nothing. A nil reloader (a profile run, which owns a fixed,
// validated slot set) publishes nothing: there is no slot bookkeeping to detach
// through, so a relaunch could not remove the running identity and would only
// claim an effect it cannot have.
func installProvideH3Relauncher(ctx context.Context, reloader *minerProxyReloader) (clear func()) {
	if reloader == nil {
		return func() {}
	}
	ctx, cancel := context.WithCancel(ctx)
	relauncher := &minerH3Relauncher{ctx: ctx, reloader: reloader}
	setH3IdentityRelauncher(relauncher)
	shedder := &h3OutageShedder{}
	shedDone := make(chan struct{})
	go func() {
		defer close(shedDone)
		runH3OutageShed(ctx, shedder, h3OutageEvidence)
	}()
	// The run waits for the goroutines it started here, so none of them is
	// still reading run state when a later run replaces it.
	return func() {
		setH3IdentityRelauncher(nil)
		cancel()
		<-shedDone
		relauncher.stopPasses()
		resetH3OutageShed(shedder)
	}
}

// relaunchIdentity stops one running identity so its next launch builds under
// the current setting, and reports false when this run is not serving it.
//
// The slot is cancelled and dropped from the bookkeeping in ONE critical
// section, then the pool is reconciled by a reload. That ordering is the whole
// point: a detach that left the bookkeeping alone would make the next diff
// report the identity "unchanged" and never spawn it again - the identity would
// be silently gone until a restart. Detaching through here is what lets an h3
// mode change reconnect an identity without a restart (see
// minerH3Relauncher).
//
// The reload respawns every identity the desired set claims and this run is not
// serving, so the replacement is accounted for exactly like any other slot
// (address claim, progress census admission, onChange publication). A failure
// is logged and the identity stays down, which the reloader's own summary and
// next reload report like any other lost slot.
func (r *minerProxyReloader) relaunchIdentity(key string) bool {
	return r.relaunchIdentityContext(context.Background(), key)
}

// relaunchIdentityContext is relaunchIdentity whose reload ends with ctx.
func (r *minerProxyReloader) relaunchIdentityContext(ctx context.Context, key string) bool {
	r.mu.Lock()
	slot, ok := r.running[key]
	if !ok {
		r.mu.Unlock()
		return false
	}
	r.retireLocked(key, slot)
	r.mu.Unlock()

	if _, err := r.reloadContext(ctx); err != nil {
		if nonRefusal := reloadNonRefusalError(err); nonRefusal != nil {
			tlog("[h3] reload after detaching %s failed: %v\n", proxyKeyDisplay(key), nonRefusal)
		}
	}
	return true
}

// minerH3Relauncher is the provide run's h3IdentityRelauncher: the per-identity
// relaunch facility the h3 relaunch pass drives (h3_proxy_set.go). It is backed
// by the live reloader, which owns the slots and their cancels, so a relaunch is
// a detach the reloader itself accounts for rather than one imposed from
// outside it.
type minerH3Relauncher struct {
	ctx      context.Context
	reloader *minerProxyReloader

	passMu  sync.Mutex
	stopped bool
	passes  sync.WaitGroup
}

// goPass runs a relaunch pass that stopPasses waits for. A pass started after
// the stop is dropped: the run is ending.
func (r *minerH3Relauncher) goPass(pass func()) {
	r.passMu.Lock()
	defer r.passMu.Unlock()
	if r.stopped {
		return
	}
	r.passes.Add(1)
	go func() {
		defer r.passes.Done()
		pass()
	}()
}

// stopPasses refuses new passes and waits for the running ones. The caller
// cancels ctx first so they end promptly.
func (r *minerH3Relauncher) stopPasses() {
	r.passMu.Lock()
	r.stopped = true
	r.passMu.Unlock()
	r.passes.Wait()
}

func (r *minerH3Relauncher) detachForRelaunch(key string) bool {
	return r.reloader.relaunchIdentityContext(r.ctx, key)
}

// hasClients reports whether the identity is serving clients right now, so the
// relaunch pass can leave a live session alone and retry it later. v33 reads
// connect.ProxyBandwidthByKey(addr).Clients; the pinned connect does not export
// that registry, so the miner's own identity-keyed counters - the same objects
// the earnings recorder folds - are the equivalent.
func (r *minerH3Relauncher) hasClients(key string) bool {
	return h3IdentityHasClients(key)
}

func (r *minerH3Relauncher) runContext() context.Context { return r.ctx }

// h3IdentityHasClients is "is this identity serving clients now", read from the
// live per-identity bandwidth counters the provide loop publishes when a slot
// installs its counter and withdraws when it exits. An identity with no
// published counter is not running here, which is not busy.
func h3IdentityHasClients(key string) bool {
	bw := proxyEarnBandwidthFor(key)
	return bw != nil && bw.Clients.Load() > 0
}

// errProxyReloaderStopped reports a reload refused because the reloader has
// already been stopped (shutdown or a hotswap yield).
var errProxyReloaderStopped = errors.New("proxy reloader stopped")

// errProxyReloadRefused marks a configuration refusal that repeating the
// reload cannot change: a second identity at a live address. The watcher
// reports it once and marks the trigger handled instead of repeating it on
// every tick.
var errProxyReloadRefused = errors.New("proxy reload refused")

// proxyAddressRefusal wraps a permanent refusal, such as a second identity at
// a live address, as errProxyReloadRefused without changing its message or its
// other matches.
type proxyAddressRefusal struct{ err error }

func (e proxyAddressRefusal) Error() string { return e.err.Error() }
func (e proxyAddressRefusal) Unwrap() error { return e.err }
func (e proxyAddressRefusal) Is(target error) bool {
	return target == errProxyReloadRefused
}

// reloadRefusalOnly reports whether every cause in err is a permanent
// refusal, so a reload that also failed transiently still gets retried.
func reloadRefusalOnly(err error) bool {
	if err == nil {
		return false
	}
	if joined, ok := err.(interface{ Unwrap() []error }); ok {
		children := joined.Unwrap()
		if len(children) == 0 {
			return false
		}
		for _, child := range children {
			if !reloadRefusalOnly(child) {
				return false
			}
		}
		return true
	}
	return errors.Is(err, errProxyReloadRefused)
}

// reloadNonRefusalError returns err with permanent refusal leaves removed, or
// nil when every cause in err is a permanent refusal.
func reloadNonRefusalError(err error) error {
	if err == nil {
		return nil
	}
	if joined, ok := err.(interface{ Unwrap() []error }); ok {
		var kept []error
		for _, child := range joined.Unwrap() {
			if rem := reloadNonRefusalError(child); rem != nil {
				kept = append(kept, rem)
			}
		}
		return errors.Join(kept...)
	}
	if errors.Is(err, errProxyReloadRefused) {
		return nil
	}
	return err
}

// cancelSlots cancels the given identities, for the degraded-proxy reaper, the
// pool controller's pressure cut, and proxy audit's park. reap is the
// reaper-shaped wrapper over it.
//
// It is the miner's proxyCancelMap half of the provider's reapProxies: cancel
// each running slot under mu, release the address it claimed, forget it, and
// publish the resulting running set once. The identities that were actually
// cancelled are returned — a key this run is not running is skipped, because a
// slot the reloader does not own is not the caller's to cancel, and the caller
// needs the exact set to record its hold against (and, for a pressure cut, to
// persist a target it can prove).
//
// stillEligible, when set, re-checks one identity immediately before its cancel
// and under the same lock, so a proxy that recovered (or picked up clients)
// between the snapshot and the act is skipped. onCancelled, when set, runs for
// each identity that is really cancelled, also under the lock: proxy audit
// records its park and backoff there, because a reload running between the
// cancel and the record would see the identity not running and eligible, and
// relaunch what was just parked. Neither callback may take this lock, and both
// run in a per-identity scope so a panic cannot leave it held.
//
// A stopped reloader cancels nothing: stop() is terminal, and a caller that
// landed after a yield must not pretend it cancelled anything.
func (r *minerProxyReloader) cancelSlots(keys []string, stillEligible func(key string) bool, onCancelled func(key string)) []string {
	var cancelled []string
	for _, key := range keys {
		// One function per identity so the lock is released by defer even when
		// a callback panics.
		func() {
			r.mu.Lock()
			defer r.mu.Unlock()
			if r.stopped {
				return
			}
			if stillEligible != nil && !stillEligible(key) {
				return
			}
			slot, ok := r.running[key]
			if !ok {
				return
			}
			if onCancelled != nil {
				onCancelled(key)
			}
			r.retireLocked(key, slot)
			cancelled = append(cancelled, key)
		}()
	}
	if len(cancelled) == 0 {
		return nil
	}
	sort.Strings(cancelled)

	r.mu.Lock()
	running := r.sortedRunningKeysLocked()
	r.mu.Unlock()

	// Publish outside the lock, like reload and stop: the OOM cap and the
	// control surface's running set must describe what is really served.
	r.notify(running)
	return cancelled
}

// reap cancels the given identities, for the degraded-proxy reaper. It is
// cancelSlots without the audit hooks.
func (r *minerProxyReloader) reap(keys []string) []string {
	return r.cancelSlots(keys, nil, nil)
}

// stop cancels every slot the reloader started, for shutdown and for a hotswap
// yield (the successor takes the pool over and this process must not keep
// holding sessions).
func (r *minerProxyReloader) stop() {
	// Before mu: a reload holds mu through its retirement waits and must hear
	// about the stop to release it.
	r.stopOnce.Do(func() { close(r.stopCh) })
	r.mu.Lock()
	// Terminal: a reload already past the stopped check must not re-spawn the
	// pool after a yield, and the watcher must stop polling a trigger for a
	// process that no longer serves.
	r.stopped = true
	if r.watchCancel != nil {
		r.watchCancel()
		r.watchCancel = nil
	}
	for key, slot := range r.running {
		slot.cancel()
		r.releaseAddress(slot.settings)
		delete(r.running, key)
		delete(r.draining, key)
	}
	keys := r.sortedRunningKeysLocked()
	r.mu.Unlock()
	// Nothing can be parked through this reloader any more.
	currentMinerProxyReloader.CompareAndSwap(r, nil)
	r.notify(keys)
}

// proxyReloadWatcherActive reports whether this process applies reload
// triggers, so a control-socket reader can tell clients that `proxy add`
// really does take effect without a restart rather than following a
// build-time flag. It is set by the watcher below; no reader is wired yet.
var proxyReloadWatcherActive atomic.Bool

// currentMinerProxyReloader is the reloader of the running provide loop, or nil
// when this process is not serving (a profile run pins its slot set and builds
// none). It is the only handle anything outside the provide loop has on the
// running slots, so proxy audit parks through it (proxy_manager_audit_park.go):
// a park has to cancel the slot the reloader owns, not a copy of its cancel.
//
// It is a process-wide pointer rather than a parameter because the manager
// starts its audit loop before the provide run builds the reloader; the audit
// resolves it per tick, so a nil now and a value later is the normal startup
// order.
var currentMinerProxyReloader atomic.Pointer[minerProxyReloader]

// watch polls the reload trigger until ctx ends, applying a reload whenever the
// sequence number changes. The interval matches the provider's two-second
// contract, which is what the CLI's "no restart" promise is measured against.
//
// A failed reload leaves the sequence unrecorded, so the change is retried
// instead of being silently dropped, with a wait that grows between attempts
// while the failure lasts. A fresh trigger sequence tries at once. A refusal
// that only an operator edit can change is reported once and marked handled,
// so it does not run the same reload on every tick forever. The record is on
// the reloader, so a watcher the supervisor restarts after a panic resumes
// from the last sequence that really applied and retries the one that did not.
func (r *minerProxyReloader) watch(ctx context.Context, path string, interval time.Duration) {
	// Publish that this process now applies reloads only once the baseline has
	// been read: "active" must mean "polling from a known sequence". Set any
	// earlier and a reader can conclude the watcher will apply a change that
	// its first tick will silently miss.
	defer proxyReloadWatcherActive.Store(false)

	// stop() ends this watcher, not just the run ctx: a yielded process must
	// not keep polling a trigger it will refuse to apply.
	ctx, cancel := context.WithCancel(ctx)
	r.mu.Lock()
	if r.stopped {
		r.mu.Unlock()
		cancel()
		return
	}
	r.watchCancel = cancel
	r.mu.Unlock()
	defer cancel()

	if interval <= 0 {
		interval = minerProxyReloadWatchInterval
	}
	// Seed the baseline once for the reloader's whole life, not once per
	// watch(). The supervisor restarts this watcher after a panic, and the
	// sequence that was being applied when it died must stay pending: a fresh
	// read here would adopt it as the new baseline and the change would never
	// be retried (see lastSeq on minerProxyReloader).
	//
	// The baseline startup read before its snapshot wins over a fresh read: a
	// trigger written since then is a change the launch set does not include.
	if _, seeded := r.reloadSeq(); !seeded {
		seq, ok := takeStartupReloadBaseline(path)
		if !ok {
			seq, _ = readReloadSeq(path)
		}
		r.seedReloadSeq(int64(seq))
	}
	// Publish only now: a reader that sees "active" must be able to rely on
	// the watcher having a baseline, or it will write a change the first tick
	// treats as already seen.
	proxyReloadWatcherActive.Store(true)
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	// A persistent failure backs off instead of writing two log lines every
	// tick; a new trigger sequence is a fresh operator change and tries at once.
	var failedSeq int64 = -1
	var failedAt time.Time
	var retryDelay time.Duration
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			seq, err := readReloadSeq(path)
			if err != nil {
				tlog("[proxy] reload trigger read failed: %v\n", err)
				continue
			}
			// The baseline is the reloader's, so a watcher restarted after a
			// panic resumes from the last sequence that really applied.
			lastSeq, _ := r.reloadSeq()
			if int64(seq) == lastSeq {
				continue
			}
			if int64(seq) == failedSeq {
				if retryDelay < minerProxyReloadWatchInterval {
					retryDelay = minerProxyReloadWatchInterval
				}
				if time.Since(failedAt) < retryDelay {
					continue
				}
			} else {
				failedSeq = -1
				retryDelay = 0
			}
			tlog("🔄 [proxy] reload requested (trigger #%d, was #%d)\n", seq, lastSeq)
			summary, err := r.reloadContext(ctx)
			if err != nil {
				if errors.Is(err, errProxyReloaderStopped) {
					return
				}
				if reloadRefusalOnly(err) {
					r.advanceReloadSeq(int64(seq))
					failedSeq = -1
					retryDelay = 0
					continue
				}
				if failedSeq != int64(seq) {
					retryDelay = minerProxyReloadWatchInterval
				} else {
					retryDelay *= 2
				}
				if retryDelay > minerReloadRetryMaxDelay {
					retryDelay = minerReloadRetryMaxDelay
				}
				failedSeq = int64(seq)
				failedAt = time.Now()
				if nonRefusal := reloadNonRefusalError(err); nonRefusal != nil {
					err = nonRefusal
				}
				tlog("[proxy] reload failed: %v (retrying in %s)\n", err, retryDelay)
				continue
			}
			failedSeq = -1
			retryDelay = 0
			// Advanced only on success: a panic before here, or a failed
			// reload, leaves the sequence pending for the restart or the next
			// tick to retry.
			r.advanceReloadSeq(int64(seq))
			tlog("✅ [proxy] reload complete: %s\n", summary)
		}
	}
}

// minerProxyReloadWatchInterval is the poll cadence for the reload trigger. The
// operator-facing promise is a couple of seconds, and the trigger write already
// debounces at 30s, so this loop is cheap.
const minerProxyReloadWatchInterval = 2 * time.Second

// minerReloadRetryMaxDelay caps the wait between retries of a failed reload.
const minerReloadRetryMaxDelay = 5 * time.Minute

// reconciliationReloadInterval is how often the reconciler forces a reload
// cycle whether or not anything is known to have changed. It is a safety net,
// not the primary reload path: a transient failure can leave still-desired
// proxies out of the running set with no later event scheduled to bring them
// back, and a node with a static proxy file has almost no other events. The
// pass is cheap when nothing is wrong: a reload that already matches the
// desired set adds and removes nothing.
var reconciliationReloadInterval = time.Hour

// runReloadReconciler writes a reload trigger on a fixed cadence until ctx
// ends, so the watcher applies the desired set at least once per interval.
func runReloadReconciler(ctx context.Context) {
	path, err := proxyReloadPath()
	if err != nil {
		tlog("[proxy] warning: could not determine reload path for reconciler: %v\n", err)
		return
	}
	ticker := time.NewTicker(reconciliationReloadInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			if err := writeReloadTrigger(path); err != nil {
				tlog("[proxy] warn: reconciliation reload trigger write failed: %v\n", err)
			}
		}
	}
}
