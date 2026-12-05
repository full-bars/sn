//go:build soaknopublic

package miner

import "github.com/urnetwork/sdk"

// providerProvideControlMode in the churn soak build serves only the test
// account's own network. The soak compares goroutines and memory before and
// after proxy add and remove. Public clients arriving in between made that
// comparison fail on unchanged code. Never ship a binary built with this tag.
func providerProvideControlMode() sdk.ProvideControlMode {
	return sdk.ProvideControlModeNetwork
}
