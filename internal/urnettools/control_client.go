package urnettools

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net"
	"net/netip"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/urnetwork/connect"
)

// controlRequest is one line of the control socket protocol.
type controlRequest struct {
	Cmd     string `json:"cmd"` // "set", "clear", "get", "status", "history", "snapshot", "diag", "vitals", or "audit"
	Key     string `json:"key,omitempty"`
	Value   string `json:"value,omitempty"`
	Limit   int    `json:"limit,omitempty"`
	Cursor  string `json:"cursor,omitempty"`
	Action  string `json:"action,omitempty"`
	Address string `json:"address,omitempty"`
	Profile bool   `json:"profile,omitempty"` // for "diag": ask for the deep capture. Older providers ignore it and answer with their only (deep) capture.
}

// AuditEntry mirrors the provider's CommandAudit for JSON wire format.
// The provider serialises Timestamp as an RFC3339 string (time.Time),
// so we accept it as a string here rather than int64.
type AuditEntry struct {
	Timestamp string `json:"timestamp"`
	Cmd       string `json:"cmd"`
	Key       string `json:"key"`
	Value     string `json:"value"`
	Error     string `json:"error,omitempty"`
	OK        bool   `json:"ok"`
}

// SettingInfo is the per-key detail returned by the "status" command.
type SettingInfo struct {
	Value  string `json:"value"`
	Source string `json:"source"`
	SetAt  string `json:"set_at,omitempty"`
}

// ProxyAuditStatus mirrors the provider's proxy audit snapshot in the control
// socket "audit" and "status" replies.
type ProxyAuditStatus struct {
	Acting          bool               `json:"acting"`
	NotActingReason string             `json:"not_acting_reason,omitempty"`
	Parked          []ProxyAuditParked `json:"parked,omitempty"`
	WouldPark       int                `json:"would_park"`
	Distrusted      bool               `json:"distrusted,omitempty"`
	Thin            bool               `json:"thin_pass,omitempty"`
	Parks24h        int                `json:"parks_24h"`
	Paused          bool               `json:"paused,omitempty"`
	PausedSince     time.Time          `json:"paused_since,omitempty"`
	UpdatedAt       time.Time          `json:"updated_at"`
}

// ProxyAuditParked is one proxy held out by the audit engine, with when its
// backoff probation ends.
type ProxyAuditParked struct {
	Addr  string    `json:"addr"`
	Until time.Time `json:"until"`
}

// controlResponse is one line response from the control socket.
type controlResponse struct {
	OK           bool   `json:"ok"`
	Value        string `json:"value,omitempty"`
	Found        bool   `json:"found,omitempty"`
	Error        string `json:"error,omitempty"`
	NeedsRestart bool   `json:"needs_restart,omitempty"`
	// Effect is the server's classification of what a set/clear did: "live",
	// "restart" or "none". Empty when the target predates the field, in which
	// case needs_restart is the only signal.
	Effect     string                 `json:"effect,omitempty"`
	Entries    []AuditEntry           `json:"entries,omitempty"`
	NextCursor string                 `json:"next_cursor,omitempty"`
	Settings   map[string]SettingInfo `json:"settings,omitempty"`
	// StartupValues maps restart-required keys to the values the running
	// provider actually started with (from env vars set at startup).
	// The dashboard compares these against current control-state values
	// to decide whether a restart banner is warranted.
	StartupValues map[string]string `json:"startup_values,omitempty"`
	// BuildVersion is the provider's own release version, answered by the
	// "version" command. Mirrors the provider-side field of the same name.
	BuildVersion string `json:"build_version,omitempty"`
	// InstanceID, PID, TookOverHotSwap and TakeoverAt mirror the
	// provider's takeover-proof fields on the "version" reply. Empty on
	// a provider that predates them.
	InstanceID      string    `json:"instance_id,omitempty"`
	PID             int       `json:"pid,omitempty"`
	TookOverHotSwap bool      `json:"took_over_hotswap,omitempty"`
	TakeoverAt      time.Time `json:"takeover_at,omitzero"`
	// MetricsAddrs are the addresses the provider's /metrics listens on,
	// answered by "status". Empty when metrics is off or the provider
	// predates the field.
	MetricsAddrs []string `json:"metrics_addrs,omitempty"`
	// HostCapability is what the provider measured about this host's
	// reachability, answered by "status". Absent from older providers.
	HostCapability *HostCapability `json:"host_capability,omitempty"`
	// IdentityRecovery counts identity self-heal events since start.
	IdentityRecovery map[string]uint64 `json:"identity_recovery,omitempty"`
	// Snapshot is the live node snapshot, answered by "snapshot". Absent
	// from providers that predate the command.
	Snapshot *NodeSnapshot `json:"snapshot,omitempty"`
	// Traffic is the light live-counter reply, answered by "traffic".
	Traffic *LiveTraffic `json:"traffic,omitempty"`
	// Internals and Goroutines are the runtime views, answered by "internals"
	// and "goroutines".
	Internals  *NodeInternals   `json:"internals,omitempty"`
	Goroutines *GoroutineGroups `json:"goroutines,omitempty"`
	// ProxyCells is the compact per-proxy grid payload answered by
	// "proxy_cells". 4 packed bytes per proxy, base64 by JSON. ProxyCellsV2
	// carries a 64-bit index per proxy for grids whose IDs exceed 65535.
	ProxyCells   []byte `json:"proxy_cells,omitempty"`
	ProxyCellsV2 []byte `json:"proxy_cells_v2,omitempty"`
	// ProxyCellDetail is the full per-proxy record for the grid's popup,
	// answered by "proxy_cell_detail".
	ProxyCellDetail []ProxyCellDetail `json:"proxy_cell_detail,omitempty"`
	// Vitals is the vitals history answered by the "vitals" command.
	// Absent from providers that predate it.
	Vitals *diagVitalsHistory `json:"vitals,omitempty"`
	// ProxyAudit is the provider's proxy audit status, answered by "status" and "audit".
	ProxyAudit *ProxyAuditStatus    `json:"proxy_audit,omitempty"`
	Audit      *ProxyAuditStatus    `json:"audit,omitempty"`
	Extender   *ExtenderObservation `json:"extender,omitempty"`
	Raw        []byte               `json:"-"`
}

// ExtenderObservation matches the provider's observation wire format.
type ExtenderObservation struct {
	OffReason              string                 `json:"off_reason,omitempty"`
	Known                  bool                   `json:"known"`
	Private                bool                   `json:"private,omitempty"`
	SecretCount            int                    `json:"secret_count,omitempty"`
	SecretSource           string                 `json:"secret_source,omitempty"`
	PrivateExtenders       []string               `json:"private_extenders,omitempty"`
	PrivateExtendersSource string                 `json:"private_extenders_source,omitempty"`
	PrivateExtendersError  string                 `json:"private_extenders_error,omitempty"`
	Enabled                bool                   `json:"enabled"`
	Listening              bool                   `json:"listening"`
	ListenFailed           bool                   `json:"listen_failed"`
	ActivatedV4            bool                   `json:"activated_v4"`
	ActivatedV6            bool                   `json:"activated_v6"`
	ActivationFailed       bool                   `json:"activation_failed"`
	ActivationTime         int64                  `json:"activation_time"`
	ActivationRefused      bool                   `json:"activation_refused"`
	Revoked                bool                   `json:"revoked"`
	Ipv4                   string                 `json:"ipv4,omitempty"`
	Ipv6                   string                 `json:"ipv6,omitempty"`
	LastActivationError    string                 `json:"last_activation_error,omitempty"`
	DnsPorts               string                 `json:"dns_ports,omitempty"`
	ConnectionCount        int                    `json:"connection_count,omitempty"`
	PeerPingCount          int                    `json:"peer_ping_count,omitempty"`
	PeerPingCosignedCount  int                    `json:"peer_ping_cosigned_count,omitempty"`
	PeerPingRejectedCount  int                    `json:"peer_ping_rejected_count,omitempty"`
	PeerPingUnknownCount   int                    `json:"peer_ping_unknown_count,omitempty"`
	LastPeerPingTime       int64                  `json:"last_peer_ping_time,omitempty"`
	LimitedBySubnetsCount  int                    `json:"limited_by_subnets_count,omitempty"`
	LimitedBySourceCount   int                    `json:"limited_by_source_count,omitempty"`
	Carriers               []ExtenderCarrierStats `json:"carriers,omitempty"`
	CarrierBytes           []ExtenderCarrierBytes `json:"carrier_bytes,omitempty"`
	// CarrierBytesSinceUnixMs is when the saved lifetime byte totals began.
	CarrierBytesSinceUnixMs int64 `json:"carrier_bytes_since_unix_ms,omitempty"`
	// ServiceBytes is every byte the extender moved, by service, and
	// ServiceBytesSinceUnixMs when its saved lifetime totals began.
	ServiceBytes            []ExtenderServiceBytes `json:"service_bytes,omitempty"`
	ServiceBytesSinceUnixMs int64                  `json:"service_bytes_since_unix_ms,omitempty"`
	Ports                   []ExtenderPort         `json:"ports,omitempty"`
	Dns53State              string                 `json:"dns53_state,omitempty"`
	Discovery               *ExtenderDiscovery     `json:"discovery,omitempty"`
}

// pendingOp is an entry in ~/.urnetwork/pending_overrides.json.
type pendingOp struct {
	Op    string `json:"op"` // "set" or "clear"
	Key   string `json:"key"`
	Value string `json:"value,omitempty"`
}

// controlKeyCanonical maps user-facing CLI keys (both kebab-case and snake_case)
// to the canonical key name accepted by the provider's control socket.
var controlKeyCanonical = map[string]string{
	"extender":                    "extender",
	"extender-tcp443":             "extender_tcp443",
	"extender_tcp443":             "extender_tcp443",
	"extender-udp443":             "extender_udp443",
	"extender_udp443":             "extender_udp443",
	"extender-udp4053":            "extender_udp4053",
	"extender_udp4053":            "extender_udp4053",
	"identity-self-heal":          "identity_self_heal",
	"identity_self_heal":          "identity_self_heal",
	"extender-udp53":              "extender_udp53",
	"extender_udp53":              "extender_udp53",
	"node-name":                   "node_name",
	"node_name":                   "node_name",
	"fast-auth":                   "fast_auth",
	"fast_auth":                   "fast_auth",
	"self-heal":                   "proxy_self_heal",
	"proxy-self-heal":             "proxy_self_heal",
	"proxy_self_heal":             "proxy_self_heal",
	"proxy-audit":                 "proxy_audit",
	"proxy_audit":                 "proxy_audit",
	"pprof":                       "pprof",
	"log-level":                   "log_level",
	"log_level":                   "log_level",
	"oom-cap":                     "oom_cap",
	"oom_cap":                     "oom_cap",
	"smart-dialer":                "smart_dialer",
	"smart_dialer":                "smart_dialer",
	"baseline":                    "baseline",
	"baseline_recorder":           "baseline",
	"h3-datagram":                 "h3_datagram",
	"h3_datagram":                 "h3_datagram",
	"h3-datagram-send":            "h3_datagram_send",
	"h3_datagram_send":            "h3_datagram_send",
	"h3":                          "h3",
	"platform-auth":               "platform_auth",
	"platform_auth":               "platform_auth",
	"tls-hello":                   "tls_hello",
	"tls_hello":                   "tls_hello",
	"dns-backup":                  "dns_backup",
	"dns_backup":                  "dns_backup",
	"connection-region":           "connection_region",
	"connection_region":           "connection_region",
	"connection-recovery":         "connection_recovery",
	"connection_recovery":         "connection_recovery",
	"p2p-source-binding":          "p2p_source_binding",
	"p2p_source_binding":          "p2p_source_binding",
	"p2p-forged-source-drop":      "p2p_forged_source_drop",
	"p2p_forged_source_drop":      "p2p_forged_source_drop",
	"proxy-url-max":               "proxy_url_max",
	"proxy_url_max":               "proxy_url_max",
	"metrics-proxy-series":        "metrics_proxy_series",
	"metrics_proxy_series":        "metrics_proxy_series",
	"metrics-cache-seconds":       "metrics_cache_seconds",
	"metrics_cache_seconds":       "metrics_cache_seconds",
	"mem-shed":                    "mem_shed",
	"mem_shed":                    "mem_shed",
	"proxy-url-refresh":           "proxy_url_refresh",
	"proxy_url_refresh":           "proxy_url_refresh",
	"cleanup-scope":               "proxy_dead_cleanup_scope",
	"proxy-dead-cleanup-scope":    "proxy_dead_cleanup_scope",
	"proxy_dead_cleanup_scope":    "proxy_dead_cleanup_scope",
	"cleanup-interval":            "proxy_dead_cleanup_interval",
	"proxy-dead-cleanup-interval": "proxy_dead_cleanup_interval",
	"proxy_dead_cleanup_interval": "proxy_dead_cleanup_interval",
	"hot-restart":                 "hot_restart",
	"hot_restart":                 "hot_restart",
	"gomemlimit":                  "gomemlimit",
	"go-memlimit":                 "gomemlimit",
	"gogc":                        "gogc",
	"go-gc":                       "gogc",
	"profile":                     "profile",
	"ramlogs":                     "ramlogs",
	"ram-logs":                    "ramlogs",
	"metrics":                     "metrics",
	"metrics_listen":              "metrics_listen",
	"metrics-listen":              "metrics_listen",
}

// canonicalControlKey resolves any user-supplied key name to the socket's
// canonical key. Returns false if the key is unrecognized.
func canonicalControlKey(key string) (string, bool) {
	c, ok := controlKeyCanonical[strings.ToLower(strings.TrimSpace(key))]
	return c, ok
}

// validateH3ModeValue accepts off, direct, all, a positive proxy count, and the
// backward-compatible aliases on (== direct) and 0 (== off).
func validateH3ModeValue(value string) error {
	v := strings.ToLower(strings.TrimSpace(value))
	switch v {
	case "off", "direct", "on", "all", "0", "auto", "":
		return nil
	}
	if n, err := strconv.Atoi(v); err == nil && n > 0 {
		return nil
	}
	return fmt.Errorf("h3: must be off, direct, a positive proxy count, or all (got %q)", value)
}

// validateControlValue validates values before sending to the socket or
// queueing to pending_overrides.json.
func validateControlValue(canonicalKey, value string) error {
	switch canonicalKey {
	case "proxy_url_refresh", "proxy_dead_cleanup_interval":
		d, err := time.ParseDuration(value)
		if err != nil {
			return fmt.Errorf("%s: invalid duration %q (use e.g. 30s, 5m, 1h)", canonicalKey, value)
		}
		min := 10 * time.Second
		if canonicalKey == "proxy_dead_cleanup_interval" {
			min = time.Minute
		}
		if d < min {
			return fmt.Errorf("%s: %s is below the minimum %s", canonicalKey, value, min)
		}
	case "proxy_url_max":
		n, err := strconv.Atoi(value)
		if err != nil || n < 0 {
			return fmt.Errorf("%s: must be a non-negative integer (got %q)", canonicalKey, value)
		}
	case "metrics_cache_seconds":
		if n, err := strconv.Atoi(value); err != nil || n < 0 || n > 3600 {
			return fmt.Errorf("%s: must be a number of seconds from 0 (off) to 3600 (got %q)", canonicalKey, value)
		}
	case "metrics_proxy_series":
		if value != "all" {
			if n, err := strconv.Atoi(value); err != nil || n < 0 {
				return fmt.Errorf("%s: must be all or a non-negative integer (got %q)", canonicalKey, value)
			}
		}
	case "mem_shed":
		switch value {
		case "off", "shadow", "on":
		default:
			return fmt.Errorf("%s: must be off, shadow, or on (got %q)", canonicalKey, value)
		}
	case "proxy_dead_cleanup_scope":
		switch value {
		case "none", "url", "all":
		default:
			return fmt.Errorf("%s: must be none, url, or all (got %q)", canonicalKey, value)
		}
	case "pprof":
		if !validPprofControlValue(value) {
			return fmt.Errorf("pprof: must be on, off or a loopback ip:port such as 127.0.0.1:6060 (got %q)", value)
		}
	case "log_level":
		switch strings.ToLower(strings.TrimSpace(value)) {
		case "quiet", "normal":
		default:
			return fmt.Errorf("log-level: must be quiet or normal (got %q)", value)
		}
	case "extender", "fast_auth", "proxy_self_heal", "proxy_audit", "smart_dialer", "baseline", "h3_datagram", "h3_datagram_send", "extender_tcp443", "extender_udp443", "extender_udp4053", "extender_udp53", "p2p_forged_source_drop", "dns_backup", "identity_self_heal", "connection_recovery":
		switch strings.ToLower(value) {
		case "on", "off":
		default:
			return fmt.Errorf("%s: must be on or off (got %q)", canonicalKey, value)
		}
	case "connection_region":
		if strings.TrimSpace(value) == "" {
			return fmt.Errorf("connection-region: value must not be empty (use off to clear)")
		}
		if _, err := connect.ParseIngressCountryCode(value); err != nil {
			return fmt.Errorf("connection-region: %w", err)
		}
	case "p2p_source_binding":
		switch strings.ToLower(value) {
		case "off", "count", "drop":
		default:
			return fmt.Errorf("p2p-source-binding: must be off, count or drop (got %q)", value)
		}
	case "platform_auth":
		switch strings.ToLower(strings.TrimSpace(value)) {
		case "default", "on", "off":
		default:
			return fmt.Errorf("platform-auth: must be default, on or off, got %q", value)
		}
	case "tls_hello":
		_, err := canonicalTlsHelloValue(value)
		return err
	case "h3":
		return validateH3ModeValue(value)
	case "oom_cap":
		switch strings.ToLower(value) {
		case "on", "off", "shadow":
		default:
			return fmt.Errorf("oom_cap: must be on, off, or shadow (got %q)", value)
		}
	case "hot_restart":
		switch strings.ToLower(value) {
		case "on", "off", "1", "0", "true", "false", "yes", "no":
		default:
			return fmt.Errorf("hot_restart: must be on or off (got %q)", value)
		}
	case "metrics":
		switch strings.ToLower(value) {
		case "on", "off":
		default:
			return fmt.Errorf("metrics: must be on or off (got %q)", value)
		}
	case "metrics_listen":
		if strings.EqualFold(value, "auto") || strings.EqualFold(value, "off") {
			return nil
		}
		if ap, err := netip.ParseAddrPort(value); err != nil || ap.Port() == 0 {
			return fmt.Errorf("metrics_listen: must be auto or an IP address with a port, like 100.64.0.10:9100 or 0.0.0.0:9100 (got %q)", value)
		}
	case "ramlogs":
		switch strings.ToLower(value) {
		case "on", "off", "1", "0", "true", "false":
		default:
			return fmt.Errorf("ramlogs: must be on or off (got %q)", value)
		}
	case "profile":
		switch value {
		case "auto", "eco", "lowmem", "turbo-v4", "turbo-v8":
		default:
			return fmt.Errorf("profile: must be auto, eco, lowmem, turbo-v4, or turbo-v8 (got %q)", value)
		}
	case "gomemlimit":
		if _, err := connect.ParseByteCount(value); err != nil {
			return fmt.Errorf("gomemlimit: invalid byte count %q: %w", value, err)
		}
	case "gogc":
		// "off" clears the override, as it does for every tuning key.
		// "disabled" is the distinct value that turns collection off, so a
		// plain "off" can never hand an operator an unbounded heap.
		if !strings.EqualFold(value, "off") && !strings.EqualFold(value, "disabled") {
			n, err := strconv.Atoi(value)
			if err != nil {
				return fmt.Errorf("gogc: must be an integer percentage, 'off' to clear, or 'disabled' to turn collection off (got %q)", value)
			}
			if n < 0 {
				return fmt.Errorf("gogc: must be a non-negative percentage, 'off' to clear, or 'disabled' to turn collection off (got %q)", value)
			}
		}
	}
	return nil
}

// isSocketUnavailable returns true if the error indicates that the Unix domain
// socket does not exist or connection was refused (provider not running).
// wsaENETDOWN is Winsock WSAENETDOWN (10050), text "A socket operation encountered a dead
// network". Current Windows runners return it when a Unix domain socket path does not exist,
// where older ones returned "file not found". It is the same condition: nothing answers there.
const wsaENETDOWN = syscall.Errno(10050)

// isWinsockNetDown reports whether err carries WSAENETDOWN. The value cannot collide with a
// Unix errno, so the check is safe on every platform.
func isWinsockNetDown(err error) bool {
	var errno syscall.Errno
	return errors.As(err, &errno) && errno == wsaENETDOWN
}

func isSocketUnavailable(err error) bool {
	if err == nil {
		return false
	}
	if os.IsNotExist(err) || errors.Is(err, syscall.ENOENT) || errors.Is(err, syscall.ECONNREFUSED) {
		return true
	}
	// A hint error is only built for an unavailable socket, and its text no longer carries the
	// platform wording. Callers that ask again after classifySocketDialError must still get true.
	var hint *socketHintError
	if errors.As(err, &hint) {
		return true
	}
	var netErr *net.OpError
	if errors.As(err, &netErr) {
		if errors.Is(netErr.Err, syscall.ENOENT) || errors.Is(netErr.Err, syscall.ECONNREFUSED) {
			return true
		}
		var sysErr *os.SyscallError
		if errors.As(netErr.Err, &sysErr) {
			if errors.Is(sysErr.Err, syscall.ENOENT) || errors.Is(sysErr.Err, syscall.ECONNREFUSED) {
				return true
			}
		}
	}
	// Windows (Winsock) errno compatibility: WSAECONNREFUSED (10061), WSAEINVAL (10022), WSAENOTSOCK (10038)
	// and descriptive socket error messages when dialing an offline Unix domain socket on Windows.
	if isWinsockNetDown(err) {
		return true
	}
	errStr := strings.ToLower(err.Error())
	if strings.Contains(errStr, "actively refused") ||
		strings.Contains(errStr, "dead network") ||
		strings.Contains(errStr, "invalid argument") ||
		strings.Contains(errStr, "not a socket") ||
		strings.Contains(errStr, "not found") ||
		strings.Contains(errStr, "cannot find") {
		return true
	}
	return false
}

// sendSocketRequest transmits a single JSON line to the socket and reads back
// the JSON response.
func sendSocketRequest(sockPath string, req controlRequest) (controlResponse, error) {
	return sendSocketRequestTimeout(sockPath, req, 5*time.Second)
}

// socketDeadline is when an exchange begun at start must be over.
func socketDeadline(start time.Time, timeout time.Duration) time.Time { return start.Add(timeout) }

// sendSocketRequestTimeout is sendSocketRequest with the whole exchange bounded
// by timeout, and the dial by the smaller of that and two seconds. The cheap
// polling commands use a short one so a struggling provider is not also left
// holding their sockets and goroutines.
func sendSocketRequestTimeout(sockPath string, req controlRequest, timeout time.Duration) (controlResponse, error) {
	return sendSocketRequestChecked(sockPath, req, timeout, nil)
}

// sameUserProviderRunningFn is a test seam for checking whether a provider
// process of the current user is running for sockPath.
var sameUserProviderRunningFn = sameUserProviderRunning

// sameUserProviderRunning reports whether a provider process of the current
// user is running with sockPath in its state dir. A provider that was started
// from another state dir is not ours to report on.
func sameUserProviderRunning(sockPath string) bool {
	sockDir := filepath.Clean(filepath.Dir(sockPath))
	me := currentUserName()
	for _, p := range narrowToAccessible(discoverProcessesFn()) {
		if !p.Running {
			continue
		}
		// narrowToAccessible keeps every user's providers on macOS, so the user is checked here
		// as well. A provider whose user is unknown still counts, as it did before.
		if me != "" && p.User != "" && p.User != me {
			continue
		}
		if p.StateDir == "" || filepath.Clean(p.StateDir) == sockDir {
			return true
		}
	}
	return false
}

// socketHintError replaces a bare dial error with a sentence that says whether
// the provider is running. It unwraps to the dial error so errors.Is and
// errors.As still see ENOENT and ECONNREFUSED.
type socketHintError struct {
	msg string
	err error
}

func (e *socketHintError) Error() string { return e.msg }
func (e *socketHintError) Unwrap() error { return e.err }

// classifySocketDialError turns a dial error that means "socket missing or
// refusing" into a socketHintError. Anything else is returned unchanged, so a
// permission error or a timeout keeps its own text.
func classifySocketDialError(sockPath string, err error) error {
	if !isSocketUnavailable(err) {
		return err
	}
	if sameUserProviderRunningFn(sockPath) {
		return &socketHintError{
			msg: fmt.Sprintf("provider is running, but its control socket %s does not answer. Restart the provider to rebind it", sockPath),
			err: err,
		}
	}
	return &socketHintError{
		msg: fmt.Sprintf("provider is not running (control socket %s unavailable)", sockPath),
		err: err,
	}
}

// sendSocketRequestChecked verifies the connected peer before sending a request.
func sendSocketRequestChecked(sockPath string, req controlRequest, timeout time.Duration, check func(net.Conn) error) (controlResponse, error) {
	resp, err := sendSocketRequestCheckedRaw(sockPath, req, timeout, check)
	if err != nil {
		return controlResponse{}, classifySocketDialError(sockPath, err)
	}
	return resp, nil
}

// sendSocketRequestCheckedRaw is sendSocketRequestChecked without the socket
// hint. Discovery asks a provider for its version through this one: the hint
// looks for a running provider through discovery, so asking discovery from the
// hint would call back into itself.
func sendSocketRequestCheckedRaw(sockPath string, req controlRequest, timeout time.Duration, check func(net.Conn) error) (controlResponse, error) {
	return sendSocketRequestCheckedRawLimit(sockPath, req, timeout, check, maxSocketResponse)
}

// maxSocketResponse caps a control-socket reply for the short
// polling commands. Sized for their few-KB replies; a command whose
// reply is legitimately larger (vitals history) passes its own
// bound to sendSocketRequestCheckedRawLimit.
const maxSocketResponse = 1 << 20 // 1 MiB

func sendSocketRequestCheckedRawLimit(sockPath string, req controlRequest, timeout time.Duration, check func(net.Conn) error, maxBytes int64) (controlResponse, error) {
	// One deadline for the whole exchange, fixed before dialing: what the dial
	// uses comes out of the request's budget, it is not added to it.
	deadline := socketDeadline(time.Now(), timeout)
	conn, err := net.DialTimeout("unix", sockPath, min(timeout, 2*time.Second))
	if err != nil {
		return controlResponse{}, err
	}
	defer conn.Close()
	_ = conn.SetDeadline(deadline)
	if check != nil {
		if err := check(conn); err != nil {
			return controlResponse{}, err
		}
	}

	if err := json.NewEncoder(conn).Encode(req); err != nil {
		return controlResponse{}, err
	}
	var resp controlResponse
	// Cap the response read: provider.sock can be attacker-replaced (it
	// lives in a user-owned dir), so an unbounded read lets a hostile socket
	// stream gigabytes into memory within the 5s deadline. Most provider
	// replies are a few KB; proxy_cell_detail carries one JSON record per
	// proxy and exceeds 1 MiB on pools of ~3,500+ proxies, so it gets its own
	// bounded ceiling while every other command stays at its caller's limit.
	const maxProxyDetailSocketResponse = 16 << 20 // 16 MiB (~50k proxies)
	maxResp := maxBytes
	if req.Cmd == "proxy_cell_detail" {
		maxResp = max(maxResp, int64(maxProxyDetailSocketResponse))
	}
	reader := bufio.NewReader(io.LimitReader(conn, maxResp+1))
	line, err := reader.ReadBytes('\n')
	if err != nil && len(line) == 0 {
		return controlResponse{}, err
	}
	if int64(len(line)) > maxResp {
		return controlResponse{}, fmt.Errorf("control socket response from %s exceeds %d bytes — refusing (possible hostile socket)", sockPath, maxResp)
	}
	if err := json.Unmarshal(line, &resp); err != nil {
		return controlResponse{}, err
	}
	resp.Raw = line
	return resp, nil
}

// controlSocketPath returns ~/.urnetwork/provider.sock — the default Unix
// domain socket path for the provider control plane.
func controlSocketPath() (string, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(home, ".urnetwork", "provider.sock"), nil
}

// dialControlSocket connects to the provider's control socket
// (~/.urnetwork/provider.sock), sends the given request, and decodes the response.
func dialControlSocket(req controlRequest) (controlResponse, error) {
	sockPath, err := controlSocketPath()
	if err != nil {
		return controlResponse{}, err
	}
	return sendSocketRequest(sockPath, req)
}

// controlSocketReachable reports whether the provider's control socket
// (~/.urnetwork/provider.sock, derived from StateDir) is accepting now. This
// is the strongest liveness signal for the control-plane plane this feature
// introduced: a provider can be running (pid alive) yet not have its control
// socket bound (startup failed, or a same-user collision). Untouched by the
// set/clear path — a pure reachability probe, so it never mutates state.
func controlSocketReachable(p Provider) bool {
	if p.StateDir == "" {
		return false
	}
	sockPath := filepath.Join(p.StateDir, "provider.sock")
	conn, err := net.DialTimeout("unix", sockPath, 500*time.Millisecond)
	if err != nil {
		return false
	}
	conn.Close()
	return true
}

// ownsControlSocket reports whether the kernel names p's process as the owner
// of the listener in its state dir. It sends nothing on the connection. It is
// false when nothing listens and where peer credentials are unavailable.
func ownsControlSocket(p Provider) bool {
	if p.StateDir == "" || p.PID <= 0 {
		return false
	}
	conn, err := net.DialTimeout("unix", filepath.Join(p.StateDir, "provider.sock"), 500*time.Millisecond)
	if err != nil {
		return false
	}
	defer conn.Close()
	pid, err := socketPeerPID(conn)
	return err == nil && pid == p.PID
}

// pendingOverridesLockWait bounds how long a queue update waits for the lock.
// The critical section is a small JSON read-modify-write, so a wait this long
// means the holder is stuck or hostile. The lock lives in a directory the
// provider user owns, so that user can flock it and never let go; without a
// bound a root-run `urnet-tools set` would hang forever.
const pendingOverridesLockWait = 30 * time.Second

// pendingOverridesFile and pendingOverridesTmp name the queue and its temp
// file inside the state dir. The temp name is fixed (not CreateTemp): the
// cross-process lock serializes writers, and a fixed name lets a stale or
// planted entry be removed by name before each write.
const (
	pendingOverridesFile = "pending_overrides.json"
	pendingOverridesTmp  = ".pending_overrides.json.tmp"
)

// queuePendingOverride appends one op to pending_overrides.json in stateDir
// using atomic temp-file-and-rename. The whole read-modify-write is held
// under a cross-process lock: without it, two concurrent `urnet-tools`
// invocations (the provider socket unavailable for both) can each read the
// same queue, append their own op in memory, and let the last rename win
// — both commands report success, but only one op survives to be applied
// at the provider's next startup.
//
// This runs as root against a directory the provider user owns, so the lock,
// the read, the temp write (with its ownership) and the rename all go through
// one descriptor-pinned handle on the state dir instead of re-resolving the
// pathname for each step.
func queuePendingOverride(stateDir, op, key, value string) error {
	return queuePendingOverrideIn("", stateDir, op, key, value)
}

// queuePendingOverrideIn is queuePendingOverride for a state dir known to lie
// beneath the trusted home root (Provider.StateHome), which is then walked
// without following symlinks.
func queuePendingOverrideIn(root, stateDir, op, key, value string) error {
	h, err := openStateDirInCreate(root, stateDir)
	if err != nil {
		return err
	}
	defer h.Close()

	release, err := h.lockFile(pendingOverridesFile+".lock", pendingOverridesLockWait)
	if err != nil {
		return fmt.Errorf("acquire pending-overrides lock: %w", err)
	}
	defer release()

	var ops []pendingOp
	data, err := h.readFile(pendingOverridesFile, maxStateFileBytes)
	switch {
	case err == nil:
		if len(data) > 0 {
			if err := json.Unmarshal(data, &ops); err != nil {
				// Do NOT discard a malformed queue by rewriting it with only the
				// new op: every previously-queued override would be lost and the
				// operator would get a success message. Surface the parse error
				// and leave the file untouched for inspection/fix instead.
				return fmt.Errorf("parse %s: %w (fix or remove the file, then retry)", filepath.Join(stateDir, pendingOverridesFile), err)
			}
		}
	case errors.Is(err, fs.ErrNotExist):
		// no queue yet
	default:
		// A symlink, FIFO or oversize queue is not silently treated as empty
		// and overwritten.
		return fmt.Errorf("read %s: %w", filepath.Join(stateDir, pendingOverridesFile), err)
	}

	ops = append(ops, pendingOp{Op: op, Key: key, Value: value})
	encoded, err := json.MarshalIndent(ops, "", "  ")
	if err != nil {
		return err
	}

	// Clear any stale or planted entry at the temp name first (unlinkat never
	// follows a symlink), so a leftover cannot wedge every later call.
	if err := h.removeAll(pendingOverridesTmp); err != nil {
		return err
	}
	// writeOwned sets the mode and the state-dir owner on the open
	// descriptor, before the file is visible under its final name.
	if err := h.writeOwned(pendingOverridesTmp, append(encoded, '\n'), 0o644); err != nil {
		h.removeAll(pendingOverridesTmp)
		return err
	}
	// rename the already-owned file into place
	if err := h.rename(pendingOverridesTmp, pendingOverridesFile); err != nil {
		h.removeAll(pendingOverridesTmp)
		return err
	}
	return nil
}

// removeLegacyFile removes the legacy per-key override file if one exists,
// so old files don't linger after a socket or queue write.
func removeLegacyFile(stateDir, canonicalKey string) {
	legacyFiles := map[string]string{
		"node_name":                   "node_name",
		"fast_auth":                   "fast_auth",
		"proxy_self_heal":             "proxy_self_heal",
		"proxy_url_max":               "proxy_url_max",
		"metrics_proxy_series":        "metrics_proxy_series",
		"metrics_cache_seconds":       "metrics_cache_seconds",
		"mem_shed":                    "mem_shed",
		"proxy_url_refresh":           "proxy_url_refresh",
		"proxy_dead_cleanup_scope":    "proxy_dead_cleanup_scope",
		"proxy_dead_cleanup_interval": "proxy_dead_cleanup_interval",
	}
	if name, ok := legacyFiles[canonicalKey]; ok {
		_ = os.Remove(filepath.Join(stateDir, name))
	}
}

func canonicalTlsHelloValue(value string) (string, error) {
	switch strings.ToLower(strings.TrimSpace(value)) {
	case "go", "off":
		return "off", nil
	case "chrome", "on":
		return "on", nil
	default:
		return "", fmt.Errorf("tls-hello: must be go or chrome (off or on also work), got %q", value)
	}
}

// applyControlOverride applies op ("set" or "clear") for key on provider p.
// Returns (appliedLive, needsRestart, error). The effect classification the
// server sends is dropped here; callers that print what happened use
// applyControlOverrideEffect.
func applyControlOverride(p Provider, op, key, value string, dryRun bool) (bool, bool, error) {
	applied, needsRestart, _, err := applyControlOverrideEffect(p, op, key, value, dryRun)
	return applied, needsRestart, err
}

// applyControlOverrideEffect is applyControlOverride plus the server's effect
// classification ("live", "restart" or "none"; empty from an older build).
func applyControlOverrideEffect(p Provider, op, key, value string, dryRun bool) (appliedLive, needsRestart bool, effect string, err error) {
	canonicalKey, ok := canonicalControlKey(key)
	if !ok {
		return false, false, "", fmt.Errorf("unknown key %q (see 'urnet-tools set help')", key)
	}
	if p.StateDir == "" {
		return false, false, "", fmt.Errorf("provider %s has no resolvable state dir", providerLabel(p))
	}
	if op == "set" {
		if err := validateControlValue(canonicalKey, value); err != nil {
			return false, false, "", err
		}
	}

	if op == "set" && canonicalKey == "tls_hello" {
		value, _ = canonicalTlsHelloValue(value)
	}
	if dryRun {
		return false, false, "", nil
	}

	sockPath := filepath.Join(p.StateDir, "provider.sock")
	resp, dialErr := sendSocketRequest(sockPath, controlRequest{
		Cmd:   op,
		Key:   canonicalKey,
		Value: value,
	})

	if dialErr == nil {
		if !resp.OK {
			return false, false, "", fmt.Errorf("%s", resp.Error)
		}
		removeLegacyFile(p.StateDir, canonicalKey)
		return true, resp.NeedsRestart, resp.Effect, nil
	}

	if isSocketUnavailable(dialErr) {
		// A provider the tool believes is RUNNING must have a live control
		// socket; an unreachable one means the record is a ghost (e.g. a
		// container process misattributed to the host — see the discovery
		// namespace filter) or the provider is mid-crash. Queuing to a
		// guessed host state-dir in that case both fabricates a state dir
		// (os.MkdirAll below creates e.g. /root/.urnetwork) and prints a
		// fake "queued" success for a config that will never apply.
		// Only STOPPED providers are legitimately queued-to.
		if p.Running {
			return false, false, "", fmt.Errorf(
				"provider %s is running (pid %d) but its control socket %s is unreachable — not queuing a change that would never apply; check whether this provider is actually running on this host (docker container misattribution?) or restart it",
				providerLabel(p), p.PID, sockPath)
		}
		if err := queuePendingOverrideIn(p.StateHome, p.StateDir, op, canonicalKey, value); err != nil {
			return false, false, "", fmt.Errorf("queue pending override: %w", err)
		}
		removeLegacyFile(p.StateDir, canonicalKey)
		return false, false, queuedControlKeyEffect(canonicalKey), nil
	}

	return false, false, "", fmt.Errorf("control socket %s: %w", sockPath, dialErr)
}

// queuedControlKeyEffect classifies a key whose override was queued because
// the provider is stopped, where no socket exists to answer. Most keys return
// "": their queued override really is applied at the next start, which is what
// the caller's historical queued wording says. The no-effect keys do not: this
// build has no consumer for them, so "takes effect on next start" would be the
// same false promise the socket path avoids. Mirrors the provider's
// controlNoEffectKeys (miner/control_socket.go); the CLI cannot import the
// miner, so the two lists have to be kept in step.
//
// ip_version is deliberately absent: controlKeyCanonical does not map it, so
// applySetOverride rejects it as an unknown key before any write and no
// queued path can reach it. Add it here when the CLI can address it.
func queuedControlKeyEffect(canonicalKey string) string {
	switch canonicalKey {
	case "node_name", "h3_datagram", "h3_datagram_send":
		return controlEffectNone
	}
	return ""
}

// applyDnsSettings makes a one-shot command that builds its own connect
// strategy follow the provider's DNS settings: the region, which must fail
// closed when it cannot be read, and the dns_backup switch, whose read error
// only warns.
func applyDnsSettings(stateDir string) error {
	backupErr := applyDnsBackupSetting(stateDir)
	if backupErr != nil {
		backupErr = fmt.Errorf("dns_backup setting could not be read, falling back to the default: %w", backupErr)
	}
	code, err := connectionRegionSetting(stateDir)
	if base, ok := operatorParentStateDir(stateDir); ok && err == nil && code == "" {
		// the region of the base install covers its operators, as in the provider
		code, err = connectionRegionSetting(base)
	}
	// Publish only the final choice. A child without a local region may
	// still need encrypted DNS throughout the base lookup.
	if err == nil {
		err = connect.SetIngressCountryCode(code)
	}
	if err != nil {
		connect.RequireEncryptedPlatformDNS()
		err = fmt.Errorf("cannot read connection_region, using encrypted DNS only: %w", err)
	}
	if backupErr != nil && err != nil {
		return fmt.Errorf("%w; %w", backupErr, err)
	}
	return errors.Join(backupErr, err)
}

// connectionRegionSetting is the stored or queued region of one state
// directory. An empty stored value fails closed, like the provider's
// unknownRegion, instead of reading as off.
func connectionRegionSetting(stateDir string) (string, error) {
	value, _, found, err := queryControlOverride(Provider{StateDir: stateDir}, "connection_region")
	if err != nil {
		return "", err
	}
	if found && strings.TrimSpace(value) == "" {
		return "", errors.New("empty region")
	}
	return connect.ParseIngressCountryCode(value)
}

// applyDnsBackupSetting makes a one-shot command that builds its own connect
// strategy follow the provider's dns_backup setting. The connect switch is
// process state and starts on in a fresh process, so a stored or queued off
// has to be read before the command can resolve a backup name. An unset or
// unreadable setting leaves the default on; a read error is returned so the
// caller can warn instead of silently using the default.
func applyDnsBackupSetting(stateDir string) error {
	p := Provider{StateDir: stateDir}
	value, _, found, err := queryControlOverride(p, "dns_backup")
	if err != nil {
		return err
	}
	connect.SetDohBackupEnabled(!(found && strings.EqualFold(strings.TrimSpace(value), "off")))
	return nil
}

// checkConnectionClaims fails a region read while a claimed batch could still
// hold a region op or an unreadable one: during a stopped or interrupted merge
// only the provider can match claim receipts and superseded keys, so the
// absence of a queue entry must not read as "off".
func checkConnectionClaims(p Provider) error {
	h, err := openProviderStateDir(p)
	if err != nil {
		return err
	}
	defer h.Close()
	dir, err := h.list()
	if err != nil {
		return err
	}
	defer dir.Close()
	names, err := dir.Readdirnames(-1)
	if err != nil {
		return err
	}
	for _, name := range names {
		if !strings.HasPrefix(name, "pending_overrides.claimed.") {
			continue
		}
		// a batch without this key says nothing about it
		data, err := readProviderFile(p, name, maxStateFileBytes)
		if err != nil && !errors.Is(err, fs.ErrNotExist) {
			return err
		}
		if err != nil {
			continue
		}
		var ops []pendingOp
		if json.Unmarshal(data, &ops) != nil {
			if bytes.Contains(data, []byte("connection_region")) || bytes.Contains(data, []byte(`\u`)) {
				return errors.New("provider has a damaged settings claim")
			}
			continue
		}
		for _, op := range ops {
			if op.Key == "connection_region" {
				return errors.New("provider has an unfinished settings merge")
			}
		}
	}
	return nil
}

// queryControlOverride retrieves the current value for canonicalKey on provider p. Checks the socket first, then pending_overrides.json, then legacy files.
func queryControlOverride(p Provider, canonicalKey string) (value string, source string, found bool, err error) {
	if p.StateDir == "" {
		return "", "", false, fmt.Errorf("provider %s has no resolvable state dir", providerLabel(p))
	}

	sockPath := filepath.Join(p.StateDir, "provider.sock")
	resp, dialErr := sendSocketRequest(sockPath, controlRequest{
		Cmd: "get",
		Key: canonicalKey,
	})
	switch {
	case dialErr == nil && resp.OK && resp.Found:
		return resp.Value, "socket", true, nil
	case dialErr == nil && resp.OK && canonicalKey == "connection_region":
		// the running provider answered that no region is set
		return "", "socket", false, nil
	case dialErr == nil && resp.OK:
		// The running provider has no opinion on this key.
	case dialErr == nil && strings.HasPrefix(resp.Error, "unknown control key"):
		// A provider older than this tool does not have the key at all.
	case dialErr == nil:
		// A provider that answered and refused (for example the peer
		// credential check) did not say "not set". Reading on would report
		// the startup default as the answer.
		return "", "", false, fmt.Errorf("control socket %s refused get %s: %s", sockPath, canonicalKey, resp.Error)
	case !isSocketUnavailable(dialErr):
		// Timeouts and permission errors are not "provider stopped".
		return "", "", false, fmt.Errorf("control socket %s: %w", sockPath, dialErr)
	}
	socketAnswered := dialErr == nil && resp.OK

	// Check pending_overrides.json. A running provider consumed the queue at
	// start, so a file left beside one is not in effect and is not its answer.
	if data, err := readProviderFile(p, "pending_overrides.json", maxStateFileBytes); err == nil && !socketAnswered {
		var ops []pendingOp
		parseErr := json.Unmarshal(data, &ops)
		if canonicalKey == "connection_region" && parseErr != nil {
			return "", "", false, fmt.Errorf("invalid pending_overrides.json")
		}
		if parseErr == nil {
			for i := len(ops) - 1; i >= 0; i-- {
				if canonicalKey == "connection_region" && ops[i].Key == canonicalKey && ops[i].Op != "clear" && ops[i].Op != "set" {
					return "", "", false, fmt.Errorf("invalid queued setting")
				}
				if ops[i].Key == canonicalKey {
					if ops[i].Op == "clear" {
						return "", "pending", false, nil
					}
					return ops[i].Value, "pending", true, nil
				}
			}
		}
	} else if canonicalKey == "connection_region" && !socketAnswered && !errors.Is(err, fs.ErrNotExist) {
		return "", "", false, err
	}

	// Follow the writer's order (queue -> claim -> persisted state).
	// Scanning claims first could miss a queue renamed just after the scan.
	// During a stopped or interrupted merge only the provider can match
	// claim receipts and superseded keys. Do not infer "off" from a missing
	// fresh queue at that point.
	if canonicalKey == "connection_region" && !socketAnswered {
		if err := checkConnectionClaims(p); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return "", "", false, err
		}
	}
	// Then the provider's own persisted record. A value set live is written to
	// provider_state.json BEFORE the socket replies, so it is what the next
	// start will use even while no provider runs to answer for it. Read only,
	// and no lock: the provider is the file's only writer and replaces it with
	// a rename, so a reader sees the old or the new file, never a torn one.
	if !socketAnswered {
		v, ok, serr := readStoredControlValue(p, canonicalKey)
		if serr != nil {
			return "", "", false, serr
		}
		if ok {
			return v, "stored", true, nil
		}
	}

	// Check legacy files
	legacyFiles := map[string]string{
		"node_name":                   "node_name",
		"fast_auth":                   "fast_auth",
		"proxy_self_heal":             "proxy_self_heal",
		"proxy_url_max":               "proxy_url_max",
		"metrics_proxy_series":        "metrics_proxy_series",
		"metrics_cache_seconds":       "metrics_cache_seconds",
		"mem_shed":                    "mem_shed",
		"proxy_url_refresh":           "proxy_url_refresh",
		"proxy_dead_cleanup_scope":    "proxy_dead_cleanup_scope",
		"proxy_dead_cleanup_interval": "proxy_dead_cleanup_interval",
	}
	if filename, ok := legacyFiles[canonicalKey]; ok {
		if b, err := readProviderFile(p, filename, maxStateFileBytes); err == nil {
			if canonicalKey == "fast_auth" {
				return "on", "legacy", true, nil
			}
			return strings.TrimSpace(string(b)), "legacy", true, nil
		}
	}

	return "", "", false, nil
}

// providerVersionFromSocket asks a running provider what version it is, over
// its own control socket.
//
// This is the only source that answers the question directly. Every other one
// infers it from the filesystem and can be wrong in a way the caller cannot
// detect: buildinfo is empty on -trimpath release builds, and reading or
// exec'ing a path is answering "what is on disk under this name?" — which an
// update's binary swap changes underneath a running process, and which a
// local user can point somewhere else. The socket is bound by the process
// itself inside its own state dir, so a reply can only have come from the
// provider that owns it.
//
// Returns ok=false when the provider is too old to know the command, when the
// socket is not bound, or on any transport error. Callers fall back rather
// than treat a miss as "no version".
func providerVersionFromSocket(p Provider) (string, bool) {
	if p.StateDir == "" {
		return "", false
	}
	sockPath := filepath.Join(p.StateDir, "provider.sock")
	resp, err := sendSocketRequestCheckedRaw(sockPath, controlRequest{Cmd: "version"}, 5*time.Second, nil)
	if err != nil || !resp.OK || resp.BuildVersion == "" {
		return "", false
	}
	return resp.BuildVersion, true
}

// takeoverProof is what a provider reports about itself on the
// "version" command beyond the build version: which process image is
// answering (instance, pid) and whether it took over from a HotSwap
// handoff, and when. A provider that predates the fields answers with
// them empty.
type takeoverProof struct {
	snapshotAnswered bool
	BuildVersion     string
	InstanceID       string
	PID              int
	TookOverHotSwap  bool
	TakeoverAt       time.Time
}

// providerTakeoverProofFromSocket asks the provider at p's control
// socket who is answering. Unlike providerVersionFromSocketForPID it
// performs no peer-credential check: the proof is the reply's own
// instance/takeover fields, which the retiring parent cannot produce
// for its successor, and which work where peer-PID lookup is
// unavailable (FreeBSD, macOS) and across a same-PID execve takeover.
// Returns ok=false when the socket does not answer. The short timeout
// keeps a wedged socket from eating the verification window one poll
// at a time.
func providerTakeoverProofFromSocket(p Provider) (takeoverProof, bool) {
	if p.StateDir == "" {
		return takeoverProof{}, false
	}
	sockPath := filepath.Join(p.StateDir, "provider.sock")
	resp, err := sendSocketRequestCheckedRaw(sockPath, controlRequest{Cmd: "version"}, 2*time.Second, nil)
	if err != nil || !resp.OK || strings.TrimSpace(resp.BuildVersion) == "" {
		return takeoverProof{}, false
	}
	return takeoverProof{
		BuildVersion:    resp.BuildVersion,
		InstanceID:      resp.InstanceID,
		PID:             resp.PID,
		TookOverHotSwap: resp.TookOverHotSwap,
		TakeoverAt:      resp.TakeoverAt,
	}, true
}

// validPprofControlValue accepts on, off or a literal loopback ip:port, the
// values the provider's pprof key takes.
func validPprofControlValue(value string) bool {
	switch strings.ToLower(strings.TrimSpace(value)) {
	case "on", "off":
		return true
	}
	host, port, err := net.SplitHostPort(strings.TrimSpace(value))
	if err != nil {
		return false
	}
	ip := net.ParseIP(host)
	if ip == nil || !ip.IsLoopback() {
		return false
	}
	n, err := strconv.Atoi(port)
	return err == nil && 0 <= n && n <= 65535
}
