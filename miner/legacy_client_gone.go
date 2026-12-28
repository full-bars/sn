package miner

// A slot with an identity saved by 3.23-fix may hold a client the operator
// still owns, so it gets no replacement client without
// --allow-client-registration. The one exception is a saved client that the
// platform says does not exist: there is nothing left to keep, and the slot
// registers a new one. The saved entry is backed up first. Every other answer
// keeps the slot held, and it asks again later.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"math/rand/v2"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/urnetwork/connect"

	"github.com/urfoundation/sn/clientauth"
)

var errSavedClientExists = errors.New("the saved client still exists")

// legacyClientGoneCheck is shared by all slots of one run.
type legacyClientGoneCheck struct {
	// one request at a time, spaced, so thousands of held slots stay a
	// bounded request rate
	turn    chan struct{}
	spacing time.Duration
	retry   *providerRegistrationRetrySettings
	// ask returns nil only when the platform says the client does not exist
	ask   func(ctx context.Context, apiUrl, networkJwt string, clientId connect.Id, strategy *connect.ClientStrategy) error
	after func(time.Duration) <-chan time.Time
}

func newLegacyClientGoneCheck() *legacyClientGoneCheck {
	return &legacyClientGoneCheck{
		turn:    make(chan struct{}, 1),
		spacing: clientGoneSpacing,
		retry:   &providerRegistrationRetrySettings{BaseDelay: 5 * time.Minute, MaxDelay: 6 * time.Hour},
		ask:     askSavedClientGone,
		after:   time.After,
	}
}

// clientGoneMessage is the server's answer to a reissue for a client that the
// network does not have.
const clientGoneMessage = "Client does not exist."

const clientGoneSpacing = 200 * time.Millisecond

// askSavedClientGone asks for a reissue of the client on the slot's own route.
// A reissued token is discarded.
func askSavedClientGone(ctx context.Context, apiUrl, networkJwt string, clientId connect.Id, strategy *connect.ClientStrategy) error {
	if strategy == nil {
		strategy = connect.NewClientStrategyWithDefaults(ctx)
	}
	api := connect.NewBringYourApi(ctx, strategy, apiUrl)
	api.SetByJwt(networkJwt)
	callback, channel := connect.NewBlockingApiCallback[*connect.AuthNetworkClientResult](ctx)
	api.AuthNetworkClient(newProviderAuthClientArgsForRenewal(minerProviderDescription(), clientId), callback)
	select {
	case <-ctx.Done():
		return ctx.Err()
	case result := <-channel:
		switch {
		case result.Error != nil:
			return result.Error
		case result.Result == nil:
			return errors.New("empty answer")
		case result.Result.ByClientJwt != "":
			return errSavedClientExists
		case result.Result.Error == nil:
			return errors.New("empty answer")
		case result.Result.Error.Message != clientGoneMessage || result.Result.Error.ClientLimitExceeded:
			return fmt.Errorf("refused: %s", result.Result.Error.Message)
		}
		return nil
	}
}

// confirm waits until the platform says the saved client is gone and the saved
// entry is backed up, then returns true. It returns false when the entry can
// never be asked about, or ctx ends.
func (self *legacyClientGoneCheck) confirm(ctx context.Context, apiUrl, networkJwtPath, stateDir string, saved json.RawMessage, strategy *connect.ClientStrategy, display string) bool {
	var entry legacyClientJwtEntry
	if json.Unmarshal(saved, &entry) != nil {
		return false
	}
	// the wait must not keep a sign-in slot from another identity
	hold := proxyAdmissionHoldFrom(ctx)
	hold.release()
	for failures := 0; ; {
		raw, err := os.ReadFile(networkJwtPath)
		if err != nil {
			return false
		}
		networkJwt := strings.TrimSpace(string(raw))
		networkId, err := clientauth.JwtNetworkId(networkJwt)
		// "does not exist" is also the answer about another network's client,
		// so it counts only from the network that owns this one
		clientId, _, ok := legacyEntryIdentity(entry, networkId)
		if err != nil || !ok || jwtClientId(networkJwt) != "" {
			return false
		}

		select {
		case self.turn <- struct{}{}:
		case <-ctx.Done():
			return false
		}
		askCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
		err = self.ask(askCtx, apiUrl, networkJwt, clientId, strategy)
		cancel()
		if 0 < self.spacing {
			select {
			case <-self.after(self.spacing):
			case <-ctx.Done():
			}
		}
		<-self.turn
		if ctx.Err() != nil {
			return false
		}
		if err == nil {
			err = backUpLegacyEntry(stateDir, clientId, saved)
		}
		if err == nil {
			tlog("[identity] %s: the platform says the saved client %s does not exist; registering a new client\n", display, clientId)
			return hold.reacquire(ctx, failures) == nil
		}
		failures++
		wait := providerRegistrationRetryWait(self.retry, failures, rand.Int64N, providerRegistrationRetryAfter(err))
		if failures == 1 {
			tlog("[identity] %s: keeping the saved client %s (%v); asking again in %s and less often after that\n", display, clientId, err, formatDuration(wait))
		}
		select {
		case <-ctx.Done():
			return false
		case <-self.after(wait):
		}
	}
}

// backUpLegacyEntry keeps the saved entry, which the new client's login will
// overwrite in the client store. An existing backup is never replaced.
func backUpLegacyEntry(stateDir string, clientId connect.Id, saved json.RawMessage) error {
	path := filepath.Join(stateDir, ".client_jwts.replaced-"+clientId.String()+".json")
	err := writeLegacyImportNewFile(path, saved)
	if errors.Is(err, fs.ErrExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("back up the saved entry: %w", err)
	}
	return nil
}
