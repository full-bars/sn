package miner

import (
	"context"
	"path/filepath"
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

// removalRouteTable maps a slot credential file name to the proxy its removal
// check must dial through. The direct slot is not in the table: it uses the
// host's own egress only while the operator has direct on.
type removalRouteTable struct {
	mu      sync.RWMutex
	proxies map[string]*connect.ProxySettings
}

func newRemovalRouteTable() *removalRouteTable {
	return &removalRouteTable{proxies: map[string]*connect.ProxySettings{}}
}

// remember records every proxy the run has configured. Routes are kept for
// the run, so a slot that is draining after removal can still confirm its
// deletion over the path it used.
func (self *removalRouteTable) remember(identities providerSlotIdentities, providers []*connect.ProxySettings) {
	self.mu.Lock()
	defer self.mu.Unlock()
	for _, settings := range providers {
		if settings == nil {
			continue
		}
		self.proxies[providerClientJwtName(identities, settings)] = settings
	}
}

// routeFor reports the proxy a slot credential must use (nil for a direct slot
// with direct on) and whether any route may be used at all. A slot whose proxy
// is unknown, or the direct slot with direct off, has no route: the check must
// not fall back to the host address.
func (self *removalRouteTable) routeFor(clientPath string) (*connect.ProxySettings, bool) {
	name := filepath.Base(clientPath)
	if name == ".provider.jwt" {
		if !isDirectEnabled() {
			return nil, false
		}
		return nil, true
	}
	self.mu.RLock()
	settings, ok := self.proxies[name]
	self.mu.RUnlock()
	if !ok || settings == nil {
		return nil, false
	}
	return settings, true
}

// newRemovalCheck asks the platform, with the network sign-in, to reissue the
// saved client. Only the exact "does not exist" answer confirms the removal.
// Every other answer, an error included, keeps the credential.
func newRemovalCheck(run context.Context, apiUrl, networkJwtPath string, routeFor func(string) (*connect.ProxySettings, bool)) func(context.Context, string) bool {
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
			if routeFor == nil {
				return false
			}
			proxy, ok := routeFor(path)
			if !ok {
				return false
			}
			settings := connect.DefaultClientStrategySettings()
			settings.ProxySettings = proxy
			strategy := connect.NewClientStrategy(checkCtx, settings)
			defer strategy.Close()
			api := sdk.NewApi(checkCtx, strategy, apiUrl)
			defer api.Close()
			api.SetByJwt(networkJwt)
			reissueId, err := sdk.ParseId(clientId.String())
			if err != nil {
				return false
			}
			result, err := api.AuthNetworkClientSyncWithContext(connect.WithSinglePostAttempt(checkCtx), &sdk.AuthNetworkClientArgs{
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
