package miner

import (
	"context"
	"math/rand/v2"
	"sync"
	"sync/atomic"
	"time"

	"github.com/urfoundation/sn/miner/bandwidth"
)

// proxy_manager_admission_gate.go ports the 3.23-fix v33 provider's
// proxy_admission_gate.go: it sits in front of the shared
// globalAuthRateLimiter and decides, among every proxy currently waiting for
// an auth slot, which one gets the next token. Without this, every proxy's
// retry competes for the same scarce budget with identical priority — a proxy
// on its 9th retry (already very likely dead) gets exactly the same chance at
// the next slot as a proxy that's never been tried, which wastes most of the
// budget re-poking probably-dead proxies instead of discovering whether a
// fresh one works.
//
// Priority is a weighted lottery, not a strict ordering: every waiter gets
// ticket weight 1/(failures+1), so untried proxies are heavily favored but a
// proxy with a long failure history is never fully excluded. A strict
// "untried first" rule would starve retries entirely once the candidate pool
// is large enough to keep refilling itself — which it always is here, via the
// 15-minute URL-source requeue constantly reintroducing candidates.
//
// proxyAdmissionMaxConcurrency bounds how many admitted auth attempts can be
// in flight at once, independent of the rate limiter's start rate. The rate
// limiter only throttles how fast new attempts are *released* — it doesn't
// know how long a released attempt takes to finish. A SOCKS5 proxy that hangs
// for several seconds before timing out, released at even a modest rate, can
// pile up far more simultaneous in-flight connections to the API than the
// configured rate would suggest. This semaphore caps that regardless of how
// slow individual attempts are.
const proxyAdmissionMaxConcurrency = 5

type proxyAdmissionGate struct {
	limiter     *authRateLimiter
	concurrency chan struct{}

	mu      sync.Mutex
	waiters []*admissionWaiter
	wake    chan struct{}

	// inAdmit counts attempts that are waiting for a slot or running with one:
	// incremented on entry to Admit, decremented when Admit fails or when the
	// returned release runs. QuietFor reads only this atomic, so a probe
	// polling it can never contend with auth for g.mu.
	//
	// The gate used to keep a last-activity clock beside it, for an auth-idle
	// window the smart dialer's probes waited out. That window is gone (see
	// QuietFor): a node running thousands of identities is never auth-idle for
	// two minutes, so the clock only made the probes wait forever, and what a
	// probe disturbs is the egress path's client traffic, not the auth budget.
	inAdmit atomic.Int64
}

type admissionWaiter struct {
	weight float64
	ready  chan struct{}
}

func newProxyAdmissionGate(limiter *authRateLimiter) *proxyAdmissionGate {
	g := &proxyAdmissionGate{
		limiter:     limiter,
		wake:        make(chan struct{}, 1),
		concurrency: make(chan struct{}, proxyAdmissionMaxConcurrency),
	}
	// The dispatcher has no shutdown of its own: the gate is built for the life
	// of the process (the global one at init), so a background context is its
	// lifetime. It runs under the supervisor so a panic in one dispatch pass
	// restarts it with backoff. Every proxy auth in the process waits on this
	// loop, so a contained-but-dead dispatcher would wedge all of them until
	// the process restarted.
	ref := newLoopRef("proxy_admission_dispatch")
	go func() { superviseLoop(context.Background(), ref, g.dispatchLoop, nil) }()
	return g
}

var globalProxyAdmissionGate = newProxyAdmissionGate(globalAuthRateLimiter)

// Admit blocks until the caller is granted the next auth-rate-limiter slot,
// or ctx is done. failureCount is the calling proxy's lifetime failure count
// (see proxyFailureHistory) — lower means higher priority in the lottery.
//
// On success, Admit also returns a release func that the caller MUST call
// exactly once when its auth attempt finishes, success or failure. A sign-in
// that waits between attempts uses proxyAdmissionHold instead.
// This is what enforces proxyAdmissionMaxConcurrency: the in-flight slot
// reserved by dispatchLoop for this waiter isn't freed until release() runs.
//
// A nil proxySettings caller (the direct provider identity) is a first-class
// participant: v33 weighs it by its own lifetime failure count through the
// same gate, and the release/ctx contract is identical.
func (g *proxyAdmissionGate) Admit(ctx context.Context, failureCount int) (release func(), err error) {
	w := &admissionWaiter{
		weight: 1.0 / float64(failureCount+1),
		ready:  make(chan struct{}),
	}
	g.inAdmit.Add(1)
	g.push(w)

	select {
	case <-w.ready:
		return func() {
			<-g.concurrency
			g.inAdmit.Add(-1)
		}, nil
	case <-ctx.Done():
		defer g.inAdmit.Add(-1)
		g.remove(w)
		select {
		case <-w.ready:
			// ctx was cancelled after the dispatch loop selected this
			// waiter and claimed a concurrency slot for it — release
			// the slot now so it isn't permanently leaked.
			<-g.concurrency
		default:
		}
		return nil, ctx.Err()
	}
}

// proxyAdmissionHold is one sign-in's claim on an in-flight slot. The sign-in
// gives the slot back while it only waits for its next attempt and takes one
// again for the attempt itself. release may run any number of times, so a
// deferred release covers every exit, a panic included. A nil hold is a caller
// outside the gate; its methods do nothing.
type proxyAdmissionHold struct {
	gate *proxyAdmissionGate
	// failureCount is the identity's lifetime count when it was first admitted.
	failureCount int
	free         atomic.Pointer[func()]
}

// admitProviderSignIn waits for a slot and returns the hold on it.
func admitProviderSignIn(ctx context.Context, gate *proxyAdmissionGate, failureCount int) (*proxyAdmissionHold, error) {
	hold := &proxyAdmissionHold{gate: gate, failureCount: failureCount}
	if err := hold.reacquire(ctx, 0); err != nil {
		return nil, err
	}
	return hold, nil
}

func (h *proxyAdmissionHold) held() bool {
	return h != nil && h.free.Load() != nil
}

func (h *proxyAdmissionHold) release() {
	if h == nil {
		return
	}
	if free := h.free.Swap(nil); free != nil {
		(*free)()
	}
}

// reacquire waits for a slot again. failures is how often this sign-in has
// failed so far, added to the lifetime count, so untried identities go ahead
// of one that keeps failing.
func (h *proxyAdmissionHold) reacquire(ctx context.Context, failures int) error {
	if h == nil || h.held() {
		return nil
	}
	free, err := h.gate.Admit(ctx, h.failureCount+failures)
	if err != nil {
		return err
	}
	h.free.Store(&free)
	return nil
}

type proxyAdmissionHoldKey struct{}

// withProxyAdmissionHold hands hold to the retry loops under ctx.
func withProxyAdmissionHold(ctx context.Context, hold *proxyAdmissionHold) context.Context {
	return context.WithValue(ctx, proxyAdmissionHoldKey{}, hold)
}

func proxyAdmissionHoldFrom(ctx context.Context) *proxyAdmissionHold {
	hold, _ := ctx.Value(proxyAdmissionHoldKey{}).(*proxyAdmissionHold)
	return hold
}

// QuietFor reports whether background probing may touch the network right now,
// for an egress path whose client traffic is accounted by counters.
//
// It used to be the AUTH-idle window: no identity waiting for or running an
// auth attempt, and none for at least d. On the provider's handful of
// identities that is reachable; on a miner running thousands, some slot is
// always authenticating, so the window never opens and the probes it gated
// simply never run. And auth is not the resource a probe disturbs: the probe
// dials through a proxy's egress, so what it competes with is the client
// traffic served on that egress. That is why this reads the TRAFFIC clock
// instead:
//
//   - the path's counters must have carried no client session for d
//     (bandwidth.ProxyBandwidth.TrafficIdleFor). Idleness is asked per path,
//     not process-wide, because a node that serves clients continuously is
//     never globally quiet and a path that is quiet right now is still a fine
//     place to probe.
//
// It only reads the counters' session lock, which auth never takes, so a probe
// polling it cannot make auth wait.
func (g *proxyAdmissionGate) QuietFor(counters []*bandwidth.ProxyBandwidth, d time.Duration) bool {
	for _, bw := range counters {
		// TrafficIdleFor is negative while a session is open, so a counter that
		// is serving right now is busy even when d is zero.
		if bw != nil && bw.TrafficIdleFor() < d {
			return false
		}
	}
	return true
}

func (g *proxyAdmissionGate) push(w *admissionWaiter) {
	g.mu.Lock()
	g.waiters = append(g.waiters, w)
	wasEmpty := len(g.waiters) == 1
	g.mu.Unlock()

	if wasEmpty {
		select {
		case g.wake <- struct{}{}:
		default:
		}
	}
}

func (g *proxyAdmissionGate) remove(w *admissionWaiter) {
	g.mu.Lock()
	defer g.mu.Unlock()
	for i, x := range g.waiters {
		if x == w {
			g.waiters = append(g.waiters[:i], g.waiters[i+1:]...)
			return
		}
	}
}

// dispatchLoop is the single admission dispatcher. Every proxy auth waits on
// it, so it runs under superviseLoop (newProxyAdmissionGate): a panic ends one
// run and the supervisor restarts the loop with backoff. dispatchOnce gives
// back the in-flight slot a panicking pass had reserved, so the restarted loop
// does not start life with proxyAdmissionMaxConcurrency permanently short.
func (g *proxyAdmissionGate) dispatchLoop() {
	for {
		if !g.dispatchOnce() {
			// The limiter fails only on a canceled context, and this loop
			// waits on context.Background(), so this is not an orderly end.
			// Returning hands the loop to the supervisor, which restarts it
			// with backoff instead of leaving every auth blocked on a dead
			// dispatcher.
			return
		}
	}
}

// dispatchOnce runs one dispatch pass and reports whether the loop continues.
//
// The pass can panic (the release path samples weights, wakes a waiter and
// touches the rate limiter). It must not take the in-flight concurrency slot it
// reserved down with it: a leaked token per panic eats
// proxyAdmissionMaxConcurrency and wedges every proxy auth for the life of the
// process. So the slot is tracked here and handed back as the panic unwinds,
// before the supervisor recovers and restarts the loop.
func (g *proxyAdmissionGate) dispatchOnce() bool {
	// held is true while this pass owns a concurrency slot it has not handed
	// to a released waiter.
	held := false
	defer func() {
		if !held {
			return
		}
		// Non-blocking: a released waiter may have consumed this token
		// already, in which case the count is balanced and there is nothing
		// to give back. Blocking here would wedge the dispatcher — the exact
		// failure this release exists to prevent.
		select {
		case <-g.concurrency:
		default:
		}
	}()

	g.waitForWaiter()

	// Block here until an in-flight slot is free, before even
	// consulting the rate limiter, so the rate limiter's start rate is
	// never used to release more concurrent attempts than this allows.
	g.concurrency <- struct{}{}
	held = true

	if err := g.limiter.Wait(context.Background()); err != nil {
		<-g.concurrency
		held = false
		return false
	}
	if !g.releaseWeightedRandom() {
		// The waiter that justified entering this iteration was
		// removed out from under us (e.g. its ctx was canceled) before
		// we got to release anyone. Nobody is holding this slot — give
		// it back instead of leaking it forever.
		<-g.concurrency
	}
	// Either way this pass no longer owns the slot: releaseWeightedRandom
	// handed it to the waiter it released.
	held = false
	return true
}

func (g *proxyAdmissionGate) waitForWaiter() {
	for {
		g.mu.Lock()
		n := len(g.waiters)
		g.mu.Unlock()
		if n > 0 {
			return
		}
		<-g.wake
	}
}

// releaseWeightedRandom picks one currently-queued waiter via weighted
// random selection (weighted by ticket value) and releases it. Random
// rather than strict top-weight selection so a long-shot retry still has a
// real, if small, chance to land instead of being deterministically starved
// out by a steady stream of higher-weight untried proxies. Returns false if
// there was no waiter left to release.
func (g *proxyAdmissionGate) releaseWeightedRandom() bool {
	g.mu.Lock()
	// Deferred, so a panic while selecting or waking a waiter unwinds with the
	// lock released: the supervisor restarts the dispatcher, and a mutex left
	// held by the panicking pass would block that restart forever in
	// waitForWaiter — every proxy auth with it.
	defer g.mu.Unlock()
	if len(g.waiters) == 0 {
		return false
	}

	total := 0.0
	for _, w := range g.waiters {
		total += w.weight
	}

	r := rand.Float64() * total
	chosen := 0
	cum := 0.0
	for i, w := range g.waiters {
		cum += w.weight
		if r <= cum {
			chosen = i
			break
		}
	}

	w := g.waiters[chosen]
	g.waiters = append(g.waiters[:chosen:chosen], g.waiters[chosen+1:]...)
	close(w.ready)

	return true
}
