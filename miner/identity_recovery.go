// A client identity the platform rejected (for example one removed on the
// website) stops its own slot only. The slot then gets a new identity without a
// restart. Replacement is paced for the whole account, because thousands of
// identities can be rejected together: one new client at most every 5 seconds
// per state directory, one per slot per day, and none while the platform holds
// the account. The 3.23-fix provider paces more slowly.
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
	"time"

	"github.com/urnetwork/connect"

	"github.com/urfoundation/sn/clientauth"
)

const (
	identityRecoveryControlKey = "identity_self_heal"
	identityRecoveryEnv        = "URNETWORK_IDENTITY_SELF_HEAL"
	identityRecoveryFileName   = "identity_recovery.json"
)

// errProviderSlotRestart ends one launch of a slot that can start again.
var errProviderSlotRestart = errors.New("the provider slot stopped and can start again")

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
	// the network sign-in the platform rejected, as a digest and its file
	rejectedSignIn     string
	rejectedSignInPath string
	// refusals in a row, which lengthen the hold
	refusals int
	// this run's rejected slots, true once replaced, for the progress line
	rejected      map[string]bool
	firstReplaced time.Time
	lastProgress  string
	// holdUntil is the latest refusal hold; lastSent the last request, under dispatch
	holdUntil, lastSent time.Time
}

func newIdentityRecovery() *identityRecovery {
	return &identityRecovery{
		spacing:         5 * time.Second,
		spacingJitter:   time.Second,
		slotCooldown:    24 * time.Hour,
		refusedHold:     5 * time.Minute,
		refusedHoldMax:  time.Hour,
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

type recoverySlot struct {
	networkJwtPath, clientJwtPath, key string
	// waiting runs each time the slot parks
	waiting func()
}

// identityRecoveryExempt holds, per slot key, until when the quality pass must
// not judge that slot: it is down because of its identity, not its proxy.
var identityRecoveryExempt sync.Map

func identityRecoveryExempted(key string, now time.Time) bool {
	until, ok := identityRecoveryExempt.Load(key)
	return ok && now.Before(until.(time.Time))
}

// waitingForIdentity marks a parked slot.
func waitingForIdentity(key string) {
	identityRecoveryExempt.Store(key, time.Date(9999, 1, 1, 0, 0, 0, 0, time.UTC))
}

// identitySettling gives a slot that launches again the time the quality pass
// needs before it may judge any proxy.
func identitySettling(key string, now time.Time) {
	identityRecoveryExempt.Store(key, now.Add(degradedReaperMinDownTime))
}

// supervise launches a slot until its context ends or it fails for a reason a
// new launch cannot repair.
func (self *identityRecovery) supervise(ctx context.Context, slot recoverySlot, launch func(context.Context, bool) error) error {
	// a slot that ends or is removed is no longer waited for
	defer self.forgetPending(slot.key)
	restarts := 0
	for {
		replace := false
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
			if err := self.waitTurn(ctx, slot); err != nil {
				return err
			}
			replace = true
		}
		if replace || restarts > 0 {
			identitySettling(slot.key, self.now())
		}
		err := launch(ctx, replace)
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
			wait = next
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
	Next    time.Time            `json:"next"`
	Network string               `json:"network"`
	Hold    time.Time            `json:"hold"`
	Slots   map[string]time.Time `json:"slots"`
}

// updateBudget changes the account's budget under its cross-process lock.
func (self *identityRecovery) updateBudget(networkJwtPath string, change func(*identityRecoveryBudget, time.Time) bool) bool {
	path := filepath.Join(filepath.Dir(networkJwtPath), identityRecoveryFileName)
	unlock, err := acquireJWTStoreLock(path)
	if err != nil {
		return false
	}
	defer unlock()
	raw, err := os.ReadFile(networkJwtPath)
	if err != nil {
		// without the sign-in the budget cannot be matched to its account
		return false
	}
	network, _ := jwtNetworkId(strings.TrimSpace(string(raw)))
	budget := identityRecoveryBudget{}
	data, err := os.ReadFile(path)
	if err == nil {
		// An unreadable budget grants nothing.
		if json.Unmarshal(data, &budget) != nil {
			return false
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return false
	}
	if budget.Network != network || budget.Slots == nil {
		budget = identityRecoveryBudget{Network: network, Slots: map[string]time.Time{}}
	}
	if !change(&budget, self.now()) {
		return false
	}
	data, err = json.Marshal(budget)
	if err != nil {
		return false
	}
	tmp := path + ".tmp"
	if writeSyncedFile(tmp, data, 0o600) != nil {
		return false
	}
	return renameSynced(tmp, path) == nil
}

// reserve takes one replacement turn, or says how long to wait for one. A
// client limit hold on a connection does not stop it: one slot may hold for
// hours on an old notice. The first request finds out, and a refusal allocates
// nothing and holds every slot.
func (self *identityRecovery) reserve(slot recoverySlot) (bool, time.Duration) {
	wait := self.poll
	sum := sha256.Sum256([]byte(slot.clientJwtPath))
	name := hex.EncodeToString(sum[:])
	granted := self.updateBudget(slot.networkJwtPath, func(budget *identityRecoveryBudget, now time.Time) bool {
		for key, until := range budget.Slots {
			if !now.Before(until) {
				delete(budget.Slots, key)
			}
		}
		if until := budget.Next; now.Before(until) {
			wait = until.Sub(now)
			return false
		}
		if until := budget.Slots[name]; now.Before(until) {
			wait = until.Sub(now)
			return false
		}
		budget.Next = now.Add(self.spacing + recoveryJitter(self.spacingJitter))
		budget.Slots[name] = now.Add(self.slotCooldown)
		return true
	})
	return granted, wait
}

// held reports that no request may be sent now, although this slot took its
// turn earlier. State that cannot be read holds too. The turn is given back, so
// the slot does not wait a day for a request it never sent.
func (self *identityRecovery) held(networkJwtPath, clientJwtPath string) bool {
	sum := sha256.Sum256([]byte(clientJwtPath))
	name := hex.EncodeToString(sum[:])
	self.stateLock.Lock()
	holdUntil := self.holdUntil
	self.stateLock.Unlock()
	refused := self.now().Before(holdUntil) ||
		self.signInRejected(networkJwtPath)
	read, held := false, false
	self.updateBudget(networkJwtPath, func(budget *identityRecoveryBudget, now time.Time) bool {
		read = true
		if !refused && !now.Before(budget.Hold) {
			return false
		}
		held = true
		delete(budget.Slots, name)
		return true
	})
	return refused || held || !read
}

// sendTurn lets one replacement request run at a time, at least spacing after
// the one before it was sent. The caller calls release after the result.
func (self *identityRecovery) sendTurn(ctx context.Context, networkJwtPath, clientJwtPath string) (release func(), err error) {
	self.dispatch.Lock()
	if wait := self.lastSent.Add(self.spacing).Sub(self.now()); !self.lastSent.IsZero() && wait > 0 {
		if err := self.sleep(ctx, wait); err != nil {
			self.dispatch.Unlock()
			return nil, err
		}
	}
	// The switch can be turned off while this turn waited for its reservation,
	// the dispatch lock or the spacing delay. No request may start once it is
	// off, and the unused turn goes back so the slot is not parked for a day.
	if !identityRecoveryEnabled() {
		self.refundTurn(networkJwtPath, clientJwtPath)
		self.dispatch.Unlock()
		return nil, errProviderSlotRestart
	}
	if self.held(networkJwtPath, clientJwtPath) {
		self.dispatch.Unlock()
		return nil, errProviderSlotRestart
	}
	self.lastSent = self.now()
	return self.dispatch.Unlock, nil
}

// refundTurn gives back the slot's cooldown for a turn whose request never
// left.
func (self *identityRecovery) refundTurn(networkJwtPath, clientJwtPath string) {
	sum := sha256.Sum256([]byte(clientJwtPath))
	name := hex.EncodeToString(sum[:])
	self.updateBudget(networkJwtPath, func(budget *identityRecoveryBudget, now time.Time) bool {
		if _, ok := budget.Slots[name]; !ok {
			return false
		}
		delete(budget.Slots, name)
		return true
	})
}

// noteResult records what a replacement request taught about the account.
func (self *identityRecovery) noteResult(networkJwtPath string, proxySettings *connect.ProxySettings, err error) {
	key := jwtStoreKey(proxySettings)
	switch {
	case err == nil:
		self.stateLock.Lock()
		self.refusals = 0
		self.rejectedSignIn = ""
		self.rejectedSignInPath = ""
		self.stateLock.Unlock()
		self.noteReplaced(key)
		tlog("[identity] %s: registered a new client identity\n", proxyKeyDisplay(key))
		return
	case clientauth.IsNetworkCredentialRejected(err):
		// Every slot would get the same answer, so no more turns are spent
		// until a new sign-in replaces the file.
		self.stateLock.Lock()
		self.rejectedSignIn = signInDigest(networkJwtPath)
		self.rejectedSignInPath = networkJwtPath
		self.stateLock.Unlock()
		tlog("[identity] the platform rejected the network sign-in; run the auth command, then rejected slots register again\n")
		return
	}
	hold, retryAfter, turnedAway := time.Duration(0), time.Duration(0), false
	// any completed refusal (client limit, session limit) would meet the next
	// slot too
	var refused *clientauth.RegistrationRefusedError
	if clientauth.IsClientLimitRefused(err) || errors.As(err, &refused) {
		turnedAway = true
	}
	var status *connect.HttpStatusError
	var limited *connect.HttpRateLimitedError
	if errors.As(err, &limited) {
		turnedAway, retryAfter = true, limited.RetryAfter
	} else if errors.As(err, &status) && (status.StatusCode == 429 || status.RetryAfter > 0) {
		turnedAway, retryAfter = true, status.RetryAfter
	}
	if turnedAway {
		// a short first hold, doubled while the platform keeps refusing; a
		// longer wait that the platform asks for wins
		self.stateLock.Lock()
		hold = min(self.refusedHold<<min(self.refusals, 8), self.refusedHoldMax)
		self.refusals++
		self.stateLock.Unlock()
		hold = max(hold, retryAfter)
	}
	if hold <= 0 {
		tlog("[identity] %s: could not register a new client identity; the slot tries again later: %v\n", proxyKeyDisplay(key), err)
		return
	}
	// kept in memory too, in case the budget cannot be written
	self.stateLock.Lock()
	self.holdUntil = self.now().Add(hold)
	self.stateLock.Unlock()
	self.updateBudget(networkJwtPath, func(budget *identityRecoveryBudget, now time.Time) bool {
		if until := now.Add(hold); until.After(budget.Hold) {
			budget.Hold = until
		}
		if until := now.Add(hold); until.After(budget.Next) {
			budget.Next = until
		}
		return true
	})
	tlog("[identity] the platform refused a new client (limit or rate limit); no slot asks again for %s\n", formatDuration(hold))
}

func (self *identityRecovery) signInRejected(networkJwtPath string) bool {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return self.signInRejectedLocked(networkJwtPath)
}

// signInRejectedLocked is signInRejected under stateLock. A changed credential
// spends the rejection, so the recovery gate and the progress line read one
// state.
func (self *identityRecovery) signInRejectedLocked(networkJwtPath string) bool {
	if self.rejectedSignIn == "" {
		return false
	}
	if self.rejectedSignIn != signInDigest(networkJwtPath) {
		self.rejectedSignIn = ""
		self.rejectedSignInPath = ""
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
	if len(self.rejected) == 0 {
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
		left := time.Duration(remaining)*pace + max(0, self.holdUntil.Sub(now))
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
	sum := sha256.Sum256([]byte(strings.TrimSpace(string(raw))))
	return hex.EncodeToString(sum[:])
}

func recoveryJitter(window time.Duration) time.Duration {
	if window <= 0 {
		return 0
	}
	return rand.N(window)
}
