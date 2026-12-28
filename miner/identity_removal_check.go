package miner

import (
	"context"
	"sync"
	"time"

	"github.com/urnetwork/connect"
	"github.com/urnetwork/sdk"

	"github.com/urfoundation/sn/clientauth"
)

// clientGoneMessage is the server's answer to a reissue for a client that the
// network does not have.
const clientGoneMessage = "Client does not exist."

// clientGoneSpacing keeps a mass rejection from asking all at once.
const clientGoneSpacing = 200 * time.Millisecond

// newRemovalCheck asks the platform, with the network sign-in, to reissue the
// saved client. Only the exact "does not exist" answer confirms the removal.
// Every other answer, an error included, keeps the credential.
func newRemovalCheck(run context.Context, apiUrl, networkJwtPath string) func(context.Context, string) bool {
	var lock sync.Mutex
	sleep := sessionRecoverySleep
	if hooks, ok := run.Value(providerRegistrationHooksKey{}).(providerRegistrationHooks); ok && hooks.confirmationSleep != nil {
		sleep = hooks.confirmationSleep
	}
	return func(ctx context.Context, path string) bool {
		if ctx == nil {
			ctx = run
		}
		return removalCheckWith(ctx, networkJwtPath, sleep, func(networkJwt string, clientId connect.Id) bool {
			lock.Lock()
			defer lock.Unlock()
			select {
			case <-ctx.Done():
				return false
			case <-time.After(clientGoneSpacing):
			}

			checkCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
			defer cancel()
			api := sdk.NewApi(checkCtx, connect.NewClientStrategyWithDefaults(checkCtx), apiUrl)
			defer api.Close()
			api.SetByJwt(networkJwt)
			reissueId, err := sdk.ParseId(clientId.String())
			if err != nil {
				return false
			}
			result, err := api.AuthNetworkClientSyncWithContext(checkCtx, &sdk.AuthNetworkClientArgs{
				ClientId:          reissueId,
				DeviceDescription: "urnetwork provider",
			})
			return err == nil && removalConfirmedBy(result)
		})(path)
	}
}

func removalCheckWith(ctx context.Context, networkJwtPath string, sleep func(context.Context, time.Duration) error, missing func(string, connect.Id) bool) func(string) bool {
	return func(clientPath string) bool {
		token, err := clientauth.ReadToken(clientPath)
		if err != nil {
			// an unreadable or missing file proves nothing about the client
			return false
		}
		clientId, err := clientauth.ClientIdFromJwt(token)
		if err != nil {
			return false
		}
		networkJwt, err := clientauth.ReadToken(networkJwtPath)
		// "does not exist" is also the answer about another network's client,
		// so it counts only from the network that owns this one
		if err != nil || !sameNetworkSignIn(networkJwt, token) {
			return false
		}

		current := func() bool {
			latest, err := clientauth.ReadToken(networkJwtPath)
			saved, readErr := clientauth.ReadToken(clientPath)
			return err == nil && readErr == nil && latest == networkJwt && token == saved && recoveryNetwork(networkJwt, token, clientId, time.Now()) != "" && ctx.Err() == nil && !isHotSwapDraining.Load()
		}
		hold := proxyAdmissionHoldFrom(ctx)
		ask := func() bool {
			if hold.reacquire(ctx, 1) != nil {
				return false
			}
			defer hold.release()
			return current() && missing(networkJwt, clientId)
		}
		if !ask() {
			return false
		}
		if sleep(ctx, identityConfirmationDelay+recoveryJitter(identityConfJitter)) != nil {
			return false
		}
		return ask() && current()
	}
}

// sameNetworkSignIn reports that networkJwt is a network sign-in (not a
// client's) of the network that owns clientJwt.
func sameNetworkSignIn(networkJwt, clientJwt string) bool {
	if _, isClient := clientIdFromClaims(networkJwt); isClient {
		return false
	}
	network, ok := jwtNetworkId(networkJwt)
	owner, ownerOk := jwtNetworkId(clientJwt)
	return ok && ownerOk && network != "" && network == owner
}

func clientIdFromClaims(byJwt string) (string, bool) {
	id := jwtClientId(byJwt)
	return id, id != ""
}

func removalConfirmedBy(result *sdk.AuthNetworkClientResult) bool {
	return result != nil && result.ByClientJwt == "" && result.Error != nil &&
		result.Error.Message == clientGoneMessage && !result.Error.ClientLimitExceeded
}
