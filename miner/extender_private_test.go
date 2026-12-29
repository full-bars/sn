package miner

import (
	"net/netip"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/urnetwork/connect"
	"github.com/urnetwork/connect/extender"
)

func TestLoadExtenderAllowedSecretsPrecedenceAndFailClosed(t *testing.T) {
	dir := t.TempDir()
	stateFile := filepath.Join(dir, extenderSecretsFileName)
	if err := os.WriteFile(stateFile, []byte("# comment\nstate-secret\nstate-secret\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	env := map[string]string{
		extenderSecretsEnv:     "env-a, env-b",
		extenderSecretsFileEnv: filepath.Join(dir, "missing"),
	}
	secrets, source, err := loadExtenderAllowedSecrets(func(k string) string { return env[k] }, func(name string) (string, error) {
		if name == extenderSecretsFileName {
			return stateFile, nil
		}
		return "", os.ErrNotExist
	})
	if err != nil || len(secrets) != 1 || secrets[0] != "state-secret" || source != "urnet-tools (state file)" {
		t.Fatalf("state file: secrets=%v source=%q err=%v", secrets, source, err)
	}
	if err := os.WriteFile(stateFile, []byte("# empty\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, _, err := loadExtenderAllowedSecrets(func(k string) string { return env[k] }, func(name string) (string, error) {
		return stateFile, nil
	}); err == nil {
		t.Fatal("an empty secrets state file must fail closed")
	}
	delete(env, extenderSecretsFileEnv)
	secrets, source, err = loadExtenderAllowedSecrets(func(k string) string { return env[k] }, nil)
	if err != nil || len(secrets) != 2 || secrets[0] != "env-a" || secrets[1] != "env-b" || source != extenderSecretsEnv {
		t.Fatalf("env: secrets=%v source=%q err=%v", secrets, source, err)
	}
	env[extenderSecretsEnv] = " , "
	if _, _, err := loadExtenderAllowedSecrets(func(k string) string { return env[k] }, nil); err == nil {
		t.Fatal("an empty secrets env must fail closed")
	}
}

func TestLoadPrivateExtendersSourcesAndErrors(t *testing.T) {
	dir := t.TempDir()
	stateFile := filepath.Join(dir, privateExtenderFileName)
	if err := os.WriteFile(stateFile, []byte("198.51.100.7=secret-a\n[2001:db8::7] secret-b\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	env := map[string]string{privateExtendersEnv: "192.0.2.9=secret-c,192.0.2.10 secret-d"}
	entries, source, err := loadPrivateExtenders(func(k string) string { return env[k] }, func(name string) (string, error) {
		if name == privateExtenderFileName {
			return stateFile, nil
		}
		return "", os.ErrNotExist
	})
	if err != nil || len(entries) != 2 || source != "urnet-tools (state file)" {
		t.Fatalf("state file: entries=%v source=%q err=%v", entries, source, err)
	}
	if entries[netip.MustParseAddr("198.51.100.7")] != "secret-a" || entries[netip.MustParseAddr("2001:db8::7")] != "secret-b" {
		t.Fatalf("entries = %v", entries)
	}
	entries, source, err = loadPrivateExtenders(func(k string) string { return env[k] }, nil)
	if err != nil || len(entries) != 2 || source != privateExtendersEnv {
		t.Fatalf("env: entries=%v source=%q err=%v", entries, source, err)
	}
	env = map[string]string{privateExtenderAddressEnv: "192.0.2.1"}
	if _, _, err := loadPrivateExtenders(func(k string) string { return env[k] }, nil); err == nil || strings.Contains(err.Error(), "secret") && strings.Contains(err.Error(), "192.0.2.1") {
		// the error names the missing secret variable, never a secret value
	} else if err == nil {
		t.Fatal("address without secret must fail")
	}
	env = map[string]string{privateExtendersEnv: "not-an-address=topsecret"}
	if _, _, err := loadPrivateExtenders(func(k string) string { return env[k] }, nil); err == nil || strings.Contains(err.Error(), "topsecret") {
		t.Fatalf("invalid env error = %v", err)
	}
}

func TestConfigureExtenderPrivateRegistersSecretsAndDirectOverride(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("URNETWORK_STATE_DIR", dir)
	t.Setenv(extenderSecretsEnv, "shared-secret")
	t.Setenv(privateExtendersEnv, "198.51.100.7=override-secret")
	t.Cleanup(func() { extender.SetProvidedExtenderSecrets(nil) })
	if err := configureExtenderPrivate(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		extender.SetProvidedExtenderSecrets(nil)
		privateExtenderState.lock.Lock()
		privateExtenderState.entries = nil
		privateExtenderState.secrets = nil
		privateExtenderState.secretCount = 0
		privateExtenderState.secretSource = ""
		privateExtenderState.lock.Unlock()
	})
	count, source, addrs, privateSource := privateExtenderSummary()
	if count != 1 || source != extenderSecretsEnv || len(addrs) != 1 || addrs[0] != "198.51.100.7" || privateSource != privateExtendersEnv {
		t.Fatalf("summary count=%d source=%q addrs=%v privateSource=%q", count, source, addrs, privateSource)
	}
	if !ProviderDeviceSettings([32]byte{}).ProvideExtenderPrivate {
		t.Fatal("shared secrets did not set the extender private sdk setting")
	}
	settings := connect.DefaultClientStrategySettings()
	if err := applyPrivateExtendersToSettings(settings); err != nil {
		t.Fatal(err)
	}
	if !settings.DisableExtenderNetwork || len(settings.ExtenderConfigs) != 3 {
		t.Fatalf("direct settings: disable=%t configs=%d", settings.DisableExtenderNetwork, len(settings.ExtenderConfigs))
	}
	for _, cfg := range settings.ExtenderConfigs {
		if cfg.Ip != netip.MustParseAddr("198.51.100.7") || cfg.Secret != "override-secret" {
			t.Fatalf("config = %+v", cfg)
		}
	}
}

// The sdk's private setting follows the configured secrets: set when shared
// secrets are configured, clear when none are.
func TestProviderDeviceSettingsExtenderPrivateFollowsSecrets(t *testing.T) {
	privateExtenderState.lock.Lock()
	previous := slices.Clone(privateExtenderState.secrets)
	privateExtenderState.secrets = nil
	privateExtenderState.lock.Unlock()
	t.Cleanup(func() {
		privateExtenderState.lock.Lock()
		privateExtenderState.secrets = previous
		privateExtenderState.lock.Unlock()
	})
	if ProviderDeviceSettings([32]byte{}).ProvideExtenderPrivate {
		t.Fatal("no secrets still set the extender private sdk setting")
	}
	privateExtenderState.lock.Lock()
	privateExtenderState.secrets = []string{"shared-secret"}
	privateExtenderState.lock.Unlock()
	if !ProviderDeviceSettings([32]byte{}).ProvideExtenderPrivate {
		t.Fatal("shared secrets did not set the extender private sdk setting")
	}
}
