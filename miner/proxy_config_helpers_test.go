package miner

import "github.com/urnetwork/connect"

// Seeding and inspection helpers for tests that do not test failures.

func readProxyConfig() *ProxyConfig {
	proxyConfig, err := loadProxyConfig()
	if err != nil {
		panic(err)
	}
	return proxyConfig
}

func writeProxyConfig(proxyConfig *ProxyConfig) {
	if err := saveProxyConfig(proxyConfig); err != nil {
		panic(err)
	}
}

func readProxySettingsLegacy() []*connect.ProxySettings {
	settings, err := loadProxySettingsLegacy()
	if err != nil {
		panic(err)
	}
	return settings
}
