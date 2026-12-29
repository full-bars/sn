package miner

import (
	"errors"
	"fmt"
	"io"
	"net/netip"
	"os"
	"slices"
	"strings"
	"sync"

	"github.com/urnetwork/connect"
	"github.com/urnetwork/connect/extender"
)

const (
	extenderSecretsEnv         = "URNETWORK_EXTENDER_SECRETS"
	extenderSecretsFileEnv     = "URNETWORK_EXTENDER_SECRETS_FILE"
	extenderSecretsFileName    = ".provider.extender.secrets"
	extenderSecretsMaxFileSize = 64 * 1024

	privateExtenderFileName   = ".provider.extender.private"
	privateExtenderFileEnv    = "URNETWORK_PRIVATE_EXTENDER_FILE"
	privateExtenderAddressEnv = "URNETWORK_PRIVATE_EXTENDER_ADDRESS"
	privateExtenderSecretEnv  = "URNETWORK_PRIVATE_EXTENDER_SECRET"
	privateExtendersEnv       = "URNETWORK_PRIVATE_EXTENDERS"
)

func parseExtenderSecretsLines(raw string) []string {
	var out []string
	seen := map[string]struct{}{}
	for _, line := range strings.Split(raw, "\n") {
		s := strings.TrimSpace(line)
		if s == "" || strings.HasPrefix(s, "#") {
			continue
		}
		if _, dup := seen[s]; dup {
			continue
		}
		seen[s] = struct{}{}
		out = append(out, s)
	}
	return out
}

func parseExtenderSecretsEnv(raw string) []string {
	var out []string
	seen := map[string]struct{}{}
	for _, line := range strings.Split(raw, "\n") {
		for _, part := range strings.Split(line, ",") {
			s := strings.TrimSpace(part)
			if s == "" {
				continue
			}
			if _, dup := seen[s]; dup {
				continue
			}
			seen[s] = struct{}{}
			out = append(out, s)
		}
	}
	return out
}

func readBoundedExtenderSecretFile(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return "", err
	}
	if !info.Mode().IsRegular() {
		return "", fmt.Errorf("not a regular file")
	}
	data, err := io.ReadAll(io.LimitReader(f, extenderSecretsMaxFileSize+1))
	if err != nil {
		return "", err
	}
	if len(data) > extenderSecretsMaxFileSize {
		return "", fmt.Errorf("file exceeds %d byte limit", extenderSecretsMaxFileSize)
	}
	return string(data), nil
}

// loadExtenderAllowedSecrets resolves the extender server's shared secrets.
// Precedence: state file, URNETWORK_EXTENDER_SECRETS_FILE, then
// URNETWORK_EXTENDER_SECRETS. A source that is present but unreadable or empty
// fails closed instead of silently starting an open extender.
func loadExtenderAllowedSecrets(
	environ func(string) string,
	statePath func(string) (string, error),
) ([]string, string, error) {
	if environ == nil {
		environ = os.Getenv
	}
	if statePath != nil {
		if path, err := statePath(extenderSecretsFileName); err == nil && path != "" {
			raw, rerr := readBoundedExtenderSecretFile(path)
			if rerr == nil {
				secrets := parseExtenderSecretsLines(raw)
				if len(secrets) == 0 {
					return nil, "", fmt.Errorf("extender secrets state file contains no secrets; clear it to run an open extender")
				}
				return secrets, "urnet-tools (state file)", nil
			}
			if !errors.Is(rerr, os.ErrNotExist) {
				return nil, "", fmt.Errorf("could not read extender secrets state file: %w", rerr)
			}
		}
	}
	if filePath := strings.TrimSpace(environ(extenderSecretsFileEnv)); filePath != "" {
		raw, err := readBoundedExtenderSecretFile(filePath)
		if err != nil {
			return nil, "", fmt.Errorf("could not read %s: %w", extenderSecretsFileEnv, err)
		}
		secrets := parseExtenderSecretsLines(raw)
		if len(secrets) == 0 {
			return nil, "", fmt.Errorf("%s contains no secrets", extenderSecretsFileEnv)
		}
		return secrets, extenderSecretsFileEnv, nil
	}
	if raw := environ(extenderSecretsEnv); raw != "" {
		secrets := parseExtenderSecretsEnv(raw)
		if len(secrets) == 0 {
			return nil, "", fmt.Errorf("%s is set but contains no secrets", extenderSecretsEnv)
		}
		return secrets, extenderSecretsEnv, nil
	}
	return nil, "", nil
}

func parsePrivateExtenderAddr(raw string) (netip.Addr, error) {
	s := strings.TrimSpace(raw)
	if strings.HasPrefix(s, "[") && strings.HasSuffix(s, "]") {
		s = s[1 : len(s)-1]
	}
	addr, err := netip.ParseAddr(s)
	if err != nil {
		return netip.Addr{}, fmt.Errorf("invalid private extender IP address")
	}
	addr = addr.Unmap()
	if !addr.IsValid() || addr.IsUnspecified() {
		return netip.Addr{}, fmt.Errorf("invalid private extender IP address")
	}
	return addr, nil
}

func parsePrivateExtenderEntry(raw string) (netip.Addr, string, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return netip.Addr{}, "", fmt.Errorf("empty private extender entry")
	}
	var addrPart, secretPart string
	if idx := strings.IndexAny(s, " \t"); idx >= 0 {
		addrPart = s[:idx]
		secretPart = strings.TrimSpace(s[idx+1:])
	} else if idx := strings.IndexByte(s, '='); idx >= 0 {
		addrPart = s[:idx]
		secretPart = strings.TrimSpace(s[idx+1:])
	} else {
		return netip.Addr{}, "", fmt.Errorf("private extender entry must have format '<ip> <secret>' or '<ip>=<secret>'")
	}
	addr, err := parsePrivateExtenderAddr(addrPart)
	if err != nil {
		return netip.Addr{}, "", err
	}
	if secretPart == "" {
		return netip.Addr{}, "", fmt.Errorf("private extender entry is missing a secret")
	}
	return addr, secretPart, nil
}

func parsePrivateExtenderLines(raw string) (map[netip.Addr]string, error) {
	out := map[netip.Addr]string{}
	for lineNo, line := range strings.Split(raw, "\n") {
		s := strings.TrimSpace(line)
		if s == "" || strings.HasPrefix(s, "#") {
			continue
		}
		addr, secret, err := parsePrivateExtenderEntry(s)
		if err != nil {
			return nil, fmt.Errorf("line %d: %w", lineNo+1, err)
		}
		out[addr] = secret
	}
	return out, nil
}

func parsePrivateExtendersEnv(raw string) (map[netip.Addr]string, error) {
	out := map[netip.Addr]string{}
	entryNo := 0
	for _, line := range strings.Split(raw, "\n") {
		for _, part := range strings.Split(line, ",") {
			s := strings.TrimSpace(part)
			if s == "" {
				continue
			}
			entryNo++
			addr, secret, err := parsePrivateExtenderEntry(s)
			if err != nil {
				return nil, fmt.Errorf("entry %d: %w", entryNo, err)
			}
			out[addr] = secret
		}
	}
	return out, nil
}

// loadPrivateExtenders resolves the client-side private extender override.
// Precedence: state file, URNETWORK_PRIVATE_EXTENDER_FILE, address+secret env,
// then URNETWORK_PRIVATE_EXTENDERS. Errors never echo secret values.
func loadPrivateExtenders(
	environ func(string) string,
	statePath func(string) (string, error),
) (map[netip.Addr]string, string, error) {
	if environ == nil {
		environ = os.Getenv
	}
	if statePath != nil {
		if path, err := statePath(privateExtenderFileName); err == nil && path != "" {
			raw, rerr := readBoundedExtenderSecretFile(path)
			if rerr == nil {
				entries, perr := parsePrivateExtenderLines(raw)
				if perr != nil {
					return nil, "", fmt.Errorf("private extender state file: %w", perr)
				}
				if len(entries) == 0 {
					return nil, "", fmt.Errorf("private extender state file contains no entries")
				}
				return entries, "urnet-tools (state file)", nil
			}
			if !errors.Is(rerr, os.ErrNotExist) {
				return nil, "", fmt.Errorf("could not read private extender state file: %w", rerr)
			}
		}
	}
	if filePath := strings.TrimSpace(environ(privateExtenderFileEnv)); filePath != "" {
		raw, err := readBoundedExtenderSecretFile(filePath)
		if err != nil {
			return nil, "", fmt.Errorf("could not read %s: %w", privateExtenderFileEnv, err)
		}
		entries, err := parsePrivateExtenderLines(raw)
		if err != nil {
			return nil, "", fmt.Errorf("%s: %w", privateExtenderFileEnv, err)
		}
		if len(entries) == 0 {
			return nil, "", fmt.Errorf("%s contains no entries", privateExtenderFileEnv)
		}
		return entries, privateExtenderFileEnv, nil
	}
	addrRaw := strings.TrimSpace(environ(privateExtenderAddressEnv))
	secretRaw := strings.TrimSpace(environ(privateExtenderSecretEnv))
	if addrRaw != "" || secretRaw != "" {
		if addrRaw == "" {
			return nil, "", fmt.Errorf("%s is set without %s", privateExtenderSecretEnv, privateExtenderAddressEnv)
		}
		if secretRaw == "" {
			return nil, "", fmt.Errorf("%s is set without %s", privateExtenderAddressEnv, privateExtenderSecretEnv)
		}
		addr, err := parsePrivateExtenderAddr(addrRaw)
		if err != nil {
			return nil, "", fmt.Errorf("%s: %w", privateExtenderAddressEnv, err)
		}
		return map[netip.Addr]string{addr: secretRaw}, privateExtenderAddressEnv, nil
	}
	if raw := environ(privateExtendersEnv); raw != "" {
		entries, err := parsePrivateExtendersEnv(raw)
		if err != nil {
			return nil, "", fmt.Errorf("%s: %w", privateExtendersEnv, err)
		}
		if len(entries) == 0 {
			return nil, "", fmt.Errorf("%s is set but contains no entries", privateExtendersEnv)
		}
		return entries, privateExtendersEnv, nil
	}
	return nil, "", nil
}

var privateExtenderState struct {
	lock         sync.Mutex
	configured   bool
	secrets      []string
	secretSource string
	secretCount  int
	entries      map[netip.Addr]string
	privateSrc   string
}

// configureExtenderPrivate reads the private extender secrets and client
// override at startup. Any configured source that is unreadable or invalid
// fails the start instead of silently running open or on discovery.
func configureExtenderPrivate() error {
	secrets, secretSource, err := loadExtenderAllowedSecrets(os.Getenv, providerStatePath)
	if err != nil {
		return err
	}
	entries, privateSource, err := loadPrivateExtenders(os.Getenv, providerStatePath)
	if err != nil {
		return err
	}
	extender.SetProvidedExtenderSecrets(secrets)
	privateExtenderState.lock.Lock()
	privateExtenderState.configured = true
	privateExtenderState.secrets = slices.Clone(secrets)
	privateExtenderState.secretSource = secretSource
	privateExtenderState.secretCount = len(secrets)
	privateExtenderState.entries = entries
	privateExtenderState.privateSrc = privateSource
	privateExtenderState.lock.Unlock()
	if len(secrets) > 0 {
		importantLogf("🌉 [extender] private mode (%d shared secret(s) from %s): public activation and discovery are skipped\n", len(secrets), secretSource)
	}
	if len(entries) > 0 {
		importantLogf("🌉 [extender] applied private extender override (%d address(es) from %s)\n", len(entries), privateSource)
	}
	return nil
}

func privateExtenderSummary() (secrets int, secretSource string, addrs []string, privateSource string) {
	privateExtenderState.lock.Lock()
	defer privateExtenderState.lock.Unlock()
	secrets = privateExtenderState.secretCount
	secretSource = privateExtenderState.secretSource
	privateSource = privateExtenderState.privateSrc
	for addr := range privateExtenderState.entries {
		addrs = append(addrs, addr.String())
	}
	slices.Sort(addrs)
	return
}

// extenderPrivateMode reports whether this provider configured shared secrets
// and its extender role must therefore skip the public surface (activation,
// discovery, gossip and webrtc).
func extenderPrivateMode() bool {
	privateExtenderState.lock.Lock()
	defer privateExtenderState.lock.Unlock()
	return 0 < len(privateExtenderState.secrets)
}

// applyPrivateExtendersToSettings routes a direct slot through the operator's
// private extenders by exact endpoint. It returns an error if the configured
// override cannot be respected.
func applyPrivateExtendersToSettings(settings *connect.ClientStrategySettings) error {
	privateExtenderState.lock.Lock()
	entries := make(map[netip.Addr]string, len(privateExtenderState.entries))
	for addr, secret := range privateExtenderState.entries {
		entries[addr] = secret
	}
	privateExtenderState.lock.Unlock()
	if len(entries) == 0 {
		return nil
	}
	settings.DisableExtenderNetwork = true
	addresses := make([]netip.Addr, 0, len(entries))
	for addr := range entries {
		addresses = append(addresses, addr)
	}
	slices.SortFunc(addresses, func(a, b netip.Addr) int {
		return strings.Compare(a.String(), b.String())
	})
	for _, addr := range addresses {
		secret := entries[addr]
		ipVersion := 4
		if addr.Is6() {
			ipVersion = 6
		}
		_ = ipVersion
		for _, carrier := range []string{connect.ExtenderCarrierTcp, connect.ExtenderCarrierQuic, connect.ExtenderCarrierDns} {
			connectMode, ok := connect.ExtenderConnectModeForCarrier(carrier)
			if !ok {
				continue
			}
			profile := connect.ExtenderProfile{
				ConnectMode: connectMode,
				ServerName:  addr.String(),
			}
			var dnsPorts []int
			switch connectMode {
			case connect.ExtenderConnectModeTcpTls:
				profile.Port = connect.ExtenderTcpPort
			case connect.ExtenderConnectModeQuic:
				profile.Port = connect.ExtenderQuicPort
			case connect.ExtenderConnectModeDns:
				profile.Port = connect.ExtenderDnsPort
				profile.DnsTld = connect.DefaultExtenderDnsTld
				dnsPorts = []int{connect.ExtenderDnsPort}
			default:
				continue
			}
			settings.ExtenderConfigs = append(settings.ExtenderConfigs, &connect.ExtenderConfig{
				Profile:  profile,
				Ip:       addr,
				Secret:   secret,
				DnsPorts: dnsPorts,
			})
		}
	}
	return nil
}

func reloadExtenderSecretsFromDisk() error {
	secrets, source, err := loadExtenderAllowedSecrets(os.Getenv, providerStatePath)
	if err != nil {
		return err
	}
	extender.SetProvidedExtenderSecrets(secrets)
	privateExtenderState.lock.Lock()
	privateExtenderState.secrets = slices.Clone(secrets)
	privateExtenderState.secretSource = source
	privateExtenderState.secretCount = len(secrets)
	privateExtenderState.lock.Unlock()
	return nil
}

func reloadPrivateExtendersFromDisk() error {
	entries, source, err := loadPrivateExtenders(os.Getenv, providerStatePath)
	if err != nil {
		return err
	}
	privateExtenderState.lock.Lock()
	privateExtenderState.entries = entries
	privateExtenderState.privateSrc = source
	privateExtenderState.lock.Unlock()
	return nil
}
