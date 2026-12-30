package urnettools

// Saved proxy logins for the doctor's held-proxy tests. The provider stores
// its internal proxy list in <state dir>/proxy as {"auths": {...}, "servers":
// {...}} (miner/run.go), and an external --proxy_file list in the path
// proxy.state records as "source". The doctor only reads these files to get a
// login for a held proxy; it never writes them and never prints or marshals a
// password.

import (
	"encoding/json"
	"net"
	"net/netip"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
)

// doctorParseProxyAddress mirrors the provider's parseProxyAddress with no
// auths (miner/run.go, parseProxyEntry). Accepted forms: host:port,
// host:port:user:password, the same two with a bracketed IPv6 host, and a
// userinfo form in front of the address (user:password@host:port, with or
// without a scheme). Anything still holding a credential after every form is
// rejected (every field empty).
func doctorParseProxyAddress(proxyAddress string) (address string, user string, password string) {
	proxyAddress = strings.TrimSpace(proxyAddress)
	for i := strings.LastIndex(proxyAddress, "@"); 0 <= i; i = strings.LastIndex(proxyAddress[:i], "@") {
		if doctorValidProxyAddress(proxyAddress[i+1:]) {
			userinfo := proxyAddress[:i]
			address = proxyAddress[i+1:]
			if j := strings.Index(userinfo, ":"); 0 <= j {
				user, password = userinfo[:j], userinfo[j+1:]
			}
			break
		}
	}
	if address == "" {
		if n := doctorProxyAddressLen(proxyAddress); 0 < n && n < len(proxyAddress) && proxyAddress[n] == ':' {
			rest := proxyAddress[n+1:]
			if i := strings.Index(rest, ":"); 0 <= i {
				address, user, password = proxyAddress[:n], rest[:i], rest[i+1:]
			}
		}
	}
	if address == "" {
		address = proxyAddress
	}
	if strings.Contains(address, "@") {
		return "", "", ""
	}
	return
}

// doctorProxyAddressLen returns the end of a leading host:port, or 0 when the
// text does not start with one. A bracketed IPv6 host is one address, not
// fields. Mirrors the provider's proxyAddressLen.
func doctorProxyAddressLen(value string) int {
	hostEnd := 0
	if strings.HasPrefix(value, "[") {
		i := strings.Index(value, "]")
		if i < 0 {
			return 0
		}
		hostEnd = i + 1
	} else {
		i := strings.Index(value, ":")
		if i <= 0 {
			return 0
		}
		hostEnd = i
	}
	if len(value) <= hostEnd || value[hostEnd] != ':' {
		return 0
	}
	portEnd := hostEnd + 1
	for portEnd < len(value) && '0' <= value[portEnd] && value[portEnd] <= '9' {
		portEnd++
	}
	if portEnd == hostEnd+1 {
		return 0
	}
	return portEnd
}

func doctorValidProxyAddress(value string) bool {
	return doctorProxyAddressLen(value) == len(value)
}

func doctorIsDigits(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}

// doctorProxyLogin is one stored login. It is only ever handed to the SOCKS5
// handshake, never printed or marshaled.
type doctorProxyLogin struct {
	User     string
	Password string
}

// doctorProxyFileCreds holds the logins from the provider's proxy files,
// keyed by the bare proxy address. Several entries can share an address with
// different logins (two accounts behind one gateway), so a lookup by address
// alone never picks one of them.
type doctorProxyFileCreds struct {
	byAddr map[string][]doctorProxyLogin
}

func (c *doctorProxyFileCreds) add(addr, user, password string) {
	if addr == "" {
		return
	}
	if c.byAddr == nil {
		c.byAddr = map[string][]doctorProxyLogin{}
	}
	for _, existing := range c.byAddr[addr] {
		if existing.User == user && existing.Password == password {
			return
		}
	}
	c.byAddr[addr] = append(c.byAddr[addr], doctorProxyLogin{User: user, Password: password})
}

func (c *doctorProxyFileCreds) sort() {
	for addr := range c.byAddr {
		logins := c.byAddr[addr]
		sort.Slice(logins, func(i, j int) bool {
			if logins[i].User != logins[j].User {
				return logins[i].User < logins[j].User
			}
			return logins[i].Password < logins[j].Password
		})
		c.byAddr[addr] = logins
	}
}

// lookup returns the login for addr. When user is known the login must match
// that user as well as the address. Without a user, the address is only used
// when every stored entry for it is the same login, so a shared address never
// hands over the wrong account.
func (c *doctorProxyFileCreds) lookup(addr, user string) (string, string, bool) {
	if c == nil {
		return "", "", false
	}
	logins := c.byAddr[addr]
	if len(logins) == 0 {
		return "", "", false
	}
	if user != "" {
		for _, l := range logins {
			if l.User == user {
				return l.User, l.Password, true
			}
		}
		return "", "", false
	}
	first := logins[0]
	for _, l := range logins[1:] {
		if l.User != first.User || l.Password != first.Password {
			return "", "", false
		}
	}
	if first.User == "" && first.Password == "" {
		return "", "", false
	}
	return first.User, first.Password, true
}

// readDoctorProxyConfig reads the provider's internal proxy config
// (<state dir>/proxy). A missing, unreadable or damaged file yields nil: the
// doctor still reports what it can from proxy.state and proxy_url.json.
func readDoctorProxyConfig(path string) *doctorProxyFileCreds {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil
	}
	var cfg struct {
		Auths map[string]*struct {
			User     string `json:"user"`
			Password string `json:"password"`
		} `json:"auths"`
		Servers map[string]string `json:"servers"`
	}
	if json.Unmarshal(b, &cfg) != nil || len(cfg.Servers) == 0 {
		return nil
	}
	keys := make([]string, 0, len(cfg.Servers))
	for key := range cfg.Servers {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	creds := &doctorProxyFileCreds{}
	for _, serverEntry := range keys {
		addr, user, password := doctorParseProxyAddress(serverEntry)
		if addr == "" {
			// The provider rejects this entry the same way.
			continue
		}
		authKey := cfg.Servers[serverEntry]
		if auth := cfg.Auths[authKey]; auth != nil {
			user, password = auth.User, auth.Password
		}
		creds.add(addr, user, password)
	}
	creds.sort()
	return creds
}

// readDoctorProxySourceFile reads the external --proxy_file list the provider
// records as proxy.state "source". Its lines are host:port:user:pass (or
// [v6]:port:user:pass); blank lines and comments are skipped, and an invalid
// line owns nothing.
func readDoctorProxySourceFile(path string) *doctorProxyFileCreds {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil
	}
	creds := &doctorProxyFileCreds{}
	for _, line := range strings.Split(string(b), "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		var host string
		var fields []string
		if strings.HasPrefix(line, "[") {
			end := strings.IndexByte(line, ']')
			if end < 0 || end+1 >= len(line) || line[end+1] != ':' {
				continue
			}
			host = line[1:end]
			if ip, err := netip.ParseAddr(host); err != nil || !ip.Is6() {
				continue
			}
			fields = strings.Split(line[end+2:], ":")
		} else {
			parts := strings.Split(line, ":")
			if len(parts) == 0 {
				continue
			}
			host, fields = parts[0], parts[1:]
		}
		if len(fields) != 3 {
			continue
		}
		port := fields[0]
		if host == "" || strings.TrimSpace(host) != host || strings.ContainsAny(host, " \t\r\n[]@/\\?#") {
			continue
		}
		if port == "" || !doctorIsDigits(port) {
			continue
		}
		if n, err := strconv.Atoi(port); err != nil || n < 1 || n > 65535 {
			continue
		}
		if fields[1] == "" || fields[2] == "" {
			continue
		}
		creds.add(net.JoinHostPort(host, port), fields[1], fields[2])
	}
	if len(creds.byAddr) == 0 {
		return nil
	}
	creds.sort()
	return creds
}

// readDoctorHeldProxyCreds loads every saved proxy login the doctor can use:
// the internal <state dir>/proxy config and, when proxy.state names one, the
// external --proxy_file list.
func readDoctorHeldProxyCreds(stateDir string, state *doctorProxyState) *doctorProxyFileCreds {
	creds := readDoctorProxyConfig(filepath.Join(stateDir, "proxy"))
	var sourceCreds *doctorProxyFileCreds
	if state != nil && state.Source != "" {
		sourceCreds = readDoctorProxySourceFile(state.Source)
	}
	if sourceCreds == nil {
		return creds
	}
	if creds == nil {
		return sourceCreds
	}
	for addr, logins := range sourceCreds.byAddr {
		for _, l := range logins {
			creds.add(addr, l.User, l.Password)
		}
	}
	creds.sort()
	return creds
}
