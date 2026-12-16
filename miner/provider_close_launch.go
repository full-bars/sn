// Launch generators and embedded provider owners share the actual device
// settings constructor; the domain also follows actual key publication and
// rotation, without enabling a new processed-registration startup gate.
package miner

import "github.com/urnetwork/sdk"

// Fresh settings preserve sdk defaults and copy only the already owned domain.
// A zero domain retains legacy unsigned close reports and key publication.
// The miner, unlike the apps, also tries udp 53 for its extender's dns
// carrier beside udp 4053 (connect/EXTENDER.md L2): a refused 53 leaves the
// carrier on 4053, and tcp 443 still decides whether the extender runs. And
// unlike the apps it asks the router to forward the extender's ports unless
// URNETWORK_PORT_MAPPING turns that off (S10, port_mapping.go).
func ProviderDeviceSettings(domainHash [32]byte) *sdk.DeviceLocalSettings {
	settings := sdk.DefaultDeviceLocalSettings()
	settings.ClientSettings.ContractManagerSettings.CloseReportDomainHash = domainHash
	settings.ProvideExtenderDnsPrivilegedPort = true
	settings.DefaultProvideExtenderPortMapping = minerPortMappingEnabled()
	// URNETWORK_PROFILE tiers (lowmem/turbo-v4/turbo-v8) are per-provider
	// settings in v33; apply them here, next to every other constructor. The
	// tier's GOGC default is the exception: it is process-wide and installed
	// once at startup by applyStartupMemoryTuning (applyProfileGCPercent).
	applyProfileDeviceSettings(settings)
	return settings
}

// Reads the optional launch artifact once. Both the real CLI and a launcher
// receive the same bounded descriptor/parser result; errors return zero domain.
func ReadProviderCloseReportDomain(path string) ([32]byte, error) {
	return readProviderCloseReportDomain(path)
}
