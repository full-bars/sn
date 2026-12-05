//go:build !soaknopublic

package miner

import (
	"testing"

	"github.com/urnetwork/sdk"
)

func TestReleaseBuildProvidesToThePublic(t *testing.T) {
	if got := providerProvideControlMode(); got != sdk.ProvideControlModeAlways {
		t.Fatalf("provide control mode = %v, want always", got)
	}
}
