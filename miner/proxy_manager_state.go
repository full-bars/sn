package miner

import (
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/urnetwork/connect"
)

// This file ports the 3.23-fix v33 provider's proxy.state store (proxy_state.go
// and proxy_id.go): the on-disk record of what the provider is currently
// running, keyed by proxy identity. The fork-only port keeps the v33 file
// format (version 2, identity keys) so state written by a 3.23-fix provider can
// be adopted, and uses the miner's providerStatePath so URNETWORK_STATE_DIR
// keeps working.

// proxyStateMu serializes all proxy.state read-modify-write cycles.
var proxyStateMu sync.Mutex

// proxyStateVersion is bumped whenever ProxyState.Proxies' map key changes
// format. 2 = keyed by proxy identity (ProxySettings.Key(): address, or
// address+user for a shared-gateway proxy like Decodo). Absent or 1 = the
// legacy format, keyed by bare address alone. writeProxyState always stamps
// the current version; a file with no "version" field (or 0/1) unmarshals
// with Version==0, which adoptLegacyProxyState and every reader treat as
// "may contain legacy bare-address keys, never rewrite or drop them
// blindly" - see adoptLegacyProxyState.
const proxyStateVersion = 2

// ProxyState is the on-disk record of what the provider is currently running.
// Written atomically at startup and after each reload.
type ProxyState struct {
	Version   int                   `json:"version,omitempty"`
	Source    string                `json:"source"`     // live source file path ("" = internal config)
	StartedAt time.Time             `json:"started_at"` // provider process start time
	NextID    int                   `json:"next_id"`    // snapshot of counter for display
	Proxies   map[string]ProxyEntry `json:"proxies"`    // identity key -> entry (see proxyStateVersion)
}

// proxyHealthParked is the Health of a proxy proxy audit is holding out.
// It is distinct from "inactive" on purpose: "inactive" means unseen for 7+ days
// and is collected for removal by dead-proxy cleanup and `proxy remove-dead`,
// which edit the operator's proxy file. A parked proxy is resting and comes
// back on its own, so nothing that removes proxies may treat it as dead.
const proxyHealthParked = "parked"

// ProxyEntry records the stable ID and last-known health for one proxy.
// Score/Graded/Failed/LastGraded/LastDecided/Pending mirror the v33 fields so
// the trimmed field set of P1(a) stays format compatible; the P1(c) grading
// sweep is what writes them, and P1(a) only carries them through.
type ProxyEntry struct {
	ID           int    `json:"id"`
	Health       string `json:"health"`                  // "up", "dead", "recently_offline", "offline", "long_offline", "inactive", "parked"
	DownSince    string `json:"down_since,omitempty"`    // RFC3339, set when not up
	Source       string `json:"source,omitempty"`        // "file", "internal", or "url" - where this address was first added from
	AuthFailures int64  `json:"auth_failures,omitempty"` // cumulative auth errors this run
	// AuthKey is the name of the internal-config auth key this proxy's login
	// came from when the list was last applied, or empty. If that key becomes
	// null, only this proxy keeps running (resolveInternalProxies).
	AuthKey string `json:"auth_key,omitempty"`
	// ProxyLegFailures counts platform dials that failed inside this proxy's
	// own connect step (proxy_leg.go). Its own category: a leg failure is not
	// an auth failure and must not drive the auth remedies.
	ProxyLegFailures int64 `json:"proxy_leg_failures,omitempty"`
	// TransportDrops counts platform transport connections this identity had
	// and then lost (proxy_transport_health.go). Its own category for the same
	// reason the provider keeps TransportDrops beside AuthFailures: a relay
	// that dies after authenticating is not a rejected login, and the two need
	// different remedies.
	TransportDrops int64 `json:"transport_drops,omitempty"`

	Score       float64   `json:"score,omitempty"`        // stage-1 table probe result (ok/total), 0 = never graded
	Graded      bool      `json:"graded,omitempty"`       // true once a stage-1 table probe recorded a DECIDABLE result
	Failed      []string  `json:"failed,omitempty"`       // target hostnames that did not answer the last stage-1 pass
	DialMS      int64     `json:"dial_ms,omitempty"`      // median connect cost of the targets that answered, ms
	LastGraded  time.Time `json:"last_graded,omitempty"`  // when the last stage-1 pass ran
	LastDecided time.Time `json:"last_decided,omitempty"` // when the last DECIDABLE stage-1 pass landed
	Pending     bool      `json:"pending,omitempty"`      // reached but not decidable on the last stage-1 pass

	// LastLaunchError says why this proxy is not running, in one short plain
	// sentence, e.g. "launch error: proxy unreachable" or "held by trim cap
	// 33". It is empty for a proxy whose last launch succeeded. Never carries
	// a credential: the writers redact the text (see recordProxyLaunchFailure).
	// Absent from state files written before the field existed.
	LastLaunchError string `json:"last_launch_error,omitempty"`
	// LastLaunchAt is when the launch outcome in LastLaunchError was recorded
	// (RFC3339 UTC): a failure, a successful launch, or a cap that held the
	// proxy out. Empty when no outcome has been recorded yet.
	LastLaunchAt string `json:"last_launch_at,omitempty"`
}

// isDegradedHealth reports whether health belongs to the degraded family
// (recently_offline, offline, long_offline), distinct from up, dead, inactive,
// or parked.
func isDegradedHealth(health string) bool {
	return health == "recently_offline" || health == "offline" || health == "long_offline"
}

func proxyStatePath() (string, error) {
	return providerStatePath("proxy.state")
}

func readProxyState() (*ProxyState, error) {
	path, err := proxyStatePath()
	if err != nil {
		return nil, err
	}
	return readProxyStateFrom(path)
}

// readProxyStateFrom is a pure read: it never stamps, repairs or writes. A
// writer that needs to change the file does so under proxyStateMu and the
// cross-process lock (see runProxyURLCleanupOnce for the down_since stamp).
func readProxyStateFrom(path string) (*ProxyState, error) {
	b, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return &ProxyState{Proxies: map[string]ProxyEntry{}}, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read proxy.state: %w", err)
	}
	var s ProxyState
	if err := json.Unmarshal(b, &s); err != nil {
		return nil, fmt.Errorf("parse proxy.state: %w", err)
	}
	if s.Proxies == nil {
		s.Proxies = map[string]ProxyEntry{}
	}
	return &s, nil
}

func writeProxyState(s *ProxyState) error {
	path, err := proxyStatePath()
	if err != nil {
		return err
	}
	return writeProxyStateTo(path, s)
}

func writeProxyStateTo(path string, s *ProxyState) error {
	// Every write moves the file forward to the current key format, even if
	// it was read as legacy (Version 0/1). adoptLegacyProxyState is what
	// actually migrates entries; this just records that a write in the
	// current format happened, so a reader downstream (or an operator
	// inspecting the file) knows the map keys are identity keys, not bare
	// addresses, from this point on.
	s.Version = proxyStateVersion
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		return err
	}
	b, err := json.Marshal(s)
	if err != nil {
		return err
	}
	f, err := os.CreateTemp(filepath.Dir(path), filepath.Base(path)+".*.tmp")
	if err != nil {
		return err
	}
	tmp := f.Name()
	if _, err := f.Write(b); err != nil {
		f.Close()
		os.Remove(tmp)
		return err
	}
	if err := f.Close(); err != nil {
		os.Remove(tmp)
		return err
	}
	return os.Rename(tmp, path)
}

// adoptLegacyProxyState migrates legacy (bare-address-keyed) entries in
// state.Proxies to the new identity-keyed format (ProxySettings.Key()) for
// every address the given desired settings actually claim right now,
// leaving every other entry untouched - already-migrated, or a legacy
// address with no current claimant (left alone for a later release to age
// out normally, per proxyStateVersion's doc comment).
//
// Idempotent and safe to call on every reload. An address claimed by exactly
// one identity carries its legacy entry over intact; an address claimed by two
// or more identities adopts the legacy entry to the identity with the
// lexicographically smallest Key() - deterministic and stable across restarts.
func adoptLegacyProxyState(state *ProxyState, desired []*connect.ProxySettings) (adopted, split int) {
	byAddress := make(map[string][]*connect.ProxySettings, len(desired))
	for _, s := range desired {
		if s == nil || s.Address == "" {
			continue
		}
		byAddress[s.Address] = append(byAddress[s.Address], s)
	}

	for address, settingsAtAddress := range byAddress {
		legacy, hasLegacy := state.Proxies[address]
		if !hasLegacy {
			continue
		}

		seen := map[string]bool{}
		var keys []string
		for _, s := range settingsAtAddress {
			k := s.Key()
			if !seen[k] {
				seen[k] = true
				keys = append(keys, k)
			}
		}
		sort.Strings(keys)
		winner := keys[0]

		if winner == address {
			// The winning (and, if len(keys)==1, only) identity carries no
			// distinguishing user: its Key() IS the bare address, so the
			// legacy entry is already correctly keyed. Nothing to adopt.
			continue
		}

		delete(state.Proxies, address)
		state.Proxies[winner] = legacy
		adopted++

		if len(keys) > 1 {
			split++
			tlog("[proxy][identity] %s split into %d identities on adoption; %s kept id=%d and history, the rest start fresh\n",
				address, len(keys), proxyKeyDisplay(winner), legacy.ID)
		}
	}
	return adopted, split
}

// proxyKeyDisplay renders a proxy identity key for operator-facing output
// ("addr" for no auth, "addr (user ab***yz)" for a shared-gateway
// identity), never the raw key - Key()'s \x1f separator must never reach a
// log line or terminal verbatim, and the password is never in the key to
// begin with (see ProxySettings.Key()).
//
// The address is shown only when it is a plain host:port. The legacy config
// parser can keep a malformed entry (a URI with userinfo or a token path) as
// the address, so anything else renders masked (first and last character kept)
// instead of leaking.
func proxyKeyDisplay(key string) string {
	address, user := connect.SplitProxyKey(key)
	address = redactedProxyAddress(address)
	if user == "" {
		return address
	}
	return fmt.Sprintf("%s (user %s)", address, obfuscateUser(user))
}

// redactedProxyAddress returns an address that is safe to print: the "direct"
// sentinel or a plain host:port verbatim, and a placeholder for anything else.
// The legacy parser keeps a
// malformed entry (userinfo, token path, trailing parameters) verbatim as the
// address, so a bare Address field is never printed without going through here.
func redactedProxyAddress(address string) string {
	if address == "direct" || plainHostPort(address) {
		return address
	}
	return "<unparsable proxy address>"
}

// plainHostPort reports whether s is a bare host:port that cannot carry
// credentials: a host name, an IPv4 address or an IPv6 literal (bracketed), and
// a decimal port in 1-65535.
func plainHostPort(s string) bool {
	host, port, err := net.SplitHostPort(s)
	return err == nil && proxyHostAllowed(host) && proxyPortAllowed(port)
}

// proxyHostAllowed reports whether host can be shown as a proxy host. A host
// name or an IPv4 address uses letters, digits and . - _ only. A host with a
// colon must be an IPv6 literal without a zone (a zone is free text), so text
// like user:pass between brackets is refused.
func proxyHostAllowed(host string) bool {
	if host == "" {
		return false
	}
	nameChar := func(c rune) bool {
		return 'a' <= c && c <= 'z' || 'A' <= c && c <= 'Z' || '0' <= c && c <= '9' || c == '.' || c == '-' || c == '_'
	}
	if !strings.Contains(host, ":") {
		for _, c := range host {
			if !nameChar(c) {
				return false
			}
		}
		return true
	}
	return net.ParseIP(host) != nil
}

// proxyPortAllowed reports whether port is a decimal port in 1-65535.
func proxyPortAllowed(port string) bool {
	if port == "" || len(port) > 5 {
		return false
	}
	n := 0
	for _, c := range port {
		if c < '0' || c > '9' {
			return false
		}
		n = n*10 + int(c-'0')
	}
	return n >= 1 && n <= 65535
}

// resolveProxyID returns the stable ID for an address.
// Known addresses keep their existing ID; new ones get the next counter value.
func resolveProxyID(state *ProxyState, address string) int {
	if entry, ok := state.Proxies[address]; ok {
		return entry.ID
	}
	id := nextProxyID()
	state.Proxies[address] = ProxyEntry{ID: id}
	return id
}

// tagProxySourceIfUnset records where a proxy address was first added from
// ("file", "internal", or "url"). Once set, the tag is never overwritten -
// an address keeps its original provenance across reloads and restarts, so
// source-scoped dead-proxy cleanup stays accurate even if the same address
// later also appears in a different source. v33 additionally registers the
// source with the recovery scout (proxy_scout.go), which ranks scouts by
// provenance.
func tagProxySourceIfUnset(state *ProxyState, address, source string) {
	entry := state.Proxies[address]
	if entry.Source == "" {
		entry.Source = source
	}
	state.Proxies[address] = entry
	// recovery scouts are ranked partly by provenance (see proxy_manager_scout.go)
	registerScoutSource(address, entry.Source)
}

// proxyIDCounter is the global monotonic proxy ID counter.
// IDs are never reused - even after removal and re-addition.
var proxyIDCounter int64

// nextProxyID allocates the next never-reused proxy ID.
func nextProxyID() int {
	return int(atomic.AddInt64(&proxyIDCounter, 1) - 1)
}

// initProxyIDCounter fast-forwards the monotonic counter above highestExistingID
// so IDs from previous runs stored in proxy.state are never reused.
func initProxyIDCounter(highestExistingID int) {
	// ID 0 is reserved for the native [direct] connection.
	// All external proxies must start at 1 or higher.
	if highestExistingID < 0 {
		highestExistingID = 0
	}

	target := int64(highestExistingID + 1)
	for {
		cur := atomic.LoadInt64(&proxyIDCounter)
		if cur >= target {
			return
		}
		if atomic.CompareAndSwapInt64(&proxyIDCounter, cur, target) {
			return
		}
	}
}

// currentProxyIDCounter returns the current counter value, for state snapshots.
func currentProxyIDCounter() int {
	return int(atomic.LoadInt64(&proxyIDCounter))
}
