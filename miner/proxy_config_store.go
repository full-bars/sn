package miner

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/urnetwork/connect"
	"golang.org/x/net/proxy"
)

// decodeProxyConfig also refuses what the JSON decoder accepts without an error
// but reads as an empty list: a bare null, a misspelled "servers", and a
// repeated field whose last value erases the first. Every released version
// wrote one object with "auths" and "servers", either of which can be null, and
// the container scripts write {"servers":{}}. Those all load.
func decodeProxyConfig(proxyPath string, b []byte) (*ProxyConfig, error) {
	var proxyConfig ProxyConfig
	if err := json.Unmarshal(b, &proxyConfig); err != nil {
		return nil, proxyConfigDecodeError(proxyPath, err)
	}

	decoder := json.NewDecoder(bytes.NewReader(b))
	if token, err := decoder.Token(); err != nil || token != json.Delim('{') {
		return nil, proxyConfigDamagedError(proxyPath, ": it holds no proxy list")
	}
	seen := map[string]bool{}
	for decoder.More() {
		token, err := decoder.Token()
		if err != nil {
			return nil, proxyConfigDecodeError(proxyPath, err)
		}
		var value json.RawMessage
		if err := decoder.Decode(&value); err != nil {
			return nil, proxyConfigDecodeError(proxyPath, err)
		}
		// the decoder matches field names without regard to case
		name, _ := token.(string)
		field := ""
		for _, known := range []string{"auths", "servers"} {
			if strings.EqualFold(name, known) {
				field = known
			}
		}
		if field == "" {
			// The name is not printed: it can be a misplaced credential.
			proxyConfig.unknownField = true
			continue
		}
		if seen[field] {
			return nil, proxyConfigDamagedError(proxyPath, fmt.Sprintf(": it holds %q twice", field))
		}
		seen[field] = true
	}
	if proxyConfig.unknownField && len(proxyConfig.Servers) == 0 {
		return nil, proxyConfigDamagedError(proxyPath, ": it holds an unknown field and no servers")
	}
	return &proxyConfig, nil
}

func proxyConfigDamagedError(proxyPath, detail string) error {
	return fmt.Errorf("the proxy config %s is damaged%s. It was left unchanged. Repair the file or move it away, then try again", proxyPath, detail)
}

// loadProxyConfigForEdit is loadProxyConfig for a caller that saves the result.
// A field this version does not know would be lost by the save, so it refuses.
func loadProxyConfigForEdit() (*ProxyConfig, error) {
	proxyConfig, err := loadProxyConfig()
	if err != nil {
		return nil, err
	}
	if proxyConfig.unknownField {
		return nil, errors.New("the proxy config in the state folder holds a field this version does not know, and saving would delete it. Nothing was changed. Remove the field, then try again")
	}
	return proxyConfig, nil
}

// The writes of a reset. Tests replace them to fail one store.
var (
	writeClearedProxyState    = writeProxyState
	writeClearedProxyURLState = writeProxyURLState
)

// clearProxyStateStore resets proxy.state, so the next run starts ID assignment
// from 0. The caller holds the proxy lock and proxyStateMu.
func clearProxyStateStore() error {
	state, err := readProxyState()
	if err != nil {
		return err
	}
	state.Proxies = map[string]ProxyEntry{}
	state.NextID = 0
	return writeClearedProxyState(state)
}

// clearProxyURLStore drops the cache and the sources, so fetched proxies do not
// come back after a restart.
func clearProxyURLStore() error {
	urlState, err := readProxyURLState()
	if err != nil {
		return err
	}
	urlState.Cache = map[string]ProxyURLEntry{}
	urlState.Sources = nil
	return writeClearedProxyURLState(urlState)
}

// finishProxyClear reports a reset whose saved proxies are already cleared.
func finishProxyClear(stateErr, urlErr error) error {
	cleared := []string{"the saved proxies"}
	var failures []error
	for _, store := range []struct {
		name string
		err  error
	}{{"proxy.state", stateErr}, {"proxy_url.json", urlErr}} {
		if store.err != nil {
			failures = append(failures, fmt.Errorf("%s not cleared: %w", store.name, store.err))
		} else {
			cleared = append(cleared, store.name)
		}
	}
	if len(failures) == 0 {
		return nil
	}
	return fmt.Errorf("the reset is incomplete. Cleared: %s. Fix the error and run the command again\n%w", strings.Join(cleared, ", "), errors.Join(failures...))
}

// sourceURLForDisplay is a source URL without userinfo, query or path tokens. A
// URL that holds none of them is shown as it is.
func sourceURLForDisplay(raw string) string {
	label := urlSourceLabels([]string{raw})[0]
	for _, scheme := range []string{"https://", "http://"} {
		if strings.TrimSuffix(raw, "/") == scheme+label {
			return raw
		}
	}
	return label
}

// serverAuthRef is a server entry that names an auth key: the proxy address and
// the key name. All entries with one ref use the login of the key, so a ref
// belongs to one proxy identity.
type serverAuthRef struct {
	address string
	authKey string
}

// resolveInternalProxies returns the settings of every server in the internal
// config, and for each identity the sorted names of all auth keys that supply
// its login. A server whose key is null keeps the login in kept, which only the
// running provider still knows. Without one it falls back to the login in the
// entry, or none. The last settings of an identity win, and kept proxies come
// last. A key whose password lost to another entry is not named.
func resolveInternalProxies(proxyConfig *ProxyConfig, kept map[serverAuthRef]*connect.ProxySettings) (all []*connect.ProxySettings, authKeys map[string][]string) {
	type keyedLogin struct {
		settings *connect.ProxySettings
		authKey  string
	}
	var keyed []keyedLogin
	var running []*connect.ProxySettings
	for proxyAddress, authKey := range proxyConfig.Servers {
		settings := internalServerSettings(proxyConfig, proxyAddress, authKey)
		auth, named := proxyConfig.Auths[authKey]
		if named && auth == nil {
			if live := kept[serverAuthRef{settings.Address, authKey}]; live != nil {
				running = append(running, live)
				keyed = append(keyed, keyedLogin{live, authKey})
				continue
			}
			named = false // the fallback login did not come from the key
		}
		all = append(all, settings)
		if named && authKey != "" {
			keyed = append(keyed, keyedLogin{settings, authKey})
		}
	}
	all = append(all, running...)

	winners := make(map[string]*connect.ProxySettings, len(all))
	for _, settings := range all {
		winners[settings.Key()] = settings
	}
	authKeys = map[string][]string{}
	for _, login := range keyed {
		if key := login.settings.Key(); sameProxyCredentials(login.settings, winners[key]) {
			authKeys[key] = append(authKeys[key], login.authKey)
		}
	}
	for key, names := range authKeys {
		slices.Sort(names)
		authKeys[key] = slices.Compact(names)
	}
	return all, authKeys
}

// keptLogins returns the settings of the proxies whose login came from a named
// auth key when the list was last applied (ProxyEntry.AuthKeys). A proxy with
// another origin is never in it, so removing its entry always stops it.
func keptLogins(entries map[string]ProxyEntry, proxies []*connect.ProxySettings) map[serverAuthRef]*connect.ProxySettings {
	kept := map[serverAuthRef]*connect.ProxySettings{}
	for _, settings := range proxies {
		if settings == nil {
			continue
		}
		for _, authKey := range entries[settings.Key()].AuthKeys {
			kept[serverAuthRef{settings.Address, authKey}] = settings
		}
	}
	return kept
}

// keptStateLogins is keptLogins for a reader outside the running pool. It has
// identities only: proxy.state holds no password.
func keptStateLogins(entries map[string]ProxyEntry) map[serverAuthRef]*connect.ProxySettings {
	var tracked []*connect.ProxySettings
	for key := range entries {
		address, user := connect.SplitProxyKey(key)
		settings := &connect.ProxySettings{Network: "tcp", Address: address}
		if user != "" {
			settings.Auth = &proxy.Auth{User: user}
		}
		tracked = append(tracked, settings)
	}
	return keptLogins(entries, tracked)
}

// recordProxyAuthKeys stores the auth key names of the applied list. It clears
// every name that no longer supplies the login, so a proxy that left the list
// cannot be kept later.
func recordProxyAuthKeys(state *ProxyState, authKeys map[string][]string) (changed bool) {
	for key, entry := range state.Proxies {
		if !slices.Equal(entry.AuthKeys, authKeys[key]) {
			entry.AuthKeys = authKeys[key]
			state.Proxies[key] = entry
			changed = true
		}
	}
	return changed
}
