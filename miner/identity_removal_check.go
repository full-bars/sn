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
func newRemovalCheck(ctx context.Context, apiUrl, networkJwtPath string) func(string) bool {
	var lock sync.Mutex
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
