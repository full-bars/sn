// A client identity the platform rejected or removed stops its own slot only.
// The slot then gets a new identity without a restart. Replacement is paced for
// the whole account, because thousands of identities can be rejected together:
// one new client at most every 5 seconds per state directory, one per slot per
// day, and none while the platform holds the account.
package miner

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math/rand/v2"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	gojwt "github.com/golang-jwt/jwt/v5"

	"github.com/urnetwork/connect"

	"github.com/urfoundation/sn/clientauth"
)

const (
	identityRecoveryControlKey = "identity_self_heal"
	identityRecoveryEnv        = "URNETWORK_IDENTITY_SELF_HEAL"
	identityRecoveryFileName   = "identity_recovery.json"

	// Replacement pacing per account and state directory.
	recoverySpacing           = 5 * time.Second
	recoverySpacingJitter     = time.Second
	recoverySlotCooldown      = 24 * time.Hour
	recoveryRefusalHold       = 5 * time.Minute
	recoveryRefusalMax        = time.Hour
	recoveryLostFirst         = time.Hour
	recoveryRecheckAfter      = 10 * time.Minute
	identityConfirmationDelay = 60 * time.Second
	identityConfJitter        = 30 * time.Second
)

// errProviderSlotRestart ends one launch of a slot that can start again.
var (
	errProviderSlotRestart = errors.New("the provider slot stopped and can start again")
	errClientMissing       = errors.New("requested client does not exist")
	errIdentityLimit       = errors.New("client limit exceeded")
	errRecoveryUnchanged   = errors.New("recovery budget unchanged")
)

var (
	recoveryConfirmed atomic.Uint64
	recoveryDeferred  atomic.Uint64
	recoveryAttempted atomic.Uint64
	recoveryReplaced  atomic.Uint64
	recoveryRejected  atomic.Uint64
)

func identityRecoveryStatus() map[string]uint64 {
	return map[string]uint64{
		"confirmed": recoveryConfirmed.Load(),
		"deferred":  recoveryDeferred.Load(),
		"attempted": recoveryAttempted.Load(),
		"replaced":  recoveryReplaced.Load(),
		"rejected":  recoveryRejected.Load(),
	}
}

// identityCurrent reports whether a launch may still act for key.
func identityCurrent(ctx context.Context, key string) bool {
	if ctx.Err() != nil {
		return false
	}
	return key != directProxyKey || isDirectEnabled()
}

// recoveryAccountNetwork validates the account token alone. A damaged saved
// entry has no usable client token, so its replacement can be authorized by
// the account token and the durable entry it replaces.
func recoveryAccountNetwork(account string, now time.Time) string {
	claims := gojwt.MapClaims{}
	if _, _, err := gojwt.NewParser().ParseUnverified(account, claims); err != nil {
		return ""
	}
	network, _ := claims["network_id"].(string)
	if netID, err := connect.ParseId(network); err != nil || netID == (connect.Id{}) || claims["client_id"] != nil {
		return ""
	}
	if exp := parseJWTExpiryTime(account); exp == nil || !exp.After(now) {
		return ""
	}
	return network
}

// A client bearer can receive the same missing-row response for an active
// sibling. Only an account bearer for this slot's network can establish loss.
func recoveryNetwork(account, token string, id connect.Id, now time.Time) string {
	network := recoveryAccountNetwork(account, now)
	if network == "" || id == (connect.Id{}) || accountNetworkId(token) != network || jwtClientId(token) != id.String() {
		return ""
	}
	return network
}

func renewalRejection(r *connect.AuthNetworkClientResult) error {
	if r.Error.ClientLimitExceeded {
		return errIdentityLimit
	}
	if r.ByClientJwt == "" && r.Error.Message == "Client does not exist." {
		return errClientMissing
	}
	return errors.New("auth-client renewal refused")
}

func validateRenewedLogin(token string, id connect.Id, network string, now time.Time) error {
	exp := parseJWTExpiryTime(token)
	actual := accountNetworkId(token)
	if jwtClientId(token) != id.String() || exp == nil || !exp.After(now) || (actual != "" && network != "" && actual != network) {
		return errors.New("renewal returned an invalid client login")
	}
	return nil
}

// recoveryRefusal reports whether err is a clear create refusal (client limit,
// 409 or 429) and any Retry-After it asked for. Other HTTP errors, including a
// 503 with Retry-After, are not refusals.
func recoveryRefusal(err error) (time.Duration, bool) {
	if err == nil {
		return 0, false
	}
	if errors.Is(err, errIdentityLimit) || clientauth.IsClientLimitRefused(err) {
		return 0, true
	}
	var refused *clientauth.RegistrationRefusedError
	if errors.As(err, &refused) && refused.Code == "client_limit" {
		return 0, true
	}
	var limited *connect.HttpRateLimitedError
	if errors.As(err, &limited) {
		return limited.RetryAfter, true
	}
	var status *connect.HttpStatusError
	if errors.As(err, &status) && (status.StatusCode == 409 || status.StatusCode == 429) {
		return status.RetryAfter, true
	}
	return 0, false
}

// renewalRefusal reports the refusal hold an ordinary same-ID renewal may set.
// Only a 429 does; other renewal answers must not hold replacement slots.
func renewalRefusal(err error) (time.Duration, bool) {
	var status *connect.HttpStatusError
	if errors.As(err, &status) && status.StatusCode == 429 {
		return status.RetryAfter, true
	}
	return 0, false
}

type identityRecovery struct {
	// the least time between two replacements on this account, plus jitter
	spacing, spacingJitter time.Duration
	// the least time between two replacements of one slot
	slotCooldown time.Duration
	// how long the account waits after a client limit or rate limit refusal
	refusedHold, refusedHoldMax time.Duration
	// how often a parked slot checks the off switch and a rejected sign-in
	poll time.Duration
	// the first and longest wait before a slot starts again
	restartDelay, restartDelayMax time.Duration
	now                           func() time.Time
	sleep                         func(context.Context, time.Duration) error
	// noReplace parks a rejected slot for the rest of the run: legacy key
	// adoption may not allocate a client
	noReplace bool

	// one replacement request at a time, so a refusal is seen by the next one
	dispatch sync.Mutex

	stateLock sync.Mutex
	// the network sign-in the platform rejected, as a digest and the file it
	// was read from
	rejectedSignIn     string
	rejectedSignInPath string
	// this run's rejected slots, true once replaced, for the progress line
	rejected      map[string]bool
	firstReplaced time.Time
	lastProgress  string
	// holdUntil is the latest refusal hold for holdNetwork, the account that
	// refused it; holdPath is the sign-in file it was read from
	holdUntil   time.Time
	holdNetwork string
	holdPath    string
	// lastSent the last request, under dispatch
	lastSent time.Time
}

func newIdentityRecovery() *identityRecovery {
	return &identityRecovery{
		spacing:         recoverySpacing,
		spacingJitter:   recoverySpacingJitter,
		slotCooldown:    recoverySlotCooldown,
		refusedHold:     recoveryRefusalHold,
		refusedHoldMax:  recoveryRefusalMax,
		poll:            5 * time.Minute,
		restartDelay:    30 * time.Second,
		restartDelayMax: 30 * time.Minute,
		now:             time.Now,
		sleep: func(ctx context.Context, wait time.Duration) error {
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(wait):
				return nil
			}
		},
	}
}

func identityRecoveryEnabled() bool {
	if os.Getenv(identityRecoveryEnv) == "0" {
		return false
	}
	if value, ok := globalControlState.get(identityRecoveryControlKey); ok {
		return !strings.EqualFold(value, "off")
	}
	return true
}

// clientIdentityRejected reports a slot the platform rejected and that has no
// replacement yet: the tombstone is present and the credential is gone.
func clientIdentityRejected(clientJwtPath string) bool {
	if !clientJWTRejected(clientJwtPath) {
		return false
	}
	_, err := os.Lstat(clientJwtPath)
	return errors.Is(err, os.ErrNotExist)
}

type recoveryTurn struct {
	deadline, cooldown time.Time
	network, digest    string
	sent               bool
}

type recoverySlot struct {
	turn                               *recoveryTurn
	networkJwtPath, clientJwtPath, key string
	// waiting runs each time the slot parks
	waiting func()
	// starting runs before every launch, including the first one after a park
	starting func()
}

// identityRecoveryExempt holds, per slot key, until when the quality pass must
// not judge that slot: it is down because of its identity, not its proxy.
var identityRecoveryExempt sync.Map

// identityWaitingKeys holds the slot keys that wait in line for a replacement.
var identityWaitingKeys sync.Map

func identityRecoveryExempted(key string, now time.Time) bool {
	until, ok := identityRecoveryExempt.Load(key)
	return ok && now.Before(until.(time.Time))
}

func identityWaitingCount() uint64 {
	var count uint64
	identityWaitingKeys.Range(func(_, _ any) bool {
		count++
		return true
	})
	return count
}

// waitingForIdentity marks a parked slot.
func waitingForIdentity(key string) {
	identityWaitingKeys.Store(key, struct{}{})
	identityRecoveryExempt.Store(key, time.Date(9999, 1, 1, 0, 0, 0, 0, time.UTC))
}

// identitySettling gives a slot that launches again the time the quality pass
// needs before it may judge any proxy.
func identitySettling(key string, now time.Time) {
	identityWaitingKeys.Delete(key)
	identityRecoveryExempt.Store(key, now.Add(degradedReaperMinDownTime))
}

// identityRecoveryClear clears the waiting and settling state: the slot either
// renewed its own login or left the recovery path.
func identityRecoveryClear(key string) {
	identityWaitingKeys.Delete(key)
	identityRecoveryExempt.Delete(key)
}

// filterIdentityRecoveryExempt drops slots that are restarting because of
// their identity. They are not failed proxies and must not be reaped.
func filterIdentityRecoveryExempt(entries []minerDegradedProxyEntry, now time.Time) []minerDegradedProxyEntry {
	out := entries[:0]
	for _, d := range entries {
		if !identityRecoveryExempted(d.Key, now) {
			out = append(out, d)
		}
	}
	return out
}

// supervise launches a slot until its context ends or it fails for a reason a
// new launch cannot repair.
func (self *identityRecovery) supervise(ctx context.Context, slot recoverySlot, launch func(context.Context, *recoveryTurn) error) error {
	// a slot that ends or is removed is no longer waited for
	defer func() {
		self.forgetPending(slot.key)
		identityRecoveryClear(slot.key)
	}()
	restarts := 0
	for {
		slot.turn = nil
		if clientIdentityRejected(slot.clientJwtPath) {
			self.noteRejected(slot.key)
			slot.waiting()
			waitingForIdentity(slot.key)
			if self.noReplace {
				tlog("[identity] %s: the platform rejected this client identity; --adopt-legacy-provider-key does not register a new one, so restart without it to replace the identity\n", proxyKeyDisplay(slot.key))
				<-ctx.Done()
				return ctx.Err()
			}
			tlog("[identity] %s: the platform rejected this client identity; the slot waits for its turn to register a new one (no restart needed)\n", proxyKeyDisplay(slot.key))
			slot.turn = &recoveryTurn{}
			if err := self.waitTurn(ctx, slot); err != nil {
				return err
			}
		}
		if slot.turn != nil || restarts > 0 {
			identitySettling(slot.key, self.now())
		}
		if slot.starting != nil {
			slot.starting()
		}
		err := launch(ctx, slot.turn)
		if slot.turn != nil && !slot.turn.sent {
			self.giveBackTurn(slot)
		}
		if ctx.Err() != nil {
			return err
		}
		if !clientIdentityRejected(slot.clientJwtPath) && !errors.Is(err, errProviderSlotRestart) && !errors.Is(err, clientauth.ErrRemovalNotConfirmed) {
			return err
		}
		slot.waiting()
		waitingForIdentity(slot.key)
		delay := self.restartDelay
		for i := 0; i < restarts && delay < self.restartDelayMax; i++ {
			delay *= 2
		}
		delay = min(delay, self.restartDelayMax)
		restarts++
		if err := self.sleep(ctx, delay+recoveryJitter(delay)); err != nil {
			return err
		}
	}
}

// waitTurn returns when the slot may register one new client. The turn is
// recorded before the request, so a lost reply or a crash spends it too.
func (self *identityRecovery) waitTurn(ctx context.Context, slot recoverySlot) error {
	for {
		wait := self.poll
		if identityRecoveryEnabled() && !isHotSwapDraining.Load() && !self.signInRejected(slot.networkJwtPath) {
			granted, next := self.reserve(slot)
			if granted {
				return nil
			}
			if next > 0 {
				wait = min(next, self.poll)
			}
		}
		// Spread the slots that wait for the same moment.
		if err := self.sleep(ctx, wait+recoveryJitter(min(wait, self.spacing))); err != nil {
			return err
		}
	}
}

// identityRecoveryBudget is kept beside the credentials, so a restart does not
// reset it. It holds no token and no proxy address.
type identityRecoveryBudget struct {
	Next      time.Time `json:"next"`
	HoldUntil time.Time `json:"hold_until,omitempty"`
	// Hold is the older name for HoldUntil. Read only, for existing files.
	Hold     time.Time            `json:"hold,omitempty"`
	Refusals int                  `json:"refusals,omitempty"`
	Slots    map[string]time.Time `json:"slots"`
	Lost     map[string]int       `json:"lost,omitempty"`
	Network  string               `json:"network"`
}

func (b *identityRecoveryBudget) holdUntil() time.Time {
	until := b.HoldUntil
	if b.Hold.After(until) {
		until = b.Hold
	}
	return until
}

func recoverySlotName(key string) string {
	return fmt.Sprintf("%x", sha256.Sum256([]byte(key)))
}

func readRecoveryBudgetFile(path string, now time.Time) (identityRecoveryBudget, error) {
	b := identityRecoveryBudget{Slots: map[string]time.Time{}, Lost: map[string]int{}}
	data, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return b, nil
		}
		return b, err
	}
	if json.Unmarshal(data, &b) != nil || b.Slots == nil || b.Refusals < 0 {
		return b, errors.New("recovery budget unreadable")
	}
	if b.Lost == nil {
		b.Lost = map[string]int{}
	}
	if b.HoldUntil.IsZero() && !b.Hold.IsZero() {
		b.HoldUntil = b.Hold
	}
	// Older budgets used Next for both spacing and refusal holds.
	if b.HoldUntil.IsZero() && b.Refusals > 0 {
		b.HoldUntil = b.Next
	}
	for slot, until := range b.Slots {
		if !now.Before(until) {
			delete(b.Slots, slot)
		}
	}
	return b, nil
}

func writeRecoveryBudgetFile(path string, b identityRecoveryBudget) error {
	data, err := json.Marshal(b)
	if err != nil {
		return err
	}
	if writeSyncedFile(path+".tmp", data, 0o600) != nil {
		return errors.New("recovery budget write failed")
	}
	return renameSynced(path+".tmp", path)
}

func recoveryBudgetPathFor(networkJwtPath string) string {
	return filepath.Join(filepath.Dir(networkJwtPath), identityRecoveryFileName)
}

// updateRecoveryBudget runs change under the budget's cross-process lock and
// persists the result. The budget belongs to the sign-in's network, so a
// different account starts with a fresh budget. A corrupt or unreadable budget
// grants nothing.
func updateRecoveryBudget(networkJwtPath string, now func() time.Time, change func(*identityRecoveryBudget, time.Time) bool) (bool, error) {
	return updateRecoveryBudgetForNetwork(networkJwtPath, "", now, change)
}

// updateRecoveryBudgetForNetwork is updateRecoveryBudget for a result that
// belongs to expectedNetwork. The check happens under the same lock, after the
// sign-in file is read and before anything is written: a result from another
// network never changes this sign-in's budget.
func updateRecoveryBudgetForNetwork(networkJwtPath, expectedNetwork string, now func() time.Time, change func(*identityRecoveryBudget, time.Time) bool) (bool, error) {
	path := recoveryBudgetPathFor(networkJwtPath)
	unlock, err := acquireJWTStoreLock(path)
	if err != nil {
		return false, err
	}
	defer unlock()
	raw, err := os.ReadFile(networkJwtPath)
	if err != nil {
		// without the sign-in the budget cannot be matched to its account
		return false, err
	}
	network, _ := jwtNetworkId(strings.TrimSpace(string(raw)))
	if expectedNetwork != "" && network != expectedNetwork {
		return false, errRecoveryUnchanged
	}
	at := now()
	budget, err := readRecoveryBudgetFile(path, at)
	if err != nil {
		return false, err
	}
	if budget.Network != network || budget.Slots == nil {
		budget = identityRecoveryBudget{Network: network, Slots: map[string]time.Time{}, Lost: map[string]int{}}
	}
	if !change(&budget, at) {
		return false, errRecoveryUnchanged
	}
	budget.Network = network
	if budget.Lost == nil {
		budget.Lost = map[string]int{}
	}
	if err := writeRecoveryBudgetFile(path, budget); err != nil {
		return false, err
	}
	return true, nil
}

// reserve takes one replacement turn, or says how long to wait for one. A
// client limit hold on a connection does not stop it: one slot may hold for
// hours on an old notice. The first request finds out, and a refusal allocates
// nothing and holds every slot.
func (self *identityRecovery) reserve(slot recoverySlot) (bool, time.Duration) {
	wait := self.poll
	name := recoverySlotName(slot.key)
	granted := false
	ok, err := updateRecoveryBudget(slot.networkJwtPath, self.now, func(budget *identityRecoveryBudget, now time.Time) bool {
		if until := budget.Next; now.Before(until) {
			wait = until.Sub(now)
			return false
		}
		if until := budget.holdUntil(); now.Before(until) {
			if hold := until.Sub(now); hold > wait {
				wait = hold
			}
			return false
		}
		if until := budget.Slots[name]; now.Before(until) {
			wait = until.Sub(now)
			return false
		}
		budget.Next = now.Add(self.spacing + recoveryJitter(self.spacingJitter))
		budget.Slots[name] = now.Add(self.slotCooldown)
		if slot.turn != nil {
			*slot.turn = recoveryTurn{deadline: budget.Next, cooldown: budget.Slots[name], network: budget.Network}
		}
		granted = true
		return true
	})
	if err != nil || !ok {
		return false, wait
	}
	return granted, wait
}

// giveBackTurn clears a slot reservation for a turn that was never sent. The
// account spacing in Next stays, so other slots keep their pace.
func (self *identityRecovery) giveBackTurn(slot recoverySlot) {
	name := recoverySlotName(slot.key)
	_, _ = updateRecoveryBudget(slot.networkJwtPath, self.now, func(budget *identityRecoveryBudget, now time.Time) bool {
		if slot.turn == nil || budget.Network != slot.turn.network || !budget.Slots[name].Equal(slot.turn.cooldown) {
			return false
		}
		delete(budget.Slots, name)
		return true
	})
}

// recordSuccess keeps the slot for one day from the success and clears the
// refusal count unless a hold is still active.
func (self *identityRecovery) recordSuccess(slot recoverySlot) {
	name := recoverySlotName(slot.key)
	_, _ = updateRecoveryBudget(slot.networkJwtPath, self.now, func(budget *identityRecoveryBudget, now time.Time) bool {
		if slot.turn == nil || budget.Network != slot.turn.network {
			return false
		}
		if !budget.holdUntil().After(now) {
			budget.Refusals = 0
		}
		budget.Slots[name] = now.Add(self.slotCooldown)
		delete(budget.Lost, name)
		return true
	})
}

// recordRefusal holds every slot and gives this slot's turn back: the platform
// clearly refused the create, so nothing was allocated.
func (self *identityRecovery) recordRefusal(slot recoverySlot, retryAfter time.Duration) time.Duration {
	var hold time.Duration
	name := recoverySlotName(slot.key)
	_, _ = updateRecoveryBudget(slot.networkJwtPath, self.now, func(budget *identityRecoveryBudget, now time.Time) bool {
		if slot.turn == nil || budget.Network != slot.turn.network {
			return false
		}
		delete(budget.Slots, name)
		budget.Refusals++
		h := self.refusedHold << min(budget.Refusals-1, 8)
		if h > self.refusedHoldMax {
			h = self.refusedHoldMax
		}
		if retryAfter > h {
			h = retryAfter
		}
		until := now.Add(h)
		if until.After(budget.HoldUntil) {
			budget.HoldUntil = until
		}
		if until.After(budget.Next) {
			budget.Next = until
		}
		hold = budget.HoldUntil.Sub(now)
		return true
	})
	return hold
}

// recordLost records an unanswered or unclear create result. The server may
// have created a client, so the same slot waits one hour the first time and a
// day after that.
func (self *identityRecovery) recordLost(slot recoverySlot) time.Duration {
	var wait time.Duration
	name := recoverySlotName(slot.key)
	_, _ = updateRecoveryBudget(slot.networkJwtPath, self.now, func(budget *identityRecoveryBudget, now time.Time) bool {
		if slot.turn == nil || budget.Network != slot.turn.network {
			return false
		}
		budget.Lost[name]++
		if budget.Lost[name] <= 1 {
			wait = recoveryLostFirst
		} else {
			wait = self.slotCooldown
		}
		budget.Slots[name] = now.Add(wait)
		return true
	})
	return wait
}

// readBudget reads the current budget without changing it.
func (self *identityRecovery) readBudget(networkJwtPath string) (identityRecoveryBudget, error) {
	path := recoveryBudgetPathFor(networkJwtPath)
	unlock, err := acquireJWTStoreLock(path)
	if err != nil {
		return identityRecoveryBudget{}, err
	}
	defer unlock()
	raw, err := os.ReadFile(networkJwtPath)
	if err != nil {
		return identityRecoveryBudget{}, err
	}
	network, _ := jwtNetworkId(strings.TrimSpace(string(raw)))
	b, err := readRecoveryBudgetFile(path, self.now())
	if err != nil {
		return b, err
	}
	if b.Network != network {
		return identityRecoveryBudget{Network: network, Slots: map[string]time.Time{}, Lost: map[string]int{}}, nil
	}
	return b, nil
}

// currentWait returns any active account hold or spacing wait.
func (self *identityRecovery) currentWait(slot recoverySlot) time.Duration {
	b, err := self.readBudget(slot.networkJwtPath)
	if err != nil {
		return 0
	}
	now := self.now()
	var wait time.Duration
	if until := b.Next; now.Before(until) {
		wait = until.Sub(now)
	}
	if until := b.holdUntil(); now.Before(until) && until.Sub(now) > wait {
		wait = until.Sub(now)
	}
	return wait
}

// held reports that no request may be sent now, although this slot took its
// turn earlier. State that cannot be read holds too. The turn is given back, so
// the slot does not wait a day for a request it never sent.
func (self *identityRecovery) held(slot recoverySlot) bool {
	self.stateLock.Lock()
	holdUntil, holdNetwork := self.holdUntil, self.holdNetwork
	self.stateLock.Unlock()
	now := self.now()
	refused := (now.Before(holdUntil) && slot.turn != nil && holdNetwork == slot.turn.network) || self.signInRejected(slot.networkJwtPath)
	name := recoverySlotName(slot.key)
	read, held := false, false
	_, err := updateRecoveryBudget(slot.networkJwtPath, self.now, func(budget *identityRecoveryBudget, at time.Time) bool {
		read = true
		if !refused && !at.Before(budget.holdUntil()) {
			return false
		}
		held = true
		if slot.turn == nil || !budget.Slots[name].Equal(slot.turn.cooldown) {
			return false
		}
		delete(budget.Slots, name)
		return true
	})
	if err != nil && !errors.Is(err, errRecoveryUnchanged) {
		return true
	}
	return refused || held || !read
}

// prepareDispatch rechecks the slot's reservation at dispatch time and moves
// the account spacing to the actual send time, so a slow admission cannot
// shorten it. It returns false when the reservation or account state changed.
func (self *identityRecovery) prepareDispatch(slot recoverySlot, valid func() bool) bool {
	name := recoverySlotName(slot.key)
	jitter := recoveryJitter(self.spacingJitter)
	var allowance time.Duration
	for attempt := 0; attempt < 3; attempt++ {
		var deadline, cooldown, dispatchAt time.Time
		ok, err := updateRecoveryBudget(slot.networkJwtPath, self.now, func(budget *identityRecoveryBudget, at time.Time) bool {
			if at.Before(budget.holdUntil()) {
				return false
			}
			if slot.turn == nil || budget.Network != slot.turn.network || !budget.Next.Equal(slot.turn.deadline) || !budget.Slots[name].Equal(slot.turn.cooldown) || !at.Before(budget.Slots[name]) {
				return false
			}
			dispatchAt = at
			deadline = at.Add(self.spacing + jitter + allowance)
			cooldown = at.Add(self.slotCooldown)
			budget.Next = deadline
			budget.Slots[name] = cooldown
			return true
		})
		if err != nil || !ok {
			return false
		}
		slot.turn.deadline, slot.turn.cooldown = deadline, cooldown
		read, err := self.readBudget(slot.networkJwtPath)
		if err != nil {
			return false
		}
		if !valid() {
			return false
		}
		ready := self.now()
		if read.Network != slot.turn.network || !read.Next.Equal(deadline) || !read.Slots[name].Equal(cooldown) || read.holdUntil().After(ready) {
			return false
		}
		if deadline.Sub(ready) >= self.spacing {
			return true
		}
		if attempt > 0 {
			allowance = ready.Sub(dispatchAt)
		}
	}
	return false
}

// sendTurn lets one replacement request run at a time, at least spacing after
// the one before it was sent. The caller calls release after the result.
func (self *identityRecovery) sendTurn(ctx context.Context, slot recoverySlot, valid func() bool) (release func(), err error) {
	self.dispatch.Lock()
	if wait := self.lastSent.Add(self.spacing).Sub(self.now()); !self.lastSent.IsZero() && wait > 0 {
		if err := self.sleep(ctx, wait); err != nil {
			self.dispatch.Unlock()
			return nil, err
		}
	}
	if self.held(slot) {
		self.dispatch.Unlock()
		return nil, errProviderSlotRestart
	}
	if !self.prepareDispatch(slot, func() bool {
		return valid() && identityRecoveryEnabled() && !isHotSwapDraining.Load() && identityCurrent(ctx, slot.key) && !self.noReplace
	}) {
		self.dispatch.Unlock()
		self.giveBackTurn(slot)
		return nil, errProviderSlotRestart
	}
	slot.turn.sent = true
	self.lastSent = self.now()
	return self.dispatch.Unlock, nil
}

// noteResult records what a replacement request taught about the account.
func (self *identityRecovery) noteResult(slot recoverySlot, err error) {
	key := slot.key
	switch {
	case err == nil:
		self.stateLock.Lock()
		self.rejectedSignIn, self.rejectedSignInPath = "", ""
		if !self.now().Before(self.holdUntil) {
			self.holdUntil, self.holdNetwork, self.holdPath = time.Time{}, "", ""
		}
		self.stateLock.Unlock()
		self.recordSuccess(slot)
		self.noteReplaced(key)
		noteRecoveryReplaced(key)
		if line := recoveryProgressLine(); line != "" {
			tlog("%s\n", line)
		}
		tlog("[identity] %s: registered a new client identity\n", proxyKeyDisplay(key))
		return
	case clientauth.IsNetworkCredentialRejected(err):
		// Every slot would get the same answer, so no more turns are spent
		// until a new sign-in replaces the file.
		self.stateLock.Lock()
		self.rejectedSignIn = slot.turn.digest
		self.rejectedSignInPath = slot.networkJwtPath
		self.stateLock.Unlock()
		self.giveBackTurn(slot)
		recoveryDeferred.Add(1)
		tlog("[identity] the platform rejected the network sign-in; run the auth command, then rejected slots register again\n")
		return
	}
	recoveryDeferred.Add(1)
	if retryAfter, refused := recoveryRefusal(err); refused {
		hold := self.recordRefusal(slot, retryAfter)
		self.stateLock.Lock()
		if hold > 0 && slot.turn != nil {
			if until := self.now().Add(hold); until.After(self.holdUntil) {
				self.holdUntil, self.holdNetwork, self.holdPath = until, slot.turn.network, slot.networkJwtPath
			}
		}
		self.stateLock.Unlock()
		tlog("[identity] the platform refused a new client (limit or rate limit); no slot asks again for %s\n", formatDuration(hold))
		return
	}
	wait := self.recordLost(slot)
	if wait <= 0 {
		wait = recoveryLostFirst
	}
	tlog("[identity] %s: could not register a new client identity; the slot tries again later: %v\n", proxyKeyDisplay(key), err)
}

func (self *identityRecovery) signInRejected(networkJwtPath string) bool {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return self.signInRejectedLocked(networkJwtPath)
}
func (self *identityRecovery) signInRejectedLocked(path string) bool {
	if self.rejectedSignIn == "" || path != self.rejectedSignInPath {
		return false
	}
	if self.rejectedSignIn != signInDigest(path) {
		self.rejectedSignIn, self.rejectedSignInPath = "", ""
		return false
	}
	return true
}

func (self *identityRecovery) noteRejected(key string) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	if self.rejected == nil {
		self.rejected = map[string]bool{}
	}
	self.rejected[key] = false
}

func (self *identityRecovery) noteReplaced(key string) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	if replaced, ok := self.rejected[key]; ok && !replaced {
		self.rejected[key] = true
		if self.firstReplaced.IsZero() {
			self.firstReplaced = self.now()
		}
	}
}

func (self *identityRecovery) forgetPending(key string) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	if replaced, ok := self.rejected[key]; ok && !replaced {
		delete(self.rejected, key)
	}
}

// progressLine says how far the replacement of rejected identities is, "" when
// there is nothing new to say. The time left is rough: the pace seen so far, or
// the account's spacing, plus any hold the platform asked for.
func (self *identityRecovery) progressLine() string {
	enabled := identityRecoveryEnabled()
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	if len(self.rejected) == 0 || self.noReplace {
		return ""
	}
	replaced := 0
	for _, done := range self.rejected {
		if done {
			replaced++
		}
	}
	remaining := len(self.rejected) - replaced
	line := fmt.Sprintf("[identity] replacing rejected identities: %d rejected, %d replaced, %d remaining", len(self.rejected), replaced, remaining)
	switch now := self.now(); {
	case remaining == 0:
	case !enabled:
		line += ", paused because identity-self-heal is off"
	case self.signInRejectedLocked(self.rejectedSignInPath):
		line += ", paused until a new sign-in (run the auth command)"
	default:
		pace := self.spacing
		if 1 < replaced {
			pace = max(pace, now.Sub(self.firstReplaced)/time.Duration(replaced-1))
		}
		var hold time.Duration
		if self.holdUntil.After(now) && self.holdPath != "" {
			if raw, err := os.ReadFile(self.holdPath); err == nil {
				if network, _ := jwtNetworkId(strings.TrimSpace(string(raw))); network == self.holdNetwork {
					hold = self.holdUntil.Sub(now)
				}
			}
		}
		left := time.Duration(remaining)*pace + hold
		line += fmt.Sprintf(", about %s left", left.Round(time.Second))
	}
	if line == self.lastProgress {
		return ""
	}
	self.lastProgress = line
	return line
}

func (self *identityRecovery) reportProgress(ctx context.Context) {
	for self.sleep(ctx, time.Minute) == nil {
		if line := self.progressLine(); line != "" {
			tlog("%s\n", line)
		}
	}
}

func signInDigest(networkJwtPath string) string {
	raw, err := os.ReadFile(networkJwtPath)
	if err != nil {
		return "unreadable"
	}
	return bearerDigest(string(raw))
}

func bearerDigest(token string) string {
	sum := sha256.Sum256([]byte(strings.TrimSpace(token)))
	return hex.EncodeToString(sum[:])
}

func recoveryJitter(window time.Duration) time.Duration {
	if window <= 0 {
		return 0
	}
	return rand.N(window)
}

// recoveryHoldWait returns how long new client requests are paused by a hold
// in the budget beside the sign-in token.
func recoveryHoldWait(networkJwtPath string, now time.Time) (time.Duration, error) {
	if networkJwtPath == "" {
		return 0, nil
	}
	raw, err := os.ReadFile(networkJwtPath)
	if err != nil {
		return 0, err
	}
	network, _ := jwtNetworkId(strings.TrimSpace(string(raw)))
	b, err := readRecoveryBudgetFile(recoveryBudgetPathFor(networkJwtPath), now)
	if err != nil {
		return 0, err
	}
	if b.Network != network {
		return 0, nil
	}
	if until := b.holdUntil(); until.After(now) {
		return until.Sub(now), nil
	}
	return 0, nil
}

// recordRecoveryHold records a refusal hold for a create path outside the
// replacement loop (first registration) or a 429 on an ordinary renewal.
// expectedNetwork is the network that issued the request when known, so a
// later sign-in swap cannot charge its refusal to the new network's budget.
func recordRecoveryHold(networkJwtPath, expectedNetwork string, retryAfter time.Duration, now time.Time) {
	if networkJwtPath == "" {
		return
	}
	var hold time.Duration
	ok, err := updateRecoveryBudgetForNetwork(networkJwtPath, expectedNetwork, func() time.Time { return now }, func(budget *identityRecoveryBudget, at time.Time) bool {
		budget.Refusals++
		h := recoveryRefusalHold << min(budget.Refusals-1, 8)
		if h > recoveryRefusalMax {
			h = recoveryRefusalMax
		}
		if retryAfter > h {
			h = retryAfter
		}
		until := at.Add(h)
		if until.After(budget.HoldUntil) {
			budget.HoldUntil = until
		}
		if until.After(budget.Next) {
			budget.Next = until
		}
		hold = budget.HoldUntil.Sub(at)
		return true
	})
	if err != nil {
		if !errors.Is(err, errRecoveryUnchanged) {
			tlog("[identity] could not persist network hold\n")
		}
		return
	}
	if !ok {
		return
	}
	tlog("[identity] new client requests paused for %s after a platform refusal\n", formatDuration(hold))
}

// resetRecoveryRefusals clears the doubling after a new client was created.
func resetRecoveryRefusals(networkJwtPath string, now time.Time) {
	if networkJwtPath == "" {
		return
	}
	if _, err := os.Stat(recoveryBudgetPathFor(networkJwtPath)); err != nil {
		return
	}
	_, _ = updateRecoveryBudget(networkJwtPath, func() time.Time { return now }, func(budget *identityRecoveryBudget, at time.Time) bool {
		if budget.Refusals == 0 || budget.holdUntil().After(at) {
			return false
		}
		budget.Refusals = 0
		return true
	})
}

func sessionRecoverySleep(ctx context.Context, d time.Duration) error {
	if d <= 0 {
		return nil
	}
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

type storedRenewalFailure struct{ error }

func (e *storedRenewalFailure) Unwrap() error { return e.error }

// damagedStoredIdentity reports a durable login that has no usable client
// identity: its client ID cannot be read, or its token names no client and the
// platform says that client is gone. It is routed to paced replacement.
type damagedStoredIdentity struct {
	Entry  clientJWTEntry
	Reason string
	// Account holds the account token that received the first gone-client
	// answer. Confirm asks for one more renewal answer before replacement.
	Account             string
	Confirm             bool
	ClientPath, Custody string
}

func (e *damagedStoredIdentity) Error() string {
	return "saved client identity is unusable: " + e.Reason
}

type damagedIdentityDecision int

const (
	replaceDamagedIdentity damagedIdentityDecision = iota
	retryDamagedIdentity
	salvagedDamagedIdentity
)

// handleDamagedSavedIdentity confirms a gone-client answer before replacing a
// saved entry that has a valid client ID. It waits 60 to 90 seconds and asks
// the platform once more with the same account token. A second gone answer
// allows replacement, a successful renewal is stored as a same-ID renewal, and
// any other answer asks the caller to retry later.
func handleDamagedSavedIdentity(
	ctx context.Context,
	damaged *damagedStoredIdentity,
	account string,
	networkJwtPath string,
	key string,
	store *clientJWTStore,
	renew func(context.Context, string, connect.Id) (string, error),
	sleep func(context.Context, time.Duration) error,
	current func() bool,
) (decision damagedIdentityDecision, saved clientJWTEntry, err error) {
	hold := proxyAdmissionHoldFrom(ctx)
	hold.release()
	network := recoveryAccountNetwork(account, time.Now())
	if network == "" || (damaged.Entry.NetworkID != "" && damaged.Entry.NetworkID != network) ||
		(damaged.Entry.NetworkID == "" && accountNetworkId(damaged.Entry.ByClientJWT) != network) {
		return retryDamagedIdentity, clientJWTEntry{}, errors.New("saved login has no owning account")
	}
	unchanged := func() bool {
		if !current() || recoveryAccountNetwork(account, time.Now()) != network {
			return false
		}
		if damaged.ClientPath != "" {
			token, err := clientauth.ReadToken(damaged.ClientPath)
			if damaged.Custody == "" {
				if !os.IsNotExist(err) {
					return false
				}
			} else if err != nil || token != damaged.Custody {
				return false
			}
		}
		token, exists, ok := store.identityToken(key, damaged.Entry.ClientID, network)
		return ok && exists && token == damaged.Entry.ByClientJWT
	}
	if !damaged.Confirm {
		if !unchanged() {
			return retryDamagedIdentity, clientJWTEntry{}, clientauth.ErrRemovalNotConfirmed
		}
		return replaceDamagedIdentity, clientJWTEntry{}, nil
	}
	// A confirmed loss hands the waiting slot to recoverDamagedIdentity.
	waitingForIdentity(key)
	defer func() {
		if decision != replaceDamagedIdentity {
			identityRecoveryClear(key)
		}
	}()
	if damaged.Account == "" || damaged.Account != account {
		return retryDamagedIdentity, clientJWTEntry{}, errors.New("account changed before saved login confirmation")
	}
	clientID, err := connect.ParseId(damaged.Entry.ClientID)
	if err != nil {
		return retryDamagedIdentity, clientJWTEntry{}, errors.New("saved client ID is unreadable")
	}
	if sleep != nil {
		if err := sleep(ctx, identityConfirmationDelay+recoveryJitter(identityConfJitter)); err != nil {
			return retryDamagedIdentity, clientJWTEntry{}, err
		}
	}
	if !unchanged() {
		return retryDamagedIdentity, clientJWTEntry{}, errors.New("account changed during confirmation")
	}
	if err := hold.reacquire(ctx, 1); err != nil {
		return retryDamagedIdentity, clientJWTEntry{}, err
	}
	if !unchanged() {
		hold.release()
		return retryDamagedIdentity, clientJWTEntry{}, clientauth.ErrRemovalNotConfirmed
	}
	renewedJwt, renewErr := renew(ctx, damaged.Account, clientID)
	hold.release()
	if retryAfter, ok := renewalRefusal(renewErr); ok {
		recordRecoveryHold(networkJwtPath, network, retryAfter, time.Now())
	}
	if !unchanged() {
		return retryDamagedIdentity, clientJWTEntry{}, errors.New("account changed during renewal")
	}
	if renewErr == nil {
		networkID := accountNetworkId(account)
		if networkID == "" {
			networkID = damaged.Entry.NetworkID
		}
		if err := validateRenewedLogin(renewedJwt, clientID, networkID, time.Now()); err != nil {
			return retryDamagedIdentity, clientJWTEntry{}, err
		}
		next := clientJWTEntry{
			ByClientJWT: renewedJwt,
			ClientID:    damaged.Entry.ClientID,
			NetworkID:   networkID,
			MintedAt:    time.Now(),
		}
		if err := store.rotate(key, damaged.Entry.ClientID, damaged.Entry.ByClientJWT, true, next, current); err != nil {
			return retryDamagedIdentity, clientJWTEntry{}, err
		}
		return salvagedDamagedIdentity, next, nil
	}
	if errors.Is(renewErr, errClientMissing) {
		return replaceDamagedIdentity, clientJWTEntry{}, nil
	}
	return retryDamagedIdentity, clientJWTEntry{}, renewErr
}

func recoveryProgressLine() string {
	rejected := recoveryRejected.Load()
	if rejected == 0 {
		return ""
	}
	return fmt.Sprintf("[identity] progress: %d rejected, %d replaced, %d waiting", rejected, recoveryReplaced.Load(), identityWaitingCount())
}

var recoveryProgressKeys sync.Map

func noteRecoveryRejected(key string) {
	if _, loaded := recoveryProgressKeys.LoadOrStore(key, struct{}{}); !loaded {
		recoveryRejected.Add(1)
	}
}

// recoveryReplacedKeys counts replaced slots once, like recoveryProgressKeys
// counts rejected slots, so a slot that replaces again later still reports one
// slot in both counters.
var recoveryReplacedKeys sync.Map

func noteRecoveryReplaced(key string) {
	if _, loaded := recoveryReplacedKeys.LoadOrStore(key, struct{}{}); !loaded {
		recoveryReplaced.Add(1)
	}
}

// startupRenewalRetryDelay bounds the retry loop of a saved login whose
// startup renewal failed without a clear refusal. The first few attempts keep
// a short ramp so a brief glitch recovers quickly. After that the wait doubles
// from 30 seconds to a 10 minute ceiling, so a backend outage does not retry
// every slot every few seconds.
func startupRenewalRetryDelay(err error, attempt int) time.Duration {
	if attempt < 1 {
		attempt = 1
	}
	if attempt <= 3 {
		if _, ok := renewalRefusal(err); ok {
			d := time.Duration(attempt)*5*time.Second + time.Duration(rand.IntN(5000))*time.Millisecond
			if d > 60*time.Second {
				d = 60 * time.Second
			}
			return d
		}
		d := time.Duration(500+rand.IntN(3000)) * time.Millisecond
		if attempt > 1 {
			d += time.Duration(attempt-1) * time.Second
		}
		if d > 15*time.Second {
			d = 15 * time.Second
		}
		return d
	}
	base := 30 * time.Second << min(attempt-4, 5)
	if base > 10*time.Minute {
		base = 10 * time.Minute
	}
	return base + recoveryJitter(min(base/4, time.Minute))
}

var rejectStoredLogin = clientauth.RejectStoredLogin

// reject holds the saved entry stable until custody has compared the token
// that was present before the first renewal.
func (d *damagedStoredIdentity) reject(ctx context.Context, store *clientJWTStore, key string, owner *clientauth.ProviderClientKeyOwner, path, account string) error {
	proof := clientauth.RemovalProof{Network: recoveryAccountNetwork(account, time.Now()), Client: d.Entry.ClientID, Checked: time.Now(), Damaged: !d.Confirm}
	current := func() bool {
		latest, err := readNetworkJWT(path)
		return err == nil && latest == account && proof.Network != "" && recoveryAccountNetwork(latest, time.Now()) == proof.Network && identityCurrent(ctx, key) && !isHotSwapDraining.Load()
	}
	store.mu.Lock()
	defer store.mu.Unlock()
	store.loadLocked()
	return store.flushWithCustody(nil, []string{key}, func(disk map[string]clientJWTEntry) bool {
		saved, ok := disk[key]
		return ok && saved.sameIdentity(d.Entry)
	}, func(publish func() error) error {
		return rejectStoredLogin(owner, d.ClientPath, d.Custody, proof, current, publish)
	})
}

// checkReplacement runs under custody immediately before the create request.
// The caller holds the returned dispatch lock until it records the result.
func (self *identityRecovery) checkReplacement(ctx context.Context, slot recoverySlot, account string, marker []byte, renew func(context.Context, connect.Id) (string, error)) (string, func(), error) {
	var proof clientauth.RemovalProof
	if json.Unmarshal(marker, &proof) != nil || proof.Network == "" || proof.Network != slot.turn.network || proof.Checked.IsZero() || proof.Checked.After(self.now()) {
		return "", nil, clientauth.ErrRemovalNotConfirmed
	}
	current := func() bool {
		latest, err := readNetworkJWT(slot.networkJwtPath)
		return err == nil && latest == account && recoveryAccountNetwork(account, self.now()) == proof.Network && identityCurrent(ctx, slot.key) && !isHotSwapDraining.Load() && identityRecoveryEnabled() && !self.noReplace
	}
	if !current() {
		return "", nil, errProviderSlotRestart
	}
	id, parseErr := connect.ParseId(proof.Client)
	readable := parseErr == nil && id != (connect.Id{})
	if readable == proof.Damaged {
		return "", nil, clientauth.ErrRemovalNotConfirmed
	}
	if readable && self.now().Sub(proof.Checked) >= recoveryRecheckAfter {
		checkCtx, cancel := context.WithTimeout(ctx, proxyJWTRenewTimeout)
		token, err := renew(checkCtx, id)
		cancel()
		if !current() {
			return "", nil, errProviderSlotRestart
		}
		if err == nil {
			if recoveryNetwork(account, token, id, self.now()) != proof.Network || validateRenewedLogin(token, id, proof.Network, self.now()) != nil {
				return "", nil, clientauth.ErrRemovalNotConfirmed
			}
			return token, nil, nil
		}
		if !errors.Is(err, errClientMissing) {
			if retry, ok := renewalRefusal(err); ok {
				recordRecoveryHold(slot.networkJwtPath, proof.Network, retry, self.now())
			}
			return "", nil, errProviderSlotRestart
		}
		proof.Checked = self.now()
	}
	slot.turn.digest = bearerDigest(account)
	release, err := self.sendTurn(ctx, slot, func() bool {
		return current() && (!readable || self.now().Sub(proof.Checked) < recoveryRecheckAfter)
	})
	if err == nil {
		recoveryAttempted.Add(1)
	}
	return "", release, err
}
