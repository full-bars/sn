// A provider's durable client request binds its actual role, endpoint, key and
// proxy slot. No chain, validator or native-registration authority is inferred.
package miner

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math/rand/v2"
	"os"
	"path/filepath"
	"time"

	"github.com/urfoundation/sn/protocol"
	"github.com/urnetwork/connect"
	"github.com/urnetwork/sdk"

	"github.com/urfoundation/sn/clientauth"
)

// Fault hooks run only after a real attempt or complete authenticated handoff.
// An added failure cannot replace disk custody, API success or identity checks.
type providerRegistrationHooks struct {
	confirmationSleep      func(context.Context, time.Duration) error
	afterAttempt           func(error) error
	additionalAttemptError func(error) error
	afterAuthenticated     func(string, connect.Id, []byte) error
	afterWallet            func(error) error
	afterApiJoined         func()
	// afterCallbacks observes the SDK callbacks of a slot that is now serving.
	afterCallbacks func(uint64, *providerAuthenticationCallbacks)
	// in place of (*sdk.SnFleetDevice).RunWithContext, whose first check is hours away
	runFleetDevice func(context.Context, *sdk.SnFleetDevice, sdk.SnFleetDeviceListener)
	// the slot has started everything it runs
	afterDevice func()
}

// Hooks belong to one explicitly supplied run context, never global state.
type providerRegistrationHooksKey struct{}

// Exact direct/proxy identity excludes credentials and map iteration order.
// An address shared by several configured proxies is keyed by the full
// 3.23-fix identity (address + user), so distinct usernames at one host:port
// stay distinct slots instead of collapsing onto one.
func providerRegistrationSlot(identities providerSlotIdentities, settings *connect.ProxySettings) string {
	if settings == nil {
		return "direct"
	}
	sum := identities.hash(settings)
	return "proxy-sha256:" + hex.EncodeToString(sum[:])
}

// A capture launch must present the client identity its original profile
// recorded for each slot. The profile only compares that identity when the
// device is built (provider_work_capture.go apply), which is after the
// registration path would have registered a replacement and written it over
// the slot's credential, so the decision is made here instead: nil when no
// capture profile is active, and otherwise the refusal this slot's
// registration attempt must not get past.
func captureLaunchIdentityRefusal(work *ProviderWorkCaptureProfile, contract *ProviderContractCaptureProfile, slot string) error {
	if work == nil && contract == nil {
		return nil
	}
	if clientId, ok := captureLaunchClientId(work, contract, slot); ok {
		return fmt.Errorf("capture launch slot %q must present its retained client identity %s; registering a replacement is refused", slot, clientId)
	}
	return fmt.Errorf("capture launch has no recorded client identity for slot %q; registering a replacement is refused", slot)
}

// The work profile owns the roster and the contract profile mirrors its
// identities, so the work profile is asked first.
func captureLaunchClientId(work *ProviderWorkCaptureProfile, contract *ProviderContractCaptureProfile, slot string) (connect.Id, bool) {
	if work != nil {
		for _, provider := range work.Providers {
			if provider.Slot == slot {
				return connect.Id(provider.ClientId), true
			}
		}
	}
	if contract != nil {
		for _, provider := range contract.Providers {
			if provider.Slot == slot {
				return connect.Id(provider.ClientId), true
			}
		}
	}
	return connect.Id{}, false
}

// The identity this attempt must present, or nil for an ordinary launch whose
// creation decision is the only gate. A capture launch with no recorded
// identity for the slot still supplies the requirement: it may not create a
// client, but there is no identity to name in a refusal.
func captureLaunchRetainedIdentity(work *ProviderWorkCaptureProfile, contract *ProviderContractCaptureProfile, slot string) *clientauth.RetainedClientIdentity {
	if work == nil && contract == nil {
		return nil
	}
	retained := &clientauth.RetainedClientIdentity{}
	if clientId, ok := captureLaunchClientId(work, contract, slot); ok {
		retained.ClientId = clientId
	}
	return retained
}

// Creation authority for one provider slot. A capture launch withholds it
// whatever the operator flag and the automatic import decided: the identity it
// must present is the one the profile recorded, so a mint here would be a
// replacement.
func providerSlotCreatePermitted(allowClientRegistration bool, legacyImportMint bool, captureRefusal error) bool {
	return captureRefusal == nil && (allowClientRegistration || legacyImportMint)
}

// legacySavedSlots returns the identity saved by 3.23-fix in stateDir for a
// slot. A store that cannot be read counts every slot as saved, with no entry.
func legacySavedSlots(stateDir string) func(storeKey string) (json.RawMessage, bool) {
	all := func(string) (json.RawMessage, bool) { return nil, true }
	raw, err := os.ReadFile(filepath.Join(stateDir, legacyClientJwtStoreName))
	if errors.Is(err, os.ErrNotExist) {
		return func(string) (json.RawMessage, bool) { return nil, false }
	}
	var store map[string]json.RawMessage
	if err != nil || json.Unmarshal(raw, &store) != nil {
		return all
	}
	return func(storeKey string) (json.RawMessage, bool) {
		entry, saved := store[storeKey]
		return entry, saved
	}
}

// capProviderSlots cuts a launch list to limit entries, keeping its order. The
// direct (nil) slot and curated proxies are kept first, so URL-sourced entries
// are the ones left out.
func capProviderSlots(providers []*connect.ProxySettings, sourceOf map[string]string, limit int) ([]*connect.ProxySettings, int) {
	dropped := len(providers) - limit
	if dropped <= 0 {
		return providers, 0
	}
	first := func(settings *connect.ProxySettings) bool {
		return settings == nil || warmupIsCurated(sourceOf[settings.Key()])
	}
	firstRoom := 0
	for _, settings := range providers {
		if first(settings) {
			firstRoom++
		}
	}
	firstRoom = min(firstRoom, limit)
	otherRoom := limit - firstRoom
	kept := make([]*connect.ProxySettings, 0, limit)
	for _, settings := range providers {
		room := &otherRoom
		if first(settings) {
			room = &firstRoom
		}
		if 0 < *room {
			kept = append(kept, settings)
			*room--
		}
	}
	return kept, dropped
}

// limitProviderSlots cuts the launch list and resolves its slot identities. The
// identities come from the whole list: an address shared by two accounts stays
// shared when the cut drops one, so the kept slot reads the same credential file.
func limitProviderSlots(providers []*connect.ProxySettings, sourceOf map[string]string, limit int) ([]*connect.ProxySettings, providerSlotIdentities, int) {
	kept, dropped := capProviderSlots(providers, sourceOf, limit)
	return kept, newProviderSlotIdentities(providers), dropped
}

// Full slot and legacy credential-path uniqueness both precede all workers.
// A truncated filename collision is a refusal, never a shared client identity.
func validateProviderRegistrationSlots(providers []*connect.ProxySettings) error {
	if len(providers) > protocol.MaxProviderProgressMembers {
		return errors.New("provider registration exceeds its 4096 member bound")
	}
	identities := newProviderSlotIdentities(providers)
	slotKVs, pathKVs := map[string]bool{}, map[string]bool{}
	for _, settings := range providers {
		slot := providerRegistrationSlot(identities, settings)
		path, err := providerClientJwtPath(identities, settings)
		if err != nil {
			return err
		}
		if slotKVs[slot] || pathKVs[path] {
			return errors.New("provider registration slots or credential paths overlap")
		}
		slotKVs[slot], pathKVs[path] = true, true
	}
	return nil
}

// Only the versioned route's typed availability leaves may replay. Completed
// refusals, malformed replies and local custody faults cannot become retries.
func providerRegistrationRetryable(err error, depth int) bool {
	budget := &minerReadCauseBudget{remaining: minerReadCauseMaximumNodes}
	return providerRegistrationRetryCause(err, depth, budget)
}

// One shared work budget covers every branch. Typed availability remains the
// route owner's verdict; no foreign Is/As or nil receiver can supply one.
func providerRegistrationRetryCause(err error, depth int, budget *minerReadCauseBudget) bool {
	if !budget.admit(err, depth) {
		return false
	}
	switch err.(type) {
	case *os.PathError, *os.LinkError:
		return false
	case *sdk.NetworkClientRegistrationUnavailableError, *clientauth.RegistrationRefreshUnavailableError:
		return true
	}
	if joined, ok := err.(interface{ Unwrap() []error }); ok {
		causes := joined.Unwrap()
		if len(causes) == 0 || len(causes) > 32 || len(causes) > budget.remaining {
			return false
		}
		for _, cause := range causes {
			if !providerRegistrationRetryCause(cause, depth+1, budget) {
				return false
			}
		}
		return true
	}
	if wrapped, ok := err.(interface{ Unwrap() error }); ok {
		return providerRegistrationRetryCause(wrapped.Unwrap(), depth+1, budget)
	}
	return false
}

// A registration the server refused for its network sign-in (a 401 on the
// request that carried the token) needs a new sign-in, not custody recovery.
// A refusal for the network's client allowance is neither: the platform said
// no to a new client, and the slot's own custody is untouched. An unknown
// fallback allocation is the network holding a client this slot cannot name,
// which needs the operator's check, not a key recovery.
func providerAuthenticationRecoveryEvent(err error) providerDiagnosticEvent {
	if clientauth.IsNetworkCredentialRejected(err) {
		return providerNetworkSignInRejected
	}
	if clientauth.IsClientLimitRefused(err) {
		return providerClientLimitRefused
	}
	if clientauth.IsClientAllocationUnresolved(err) {
		return providerClientAllocationUnresolved
	}
	return providerStartupRecoveryRequired
}

// Each attempt is finite. Later attempts replay the same durably retained
// operation and never fall back to the legacy allocating endpoint. A non-nil
// retained identity is the capture launch's required client: an operation that
// has not bound one is refused rather than submitted as an allocation. The
// waits of retrySettings follow an availability failure; nil uses the defaults.
func authenticateProvider(ctx context.Context, api *sdk.Api, networkPath, clientPath string, keyOwner *clientauth.ProviderClientKeyOwner, slot string, allowCreate bool, retrySettings *providerRegistrationRetrySettings, retained *clientauth.RetainedClientIdentity, output *providerDiagnostics, index uint64, observe clientauth.IdentityObserver) (string, connect.Id, error) {
	return authenticateProviderWith(ctx, api, networkPath, clientPath, keyOwner, slot, allowCreate, retrySettings, retained, false, output, index, observe)
}

// reproveRevokedStoredProof attempts an immediate re-proof of the existing identity
// without requiring allowCreate permission to allocate a new client.
func reproveRevokedStoredProof(ctx context.Context, api *sdk.Api, networkPath, clientPath string, keyOwner *clientauth.ProviderClientKeyOwner, slot string, retained *clientauth.RetainedClientIdentity, output *providerDiagnostics, index uint64, observe clientauth.IdentityObserver) (string, connect.Id, error) {
	return authenticateProvider(ctx, api, networkPath, clientPath, keyOwner, slot, false, nil, retained, output, index, observe)
}

// authenticateProviderFresh registers a new client for one slot. It is the
// URNETWORK_HOT_RESTART=0 mint: clientauth.RegisterFreshClientJwt never reads
// or refreshes the retained per-slot credential, so every start produces a
// new client_id (the v33 off contract). The attempt loop, retry
// classification and diagnostics are shared with the retained-custody path;
// only the registration entry differs.
func authenticateProviderFresh(ctx context.Context, api *sdk.Api, networkPath, clientPath string, keyOwner *clientauth.ProviderClientKeyOwner, slot string, allowCreate bool, retrySettings *providerRegistrationRetrySettings, output *providerDiagnostics, index uint64) (string, connect.Id, error) {
	return authenticateProviderWith(ctx, api, networkPath, clientPath, keyOwner, slot, allowCreate, retrySettings, nil, true, output, index, nil)
}

// authenticateProviderReplacement registers a new client for a slot whose
// client the platform rejected. It runs under the identity recovery budget
// (identity_recovery.go), so it makes one request and keeps the shared retry
// and diagnostics of the other mints.
func authenticateProviderReplacement(ctx context.Context, api *sdk.Api, networkPath, clientPath string, keyOwner *clientauth.ProviderClientKeyOwner, slot string, check clientauth.ReplacementCheck, retrySettings *providerRegistrationRetrySettings, output *providerDiagnostics, index uint64) (string, connect.Id, error) {
	hooks, _ := ctx.Value(providerRegistrationHooksKey{}).(providerRegistrationHooks)
	authenticated := func(token string, id connect.Id) error {
		if hooks.afterAuthenticated == nil {
			return nil
		}
		return hooks.afterAuthenticated(token, id, keyOwner.Seed())
	}
	return providerRegistrationAttempts(ctx, retrySettings, authenticated, output, index, func(registerCtx context.Context) (string, connect.Id, error) {
		return keyOwner.ReplaceRejectedClientJwt(registerCtx, api, networkPath, clientPath, slot, check)
	}, 1)
}

// One attempt loop serves both mints. The retained-custody path owns its
// durable replay on a typed availability failure; the fresh path does not
// yield those, so a lost fresh reply is left to the caller's backoff instead
// of being replayed into a second client.
func authenticateProviderWith(ctx context.Context, api *sdk.Api, networkPath, clientPath string, keyOwner *clientauth.ProviderClientKeyOwner, slot string, allowCreate bool, retrySettings *providerRegistrationRetrySettings, retained *clientauth.RetainedClientIdentity, freshIdentity bool, output *providerDiagnostics, index uint64, observe clientauth.IdentityObserver) (string, connect.Id, error) {
	hooks, _ := ctx.Value(providerRegistrationHooksKey{}).(providerRegistrationHooks)
	authenticated := func(token string, id connect.Id) error {
		if hooks.afterAuthenticated == nil {
			return nil
		}
		return hooks.afterAuthenticated(token, id, keyOwner.Seed())
	}
	register := func(registerCtx context.Context) (string, connect.Id, error) {
		if freshIdentity {
			// A fresh start mints by contract and keeps no retained identity to
			// decide about, so it reports no outcome: the reused/new pair on the
			// tally already says every slot was new.
			return keyOwner.RegisterFreshClientJwt(registerCtx, api, networkPath, clientPath, slot, allowCreate)
		}
		return keyOwner.LoadOrRegisterClientJwtObserved(registerCtx, api, networkPath, clientPath, slot, allowCreate, retained, observe)
	}
	return retryProviderRegistration(ctx, retrySettings, authenticated, output, index, register)
}

// retryProviderRegistration runs register until it succeeds, is refused, or ctx
// ends. An availability failure is retried without a limit, so the sign-in slot
// ctx carries (withProxyAdmissionHold) is held for the attempts only and given
// back for the waits between them: a proxy that stays dead must not keep one.
func retryProviderRegistration(ctx context.Context, retrySettings *providerRegistrationRetrySettings, authenticated func(string, connect.Id) error, output *providerDiagnostics, index uint64, register func(context.Context) (string, connect.Id, error)) (string, connect.Id, error) {
	return providerRegistrationAttempts(ctx, retrySettings, authenticated, output, index, register, 0)
}

// providerRegistrationAttempts is retryProviderRegistration with an optional
// cap. A positive maxAttempts stops after that many requests so one recovery
// turn cannot satisfy its budget with several replacement requests.
func providerRegistrationAttempts(ctx context.Context, retrySettings *providerRegistrationRetrySettings, authenticated func(string, connect.Id) error, output *providerDiagnostics, index uint64, register func(context.Context) (string, connect.Id, error), maxAttempts int) (string, connect.Id, error) {
	hooks, _ := ctx.Value(providerRegistrationHooksKey{}).(providerRegistrationHooks)
	hold := proxyAdmissionHoldFrom(ctx)
	if retrySettings == nil {
		retrySettings = defaultProviderRegistrationRetrySettings()
	}
	attempts, failures := 0, 0
	for {
		attempt, cancel := context.WithTimeout(ctx, 300*time.Second)
		token, id, err := register(attempt)
		cancel()
		attempts++
		if hooks.afterAttempt != nil {
			if hookErr := hooks.afterAttempt(err); hookErr != nil {
				return "", connect.Id{}, errors.Join(err, hookErr)
			}
		}
		// The reply's own wait belongs to the attempt, so it is read before a
		// cause joined for evidence can wrap it: the joined graph is walked
		// once, by the classification below.
		retryAfter := providerRegistrationRetryAfter(err)
		if err != nil && hooks.additionalAttemptError != nil {
			err = errors.Join(err, hooks.additionalAttemptError(err))
		}
		if err == nil {
			if authenticated != nil {
				if err := authenticated(token, id); err != nil {
					return "", connect.Id{}, err
				}
			}
			return token, id, nil
		}
		if ctx.Err() != nil {
			return "", connect.Id{}, errors.Join(err, ctx.Err())
		}
		if !providerRegistrationRetryable(err, 0) {
			if isHttpRequestAttemptsExhausted(err) {
				return "", connect.Id{}, fmt.Errorf("provider api unreachable: %w", err)
			}
			return "", connect.Id{}, fmt.Errorf("provider client identity requires recovery: %w", err)
		}
		failures += 1
		if 0 < maxAttempts && maxAttempts <= attempts {
			return "", connect.Id{}, err
		}
		wait := providerRegistrationRetryWait(retrySettings, failures, rand.Int64N, retryAfter)
		output.observe(providerAuthenticationWait, index, true, err, wait, nil)
		hold.release()
		select {
		case <-ctx.Done():
			return "", connect.Id{}, errors.Join(err, ctx.Err())
		case <-time.After(wait):
		}
		if admitErr := hold.reacquire(ctx, failures); admitErr != nil {
			return "", connect.Id{}, errors.Join(err, admitErr)
		}
	}
}

// The waits between a provider's registration attempts after an availability
// failure (providerRegistrationRetryable). They double from BaseDelay up to
// MaxDelay with equal jitter, half fixed and half drawn at random, so slots
// that fail together spread apart and back off rather than each asking again
// every second; a fleet of tens of thousands of slots refused together kept
// the api's rate limit answering thousands of 429s a second.
type providerRegistrationRetrySettings struct {
	// the first wait, before jitter
	BaseDelay time.Duration
	// the longest wait, before jitter
	MaxDelay time.Duration
}

// A second to start, as before, doubling to five minutes.
func defaultProviderRegistrationRetrySettings() *providerRegistrationRetrySettings {
	return &providerRegistrationRetrySettings{
		BaseDelay: time.Second,
		MaxDelay:  5 * time.Minute,
	}
}

// The wait after the failures-th availability failure in a row: the doubled
// delay, in [delay/2, delay) by draw, which returns a value in [0, n). The
// reply's own wait, providerRegistrationRetryAfter, is a floor on it, held to
// an hour as the sdk's request seam holds it: once the server named when it
// admits the credential again, asking inside that hold only spends the
// credential's rate.
func providerRegistrationRetryWait(settings *providerRegistrationRetrySettings, failures int, draw func(n int64) int64, retryAfter time.Duration) time.Duration {
	delay := max(settings.BaseDelay, 1)
	for doubled := 1; doubled < failures && delay < settings.MaxDelay; doubled += 1 {
		delay *= 2
	}
	// a zero or inverted setting still waits a nanosecond rather than
	// spinning, which is the failure this backoff exists to stop
	delay = max(min(delay, max(settings.MaxDelay, settings.BaseDelay)), time.Nanosecond)
	wait := delay - delay/2
	if spread := delay / 2; 0 < spread {
		wait += time.Duration(draw(int64(spread)))
	}
	// a zero or negative reply wait names none
	if 0 < retryAfter && wait < retryAfter {
		wait = retryAfter
	}
	return wait
}

// The longest Retry-After taken as asked, the cap the sdk's request seam uses.
// An api route's daily quota asks for more, and a slot that asks again after
// an hour learns the rest of the wait.
const providerRegistrationRetryAfterMax = time.Hour

// The wait the failure named, held to providerRegistrationRetryAfterMax; zero
// when it named none. The connect pin now carries HttpStatusError.RetryAfter
// (net_http_rate_limit.go), which is the floor this backoff was waiting for.
// A request refused behind an active hold carries HttpRateLimitedError, whose
// RetryAfter is the time left in the hold and whose Unwrap returns the
// original reply, so the hold wins: a slot that registers mid-hold waits the
// rest of the hold instead of a second full one. The walk is bounded and
// reads no foreign Is or As, like the retry classification's, so a cause
// graph can neither grant a wait nor be walked without a limit.
func providerRegistrationRetryAfter(err error) time.Duration {
	budget := &minerReadCauseBudget{remaining: minerReadCauseMaximumNodes}
	read := &providerRegistrationRetryAfterRead{}
	providerRegistrationRetryAfterCause(err, 0, budget, read)
	return read.wait()
}

// The first wait a failure named for each of the two replies that name one.
// They are kept apart because the hold is the more precise: it is the time
// left in the server's wait, where the reply it unwraps to asked for the
// whole of it.
type providerRegistrationRetryAfterRead struct {
	held       time.Duration
	hasHeld    bool
	replied    time.Duration
	hasReplied bool
}

// The hold when the chain named one, otherwise the reply's own value.
func (self *providerRegistrationRetryAfterRead) wait() time.Duration {
	wait := self.replied
	if self.hasHeld {
		wait = self.held
	}
	return min(max(wait, 0), providerRegistrationRetryAfterMax)
}

// One shared work budget bounds every branch, as the retry classification's.
// A nil or typed nil cause is not read.
func providerRegistrationRetryAfterCause(err error, depth int, budget *minerReadCauseBudget, read *providerRegistrationRetryAfterRead) {
	if !budget.admit(err, depth) {
		return
	}
	switch cause := err.(type) {
	case *connect.HttpRateLimitedError:
		if !read.hasHeld {
			read.held, read.hasHeld = cause.RetryAfter, true
		}
	case *connect.HttpStatusError:
		if !read.hasReplied {
			read.replied, read.hasReplied = cause.RetryAfter, true
		}
	}
	if joined, ok := err.(interface{ Unwrap() []error }); ok {
		causes := joined.Unwrap()
		if len(causes) == 0 || len(causes) > 32 || len(causes) > budget.remaining {
			return
		}
		for _, cause := range causes {
			providerRegistrationRetryAfterCause(cause, depth+1, budget, read)
		}
		return
	}
	if wrapped, ok := err.(interface{ Unwrap() error }); ok {
		providerRegistrationRetryAfterCause(wrapped.Unwrap(), depth+1, budget, read)
	}
}

// Refresh identity is checked before the existing persistence callback. A
// malformed completed refresh can cancel only its captured current API owner.
type providerBoundRefresh struct {
	original  string
	callbacks *providerAuthenticationCallbacks
}

// Stable principal, roles and client/device identity survive token renewal.
func (self *providerBoundRefresh) JwtRefreshed(token string) {
	if err := clientauth.ValidateRefreshedClientJwt(self.original, token); err != nil {
		self.callbacks.retainFailure(err)
		self.callbacks.restart.Store(true)
		self.callbacks.cancel()
		self.callbacks.diagnostics.observe(providerAuthenticationRejected, self.callbacks.provider, true, err, 0, nil)
		return
	}
	self.callbacks.JwtRefreshed(token)
}

// The SDK generation check occurs at the cancellation boundary, including an
// equal-byte replacement login. No new credential or revocation is invented.
func (self *providerBoundRefresh) ClientRefreshInvalid(notice *sdk.ClientRefreshIntegrityNotice) {
	if notice.CloseApiIfCurrent() {
		err := errors.New("provider client refresh requires identity recovery")
		self.callbacks.retainFailure(err)
		self.callbacks.cancel()
		self.callbacks.diagnostics.observe(providerAuthenticationRejected, self.callbacks.provider, true, err, 0, nil)
	}
}
