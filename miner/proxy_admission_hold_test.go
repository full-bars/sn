package miner

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/urnetwork/connect"

	"github.com/urfoundation/sn/clientauth"
)

// requireAdmits fails when gate cannot admit one more waiter: with every
// in-flight slot held the dispatcher never releases it.
func requireAdmits(t *testing.T, gate *proxyAdmissionGate, what string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	release, err := gate.Admit(ctx, 0)
	if err != nil {
		t.Fatalf("%s: a healthy slot could not sign in: %v", what, err)
	}
	release()
}

// Proxies that cannot reach the api wait minutes between their registration
// attempts. That wait must not keep a sign-in slot: as many dead proxies as
// there are slots would otherwise block every other sign-in in the process.
func TestRegistrationRetryWaitReleasesTheAdmissionSlot(t *testing.T) {
	gate := newProxyAdmissionGate(newAuthRateLimiter(1000, 1000, 1000))
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	attempted := make(chan struct{}, proxyAdmissionMaxConcurrency)
	returned := make(chan error, proxyAdmissionMaxConcurrency)
	settings := &providerRegistrationRetrySettings{BaseDelay: time.Hour, MaxDelay: time.Hour}
	for range proxyAdmissionMaxConcurrency {
		hold, err := admitProviderSignIn(ctx, gate, 0)
		if err != nil {
			t.Fatal(err)
		}
		go func() {
			defer hold.release()
			_, _, err := retryProviderRegistration(withProxyAdmissionHold(ctx, hold), settings, nil, nil, 0, func(context.Context) (string, connect.Id, error) {
				attempted <- struct{}{}
				return "", connect.Id{}, &clientauth.RegistrationRefreshUnavailableError{}
			})
			returned <- err
		}()
	}
	for range proxyAdmissionMaxConcurrency {
		<-attempted
	}
	requireAdmits(t, gate, "every dead proxy is waiting for its next attempt")

	cancel()
	for range proxyAdmissionMaxConcurrency {
		if err := <-returned; !errors.Is(err, context.Canceled) {
			t.Fatalf("a cancelled wait returned %v", err)
		}
	}
	requireAdmits(t, gate, "after the dead proxies were removed")
	if n := gate.inAdmit.Load(); n != 0 {
		t.Fatalf("%d sign-ins still counted after every one ended", n)
	}
}

// The next attempt is a real api call, so it runs with a slot again.
func TestRegistrationRetryAttemptsHoldAnAdmissionSlot(t *testing.T) {
	gate := newProxyAdmissionGate(newAuthRateLimiter(1000, 1000, 1000))
	hold, err := admitProviderSignIn(t.Context(), gate, 0)
	if err != nil {
		t.Fatal(err)
	}
	attempts := 0
	settings := &providerRegistrationRetrySettings{BaseDelay: time.Nanosecond, MaxDelay: time.Nanosecond}
	_, _, err = retryProviderRegistration(withProxyAdmissionHold(t.Context(), hold), settings, nil, nil, 0, func(context.Context) (string, connect.Id, error) {
		attempts++
		if !hold.held() {
			t.Errorf("attempt %d ran without a sign-in slot", attempts)
		}
		if attempts < 4 {
			return "", connect.Id{}, &clientauth.RegistrationRefreshUnavailableError{}
		}
		return "token", connect.Id{}, nil
	})
	if err != nil || attempts != 4 {
		t.Fatalf("attempts = %d, err = %v", attempts, err)
	}
	// Releasing twice must not give back a slot another sign-in holds.
	hold.release()
	hold.release()
	if hold.held() || gate.inAdmit.Load() != 0 {
		t.Fatalf("held = %v, in flight = %d after release", hold.held(), gate.inAdmit.Load())
	}
}

// A renewal that got no verdict also waits between its attempts.
func TestRenewalRetryWaitReleasesTheAdmissionSlot(t *testing.T) {
	gate := newProxyAdmissionGate(newAuthRateLimiter(1000, 1000, 1000))
	hold, err := admitProviderSignIn(t.Context(), gate, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer hold.release()

	previousDelay, previousRenew := clientJWTRenewRetryDelay, renewClientJWTFn
	defer func() { clientJWTRenewRetryDelay, renewClientJWTFn = previousDelay, previousRenew }()
	clientJWTRenewRetryDelay = time.Hour
	attempted := make(chan struct{}, 1)
	renewClientJWTFn = func(context.Context, string, string, connect.Id, string, *connect.ClientStrategy) (string, error) {
		attempted <- struct{}{}
		return "", &renewalTransientError{errors.New("synthetic outage")}
	}

	ctx, cancel := context.WithCancel(withProxyAdmissionHold(t.Context(), hold))
	done := make(chan struct{})
	go func() {
		defer close(done)
		entry := clientJWTEntry{ClientID: connect.NewId().String()}
		_, _, _, _ = renewStoredClientJWT(ctx, clientJWTProvideConfig{}, "198.51.100.90:443", entry, "network", "test", "")
	}()
	<-attempted
	for deadline := time.Now().Add(5 * time.Second); hold.held(); time.Sleep(time.Millisecond) {
		if time.Now().After(deadline) {
			t.Error("the renewal kept its sign-in slot while it waited")
			break
		}
	}
	cancel()
	<-done
}
