package miner

// direct_slot.go owns the native direct slot of a running provide run.
//
// The slot is the nil-settings entry of the launch list (run.go): the box's own
// egress, no proxy identity and no ProxySettings. `provider direct on|off`
// (cmd_direct.go) persists <state>/direct and pokes the proxy reload trigger,
// but until this handle existed nothing in the running process applied the
// change: the toggle was read at startup and by the direct grader only, so the
// CLI printed DISABLED while the direct slot kept serving. That is the abuse
// report / legal takedown case where the toggle has to be real, not advisory.
//
// The handle is deliberately NOT part of the proxy reloader's registry: the
// direct slot is not a proxy identity, has no proxy failure history, and must
// never be diffed against proxy_url.json. It is one cancellable launch that the
// control path reaches through minerProxyReloader.onReload, and it runs the
// same provideWithProxy launch the startup loop runs (no second launch path).

import (
	"context"
	"errors"
	"fmt"
	"runtime/debug"
	"sync"
	"time"

	"github.com/urnetwork/connect"
)

// directSlot is the run's one handle on its native direct slot.
//
// It keeps a small controller goroutine (serve) alive for the whole run. The
// controller launches provideWithProxy while the operator toggle is on, cancels
// that launch when it goes off, and parks without returning while it stays off.
// Parking rather than returning matters: the run's join waits on its slots, so
// a direct-only provider whose slot simply exited would end the process and
// `provider direct on` would have nothing to start. Only an operator stop is
// looped over; any other end of a launch (yield, provider failure) ends the
// controller exactly as the fixed launch did before.
type directSlot struct {
	ctx    context.Context
	launch func(context.Context, uint64) error
	index  uint64
	// onStart narrates one launch (the run's provider_started event). It runs
	// on the controller goroutine, before the launch, once per start.
	onStart func(uint64)
	// othersServing reports whether the run has other slots at work. While it
	// does, a failed direct launch is retried: ending the slot would leave
	// direct and the extender role off until a restart. Nil or false keeps the
	// failure ending the slot, so a direct-only run restarts.
	othersServing func() bool
	// onFailure narrates a failed launch that is going to be retried.
	onFailure func(uint64, error)
	// wait is the backoff sleep, cut short by the context, a wake, or the
	// last other slot ending.
	wait func(context.Context, <-chan struct{}, time.Duration)

	mu      sync.Mutex
	enabled bool
	// cancel is the live launch's cancel, nil whenever the slot is parked or
	// between launches.
	cancel context.CancelFunc
	// stopping marks the live launch as cancelled by the operator toggle. The
	// controller reads it after the launch returns: an operator stop is not a
	// provider failure and must not end the run.
	stopping bool
	// wake carries one pending state change to the parked controller.
	wake chan struct{}
}

func newDirectSlot(
	ctx context.Context,
	launch func(context.Context, uint64) error,
	index uint64,
	enabled bool,
	onStart func(uint64),
) *directSlot {
	slot := &directSlot{
		ctx:     ctx,
		launch:  launch,
		index:   index,
		onStart: onStart,
		enabled: enabled,
		wake:    make(chan struct{}, 1),
	}
	slot.wait = slot.waitRetry
	return slot
}

// directRetryBase is the first wait before a failed direct launch is started
// again. It is longer than a normal start's slot stagger, so the proxies have
// launched by then.
const directRetryBase = 30 * time.Second

// nextDirectRetry doubles the wait up to loopBackoffMax, and starts over after
// a launch that lasted loopHealthyRun.
func nextDirectRetry(previous, ranFor time.Duration) time.Duration {
	if previous <= 0 || loopHealthyRun <= ranFor {
		return directRetryBase
	}
	return min(2*previous, loopBackoffMax)
}

func (d *directSlot) waitRetry(ctx context.Context, wake <-chan struct{}, delay time.Duration) {
	timer := time.NewTimer(delay)
	defer timer.Stop()
	// the run waits on this slot, so it must notice the others ending
	check := time.NewTicker(time.Second)
	defer check.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-wake:
			return
		case <-timer.C:
			return
		case <-check.C:
			if !d.retryable() {
				return
			}
		}
	}
}

func (d *directSlot) retryable() bool {
	return d.othersServing != nil && d.othersServing()
}

// withDirectSlot returns the run's launch list with the host's own direct slot
// included. Proxies are additional egress, not a replacement for the direct
// path: a run with proxies still serves from this host's address unless the
// operator turned direct off, and the direct slot is the only one that can hold
// the extender role. The nil entry comes first so direct is slot 0 and proxies
// follow in their configured order.
func withDirectSlot(proxies []*connect.ProxySettings, directEnabled bool) []*connect.ProxySettings {
	if !directEnabled && 0 < len(proxies) {
		return proxies
	}
	out := make([]*connect.ProxySettings, 1, len(proxies)+1)
	return append(out, proxies...)
}

// splitDirectLaunch separates the direct slot from a scheduled launch list. The
// scheduler leaves direct last (scheduleProxyLaunch), but the run starts it
// first so the extender has this box to itself for one activation attempt
// (extender_head_start.go), and then starts the proxies in their scheduled
// order. direct is nil when the list has no direct slot.
func splitDirectLaunch(launchSlots []proxyLaunchSlot) (direct *proxyLaunchSlot, proxies []proxyLaunchSlot) {
	proxies = make([]proxyLaunchSlot, 0, len(launchSlots))
	for i := range launchSlots {
		if launchSlots[i].Settings == nil {
			direct = &launchSlots[i]
			continue
		}
		proxies = append(proxies, launchSlots[i])
	}
	return direct, proxies
}

// directSlotIndex returns the direct slot's position in the launch list and
// whether the run has one at all.
func directSlotIndex(providers []*connect.ProxySettings) (uint64, bool) {
	for index, settings := range providers {
		if settings == nil {
			return uint64(index), true
		}
	}
	return 0, false
}

// applyDirectToggle reconciles a run's direct slot with the persisted operator
// toggle, using the same precedence a restart uses (toggle file, then
// DISABLE_DIRECT_IP, then on). It is the one call the control path makes, so the
// CLI's `direct off` reaches the live slot through exactly the state it wrote. A
// nil handle (offline command, profile run, a run with no direct slot) means
// there is nothing to reconcile and the toggle only affects the next start.
func applyDirectToggle(slot *directSlot) bool {
	if slot == nil {
		return false
	}
	return slot.setEnabled(isDirectEnabled())
}

// setEnabled applies the operator's direct state. It reports whether the
// desired state changed, so calling it with the state already in force is a
// no-op: turning direct on twice cannot start two sessions, and turning it off
// twice cannot cancel a launch twice. A stop cancels the live launch but does
// not wait for it here; the controller serialises the launches, so a following
// "on" starts only after the previous launch has unwound.
func (d *directSlot) setEnabled(enabled bool) bool {
	d.mu.Lock()
	if d.enabled == enabled {
		d.mu.Unlock()
		return false
	}
	d.enabled = enabled
	var cancel context.CancelFunc
	if !enabled && d.cancel != nil {
		d.stopping = true
		cancel = d.cancel
	}
	d.mu.Unlock()
	if cancel != nil {
		cancel()
	}
	if enabled {
		select {
		case d.wake <- struct{}{}:
		default:
		}
	}
	return true
}

// running reports whether a direct launch is live right now.
func (d *directSlot) running() bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.cancel != nil
}

// enabledNow reports the current desired state.
func (d *directSlot) enabledNow() bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.enabled
}

// serve is the run's direct-slot controller. It returns when the run's context
// ends, or when a launch that the operator did not stop fails and no other slot
// is at work. While other slots are at work a failed launch is retried.
func (d *directSlot) serve() error {
	var backoff time.Duration
	for {
		if !d.waitEnabled() {
			return nil
		}
		started := time.Now()
		err, operatorStop := d.launchOnce()
		if operatorStop {
			if err != nil && d.ctx.Err() == nil {
				tlog("[direct] native [direct] transport stopped with an error (operator disabled): %v\n", err)
			}
			continue
		}
		if err != nil {
			if d.ctx.Err() != nil || !d.retryable() {
				return err
			}
			backoff = nextDirectRetry(backoff, time.Since(started))
			tlog("[direct] native [direct] transport failed: %v; retrying in %s\n", err, backoff)
			if d.onFailure != nil {
				d.onFailure(d.index, err)
			}
			d.wait(d.ctx, d.wake, backoff)
			if d.ctx.Err() != nil || !d.retryable() {
				return err
			}
			continue
		}
		// The launch ended on its own. If the operator turned the slot off in
		// the meantime, park instead of ending the run: the process has to stay
		// up so a later `direct on` can start it again.
		if !d.enabledNow() {
			continue
		}
		return nil
	}
}

// waitEnabled blocks until the operator state is on. It returns false when the
// run context ends first.
func (d *directSlot) waitEnabled() bool {
	for {
		d.mu.Lock()
		if d.ctx.Err() != nil {
			d.mu.Unlock()
			return false
		}
		if d.enabled {
			// Drop a wake token left by an "on" that landed while a launch was
			// unwinding: this path returns without reading the channel, and the
			// stale token would otherwise cost one redundant loop the next time
			// the slot parks. Correctness never depended on it; the channel
			// state just stays clean.
			select {
			case <-d.wake:
			default:
			}
			d.mu.Unlock()
			return true
		}
		d.mu.Unlock()
		select {
		case <-d.ctx.Done():
			return false
		case <-d.wake:
		}
	}
}

// launchOnce runs one provideWithProxy launch to completion. It reports whether
// the end was an operator stop (which the controller loops over) as well as the
// launch's error, so the caller can tell "turned off" from "broke".
func (d *directSlot) launchOnce() (error, bool) {
	d.mu.Lock()
	if !d.enabled {
		// A stop landed between waitEnabled and here: do not start.
		d.mu.Unlock()
		return nil, true
	}
	launchCtx, cancel := context.WithCancel(d.ctx)
	d.cancel = cancel
	d.stopping = false
	index := d.index
	onStart := d.onStart
	d.mu.Unlock()

	err := func() (err error) {
		// A panic is a failed launch: the cleanup below runs and serve retries.
		defer func() {
			if cause := recover(); cause != nil {
				captureIncidentBundle(incidentTriggerPanic,
					fmt.Sprintf("direct slot %d launch panicked: %v", index, cause), debug.Stack())
				if original, ok := cause.(error); ok {
					err = original
				} else {
					err = errors.New("direct launch panicked")
				}
			}
		}()
		if onStart != nil {
			onStart(index)
		}
		return d.launch(launchCtx, index)
	}()

	d.mu.Lock()
	stopping := d.stopping
	d.cancel = nil
	d.stopping = false
	d.mu.Unlock()
	cancel()
	if stopping {
		tlog("[direct] native [direct] transport stopped (operator disabled)\n")
	}
	return err, stopping
}
