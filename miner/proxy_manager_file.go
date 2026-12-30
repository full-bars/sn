package miner

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/urnetwork/connect"
	"golang.org/x/net/proxy"
)

// This file ports the small external-proxy-file helpers of the 3.23-fix v33
// provider (main.go) that the URL pipeline and the dead-proxy removal path need
// on top of the miner's existing internal-config reader (readProxyConfig /
// readProxySettings in run.go).

// internalServerSettings resolves one internal-config server entry
// (Servers[proxyAddress] = authKey) to its ProxySettings: credentials embedded
// in the address form first, then overridden by the Auths entry named by
// authKey. Shared by the reader and the removal path so both derive the same
// identity (ProxySettings.Key()) for an entry.
func internalServerSettings(proxyConfig *ProxyConfig, proxyAddress, authKey string) *connect.ProxySettings {
	address, user, password := parseProxyAddress(proxyAddress)
	proxySettings := &connect.ProxySettings{
		Network: "tcp",
		Address: address,
	}
	if user != "" || password != "" {
		proxySettings.Auth = &proxy.Auth{
			User:     user,
			Password: password,
		}
	}
	if proxyConfig.Auths != nil {
		if proxyAuth, ok := proxyConfig.Auths[authKey]; ok && proxyAuth != nil {
			proxySettings.Auth = &proxy.Auth{
				User:     proxyAuth.User,
				Password: proxyAuth.Password,
			}
		}
	}
	return proxySettings
}

// expandPath expands a leading ~/ or ~\ to the user's home directory
// (v33 main.go expandPath). Any other path is returned unchanged.
func expandPath(p string) string {
	if strings.HasPrefix(p, "~/") || strings.HasPrefix(p, "~\\") {
		if home, err := os.UserHomeDir(); err == nil {
			return filepath.Join(home, p[2:])
		}
	}
	return p
}

// proxyServerForDisplay names a server whose entry was already parsed and
// validated: the address, and whether a user and a password are set.
func proxyServerForDisplay(address, user, password string) string {
	presence := func(value string) string {
		if value == "" {
			return "absent"
		}
		return "present"
	}
	return fmt.Sprintf("%s (user=%s, password=%s)", address, presence(user), presence(password))
}

// redactProxySource returns the redacted representation of a proxy source line:
// scheme (if present), host:port, and whether user and password were present.
//
// Nothing on this path echoes the input. parseProxyAddress hands back the whole
// line as the address when it cannot split one — a non-numeric port is enough —
// so an unparsed line carries its userinfo inside "address", and printing that
// put the password in the log beside "password=absent". The address goes
// through redactProxyLine, which keeps only what follows the last '@', and an
// unparsed line says so instead of implying the credentials were absent.
func redactProxySource(line string) string {
	line = strings.TrimSpace(line)
	scheme := ""
	rest := line
	// A "://" after a ':' or an '@' is part of a credential. Splitting there
	// would print the rest of the password as the address.
	if idx := strings.Index(line, "://"); idx != -1 && !strings.ContainsAny(line[:idx], "@:") {
		scheme = line[:idx]
		rest = line[idx+3:]
	}
	address, user, password := parseProxyAddress(rest)
	unparsed := strings.Contains(rest, "@") && user == "" && password == ""
	address = redactProxyLine(address)
	hasUser := user != ""
	hasPass := password != ""
	uStr := "absent"
	if hasUser {
		uStr = "present"
	}
	pStr := "absent"
	if hasPass {
		pStr = "present"
	}
	if unparsed {
		// The line carries userinfo the parser could not split, so the labels
		// describe the parser's result and not the line: say which is which
		// rather than reporting a credential-bearing line as credential-free.
		uStr = "unparsed"
		pStr = "unparsed"
	}
	if scheme != "" {
		if address != "" {
			return fmt.Sprintf("%s://%s (user=%s, password=%s)", scheme, address, uStr, pStr)
		}
		return fmt.Sprintf("%s://<no address> (user=%s, password=%s)", scheme, uStr, pStr)
	}
	if address != "" {
		return fmt.Sprintf("%s (user=%s, password=%s)", address, uStr, pStr)
	}
	return fmt.Sprintf("<no address> (user=%s, password=%s)", uStr, pStr)
}

// readProxySettingsFromFile reads proxy settings directly from an external file
// where each non-blank, non-comment line is ip:port:user:pass. Entries missing
// credentials are rejected.
// Returns an error if the file itself cannot be read or if the file produced no
// valid entries. Skipped malformed lines are counted and returned alongside the settings.
func readProxySettingsFromFile(path string) ([]*connect.ProxySettings, int, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, 0, fmt.Errorf("could not read proxy file %s: %w", path, err)
	}
	var all []*connect.ProxySettings
	var skipped int
	for _, line := range strings.Split(string(b), "\n") {
		line = strings.TrimSpace(line)
		if line == "" || line[0] == '#' {
			continue
		}
		address, user, password := parseProxyAddress(line)
		if user == "" || password == "" {
			skipped++
			tlog("[proxy] error: proxy %s missing credentials — required format ip:port:user:pass; skipping\n", redactProxySource(line))
			continue
		}
		all = append(all, &connect.ProxySettings{
			Network: "tcp",
			Address: address,
			Auth:    &proxy.Auth{User: user, Password: password},
		})
	}
	if len(all) == 0 {
		return nil, skipped, fmt.Errorf("proxy file %s contained no valid proxies (expected one host:port:user:pass per line)", path)
	}
	if skipped > 0 {
		tlog("[proxy] warning: %s: loaded %d proxies, skipped %s\n", path, len(all), plural(skipped, "malformed line", "malformed lines"))
	}
	return all, skipped, nil
}

// removeKeysFromFile removes the lines whose identity key (address+user) is in
// keys from an external proxy file, atomically.
func removeKeysFromFile(path string, keys []string) error {
	b, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	removeSet := map[string]bool{}
	for _, k := range keys {
		removeSet[k] = true
	}
	var kept []string
	for _, line := range strings.Split(string(b), "\n") {
		trimmed := strings.TrimSpace(line)
		addr, user, _ := parseProxyAddress(trimmed)
		lineKey := (&connect.ProxySettings{Address: addr, Auth: &proxy.Auth{User: user}}).Key()
		if !removeSet[lineKey] {
			kept = append(kept, line)
		}
	}
	content := strings.Join(kept, "\n")
	if len(b) > 0 && b[len(b)-1] == '\n' && (len(content) == 0 || content[len(content)-1] != '\n') {
		content += "\n"
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, []byte(content), 0600); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

// formatDuration renders a delay for log lines: seconds below one minute,
// whole minutes under an hour, then hours and minutes. A delay under a second
// prints "<1s" rather than "0s".
func formatDuration(d time.Duration) string {
	if d < 0 {
		d = 0
	}
	if d < time.Second {
		return "<1s"
	}
	if d < time.Minute {
		return fmt.Sprintf("%ds", int(d/time.Second))
	}
	h := int(d.Hours())
	m := int(d.Minutes()) % 60
	if h == 0 {
		return fmt.Sprintf("%dm", m)
	}
	return fmt.Sprintf("%dh %dm", h, m)
}
