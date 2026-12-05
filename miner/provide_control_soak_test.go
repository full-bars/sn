//go:build soaknopublic

package miner

import (
	"testing"

	"github.com/urnetwork/sdk"
)

func TestSoakBuildServesNoPublicClients(t *testing.T) {
	if got := providerProvideControlMode(); got != sdk.ProvideControlModeNetwork {
		t.Fatalf("provide control mode = %v, want network", got)
	}
}
