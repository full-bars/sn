package miner

import (
	"context"
	"errors"
	"sync"
	"time"
)

// proxyRetrier re-runs a reload after a slot's worker failed to start. Each key
// gets a few attempts, spaced one second further apart each time, and every
// attempt runs on the context of the run that scheduled it: a retry must not
// bring a slot up after its supervisor has given up. A successful sign-in
// restores the key's allowance only if the slot then serves for at least
// proxyRetryMinServeTime, so the allowance is per outage rather than per life
// of the process while a slot that signs in and keeps dying shortly after stays
// bounded.
type proxyRetrier struct {
	ctx    context.Context
	join   *slotJoin
	reload func(context.Context) error
	// wait is how long to hold off before attempt number attempt.
	wait func(attempt int) time.Duration
	// now is the clock reset and retry compare (tests override it).
	now func() time.Time

	mu       sync.Mutex
	attempts map[string]int
	// signedIn records when each key last signed in, until its worker exits
	// or fails and retry consumes it.
	signedIn map[string]time.Time
}

const proxyRetryMaxAttempts = 3

// proxyRetryMinServeTime is how long a slot must stay signed in before a later
// failure counts as a fresh outage. A slot that signs in and dies sooner is
// still the same failed launch, and resetting there would loop the pool reload
// without limit.
const proxyRetryMinServeTime = time.Minute

func newProxyRetrier(ctx context.Context, join *slotJoin, reload func(context.Context) error) *proxyRetrier {
	return &proxyRetrier{
		ctx:      ctx,
		join:     join,
		reload:   reload,
		wait:     func(attempt int) time.Duration { return time.Duration(attempt) * time.Second },
		now:      time.Now,
		attempts: map[string]int{},
		signedIn: map[string]time.Time{},
	}
}

func (p *proxyRetrier) retry(key string) {
	p.mu.Lock()
	if signedInAt, ok := p.signedIn[key]; ok {
		// One sign-in can forgive the count once, at the exit of the worker
		// that signed in. Whether it does depends on how long it served.
		delete(p.signedIn, key)
		if proxyRetryMinServeTime <= p.now().Sub(signedInAt) {
			delete(p.attempts, key)
		}
	}
	p.attempts[key]++
	attempt := p.attempts[key]
	p.mu.Unlock()
	if attempt > proxyRetryMaxAttempts {
		tlog("[proxy][retry] stopped retrying %s after three attempts\n", proxyKeyDisplay(key))
		return
	}
	p.schedule(key, attempt)
}

// canRetry reports whether a failure of key now would schedule another launch.
func (p *proxyRetrier) canRetry(key string) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.attempts[key] < proxyRetryMaxAttempts
}

// reset records that the slot signed in. The failed-launch allowance is
// restored by retry only once the slot has served for at least
// proxyRetryMinServeTime, so a slot that signs in and fails moments later
// cannot reload the whole pool forever.
func (p *proxyRetrier) reset(key string) {
	p.mu.Lock()
	if p.signedIn == nil {
		p.signedIn = map[string]time.Time{}
	}
	p.signedIn[key] = p.now()
	p.mu.Unlock()
}

func (p *proxyRetrier) schedule(key string, attempt int) {
	// The retry counts as a running worker, so the run cannot end between the
	// failure and the retry. The failing worker is still registered when this
	// runs, so the count never touches zero in between.
	if !p.join.add() {
		return
	}
	// Recompute desired state and eligibility before restarting anything.
	go func() {
		defer p.join.done()
		lockTries := 0
		for {
			delay := p.wait(attempt)
			if 0 < lockTries {
				delay = p.lockDelay(lockTries)
			}
			timer := time.NewTimer(delay)
			select {
			case <-p.ctx.Done():
				timer.Stop()
				return
			case <-timer.C:
			}
			err := p.reload(p.ctx)
			if err == nil {
				return
			}
			if p.ctx.Err() != nil {
				return
			}
			if errors.Is(err, errProxyLockHeld) {
				// Another process holds the proxy lock right now. That is not
				// a failed launch, and the lock clears on its own, so retrying
				// must not spend one of the three attempts. The wait still
				// grows to a cap so a lock held for up to an hour is not
				// polled every few seconds with a log line each time.
				lockTries++
				delay := p.lockDelay(lockTries)
				tlog("[proxy][retry] reload for %s waited on a held proxy lock; trying again in %s\n", proxyKeyDisplay(key), delay)
				continue
			}
			if reloadRefusalOnly(err) {
				// Permanent refusals of other entries (such as a second
				// identity at an already-served address) are logged once by
				// the reloader until the proxy list changes and must not
				// count as this slot failing or re-trigger the reload loop.
				return
			}
			if nonRefusal := reloadNonRefusalError(err); nonRefusal != nil {
				err = nonRefusal
			}
			tlog("[proxy][retry] reload for %s failed: %v\n", proxyKeyDisplay(key), err)
			// A failed reload applied nothing, so nothing else will bring the
			// slot back: try again until the attempts run out.
			p.retry(key)
			return
		}
	}()
}

// proxyRetryLockMaxDelay caps the wait before retrying a reload that lost the
// proxy lock to another process.
const proxyRetryLockMaxDelay = time.Minute

// lockDelay is the wait before try number try of a held-lock retry: the base
// retry spacing doubled per try, capped at proxyRetryLockMaxDelay.
func (p *proxyRetrier) lockDelay(try int) time.Duration {
	delay := p.wait(1)
	if delay <= 0 {
		return 0
	}
	for i := 1; i < try; i++ {
		if proxyRetryLockMaxDelay/2 <= delay {
			return proxyRetryLockMaxDelay
		}
		delay *= 2
	}
	if proxyRetryLockMaxDelay < delay {
		return proxyRetryLockMaxDelay
	}
	return delay
}
