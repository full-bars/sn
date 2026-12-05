//go:build !soaknopublic

package miner

import "github.com/urnetwork/sdk"

// providerProvideControlMode is how a provider slot offers itself. A provider
// serves the public. Only the churn soak build narrows this
// (provide_control_soak.go).
func providerProvideControlMode() sdk.ProvideControlMode {
	return sdk.ProvideControlModeAlways
}
