package urnettools

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"syscall"
)

const (
	SourceControlSocket = "control socket"
	SourceUnknown       = "unavailable"
)

// ExtenderCarrierBytes is the traffic this extender relayed on one carrier: bytes on
// each side since the process started, the rate at the last sample, the relayed
// connections open now and opened since start, and the last minutes of ingress plus
// egress as whole KiB. They are bytes this extender relayed, not earnings: the
// network credits contracts.
type ExtenderCarrierBytes struct {
	Carrier      string   `json:"carrier"`
	IngressBytes uint64   `json:"ingress_bytes"`
	EgressBytes  uint64   `json:"egress_bytes"`
	RateInBps    uint64   `json:"rate_in_bps,omitempty"`
	RateOutBps   uint64   `json:"rate_out_bps,omitempty"`
	LiveConns    uint64   `json:"live_conns"`
	ConnsTotal   uint64   `json:"conns_total"`
	Minutes      []uint32 `json:"minutes,omitempty"`
	// The IP family split of the same figures. Every relayed byte and
	// connection is counted in exactly one family, so each total above is the
	// sum of its two fields here. Omitted by a provider that predates the split.
	IngressBytesV4 uint64 `json:"ingress_bytes_v4,omitempty"`
	IngressBytesV6 uint64 `json:"ingress_bytes_v6,omitempty"`
	EgressBytesV4  uint64 `json:"egress_bytes_v4,omitempty"`
	EgressBytesV6  uint64 `json:"egress_bytes_v6,omitempty"`
	LiveConnsV4    uint64 `json:"live_conns_v4,omitempty"`
	LiveConnsV6    uint64 `json:"live_conns_v6,omitempty"`
	ConnsTotalV4   uint64 `json:"conns_total_v4,omitempty"`
	ConnsTotalV6   uint64 `json:"conns_total_v6,omitempty"`

	// What this carrier has relayed over the provider's lifetime, kept across
	// restarts. They are zero from a provider that does not save them. The
	// reading's CarrierBytesSinceUnixMs says when the count began.
	LifetimeIngressBytes   uint64 `json:"lifetime_ingress_bytes,omitempty"`
	LifetimeEgressBytes    uint64 `json:"lifetime_egress_bytes,omitempty"`
	LifetimeIngressBytesV4 uint64 `json:"lifetime_ingress_bytes_v4,omitempty"`
	LifetimeIngressBytesV6 uint64 `json:"lifetime_ingress_bytes_v6,omitempty"`
	LifetimeEgressBytesV4  uint64 `json:"lifetime_egress_bytes_v4,omitempty"`
	LifetimeEgressBytesV6  uint64 `json:"lifetime_egress_bytes_v6,omitempty"`
}

// ExtenderCarrierStats holds cumulative served and refused request counts for one carrier.
type ExtenderCarrierStats struct {
	Carrier         string            `json:"carrier"`
	Served          uint64            `json:"served"`
	Refused         uint64            `json:"refused"`
	RefusalsByStage map[string]uint64 `json:"refusals_by_stage,omitempty"`
}

// ExtenderPort is one carrier port.
type ExtenderPort struct {
	Name     string `json:"name"`
	Up       bool   `json:"up"`
	Error    string `json:"error,omitempty"`
	Disabled bool   `json:"disabled,omitempty"`
	// Reason says why a port that is not up is down: address_in_use,
	// permission_denied, unknown or not_requested. Providers that predate it
	// leave it empty.
	Reason string `json:"reason,omitempty"`
}

// ExtenderFamilyPort is one carrier's platform state on one address family.
type ExtenderFamilyPort struct {
	Name  string `json:"name"`
	State string `json:"state"`
}

// ExtenderFamily is one address family's activation state. The miner reports
// activation per family through ActivatedV4/ActivatedV6 and the bound address;
// per-family port probe states are not reported and stay empty.
type ExtenderFamily struct {
	IpVersion         int                  `json:"ip_version"`
	State             string               `json:"state"`
	Ip                string               `json:"ip,omitempty"`
	Detail            string               `json:"detail,omitempty"`
	Ports             []ExtenderFamilyPort `json:"ports,omitempty"`
	LastAttemptUnixMs int64                `json:"last_attempt_unix_ms,omitempty"`
	NextAttemptUnixMs int64                `json:"next_attempt_unix_ms,omitempty"`
	ExpireUnixMs      int64                `json:"expire_unix_ms,omitempty"`
}

// ExtenderServed is requests served for clients. ProcessServed counts the
// current provider process from its carrier counters, so it starts over when
// the provider restarts; the 24h and 7d windows are unavailable rather than a
// numeric zero for a provider that keeps no windowed tally. The JSON tag
// keeps the wire key a provider reply uses for its lifetime field.
type ExtenderServed struct {
	Last24h            uint64 `json:"last_24h"`
	Last7d             uint64 `json:"last_7d"`
	ProcessServed      uint64 `json:"lifetime"`
	WindowsUnavailable bool   `json:"-"`
}

// UnmarshalJSON records whether a reply actually carried both window keys, so
// a provider that omits them is unavailable rather than a numeric zero.
func (s *ExtenderServed) UnmarshalJSON(data []byte) error {
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(data, &fields); err != nil {
		return err
	}
	type plain ExtenderServed
	var v plain
	if err := json.Unmarshal(data, &v); err != nil {
		return err
	}
	*s = ExtenderServed(v)
	_, has24 := fields["last_24h"]
	_, has7 := fields["last_7d"]
	s.WindowsUnavailable = !has24 || !has7
	return nil
}

// extenderServedWindowText formats one served window, n/a when unavailable.
func extenderServedWindowText(value uint64, unavailable bool) string {
	if unavailable {
		return "n/a"
	}
	return strconv.FormatUint(value, 10)
}

// extenderFamilyName is the display name of an address family number.
func extenderFamilyName(ipVersion int) string {
	if ipVersion == 6 {
		return "IPv6"
	}
	return "IPv4"
}

// extenderServedText formats the three served windows for the blend ribbon.
func extenderServedText(s ExtenderServed) string {
	return fmt.Sprintf("%s 24h %s 7d %d process", extenderServedWindowText(s.Last24h, s.WindowsUnavailable), extenderServedWindowText(s.Last7d, s.WindowsUnavailable), s.ProcessServed)
}

// extenderPortReasonText is the plain-words form of a port's Reason. The
// second result is true when the reason is no fault, so a renderer can show it
// as information and not as a warning.
func extenderPortReasonText(reason string) (text string, informational bool) {
	switch reason {
	case "":
		return "", false
	case "address_in_use":
		return "address already in use", false
	case "permission_denied":
		return "permission denied", false
	case "not_requested":
		return "not requested", true
	case "unverified":
		return "requested, unverified", true
	default:
		return "bind failed, cause unknown", false
	}
}

// ExtenderDiscovery holds discovery fields only when the provider reports them.
type ExtenderDiscovery struct {
	State                 string  `json:"state,omitempty"`
	Requested             string  `json:"requested,omitempty"`
	Failure               string  `json:"failure,omitempty"`
	Peers                 int     `json:"peers"`
	FeedSubscribers       int     `json:"feed_subscribers"`
	ActiveRecords         *int    `json:"active_records,omitempty"`
	MessagesAccepted      *uint64 `json:"messages_accepted,omitempty"`
	LastAcceptedUnixMilli *int64  `json:"last_accepted_unix_milli,omitempty"`
}

// unknownFamily is the part of a carrier's bytes and connections that is in
// neither IP family. Only webrtc has it, for a peer whose address the provider
// cannot read.
func (c ExtenderCarrierBytes) unknownFamily() (in, out, live, total uint64) {
	rest := func(all, v4, v6 uint64) uint64 {
		if all < v4+v6 {
			return 0
		}
		return all - v4 - v6
	}
	return rest(c.IngressBytes, c.IngressBytesV4, c.IngressBytesV6),
		rest(c.EgressBytes, c.EgressBytesV4, c.EgressBytesV6),
		rest(c.LiveConns, c.LiveConnsV4, c.LiveConnsV6),
		rest(c.ConnsTotal, c.ConnsTotalV4, c.ConnsTotalV6)
}

// ExtenderReading holds the provider's live control-socket observation.
type ExtenderReading struct {
	Source                 string
	Known                  bool
	Private                bool
	SecretCount            int
	SecretSource           string
	PrivateExtenders       []string
	PrivateExtendersSource string
	PrivateExtendersError  string
	RoleState              string
	OffReason              string
	Running                bool
	Bound                  bool
	ActivatedV4            bool
	ActivatedV6            bool
	Ipv4                   string
	Ipv6                   string
	LastRefusal            string
	DnsPorts               string
	ConnectionCount        int
	// LiveClients is the provider's connection count, the closest real miner
	// figure to clients connected now.
	LiveClients int
	// Served holds cumulative requests served per carrier since the provider
	// process started; the miner keeps no 24h or 7d windows.
	Served ExtenderServed
	// Families is the address-family activation state derived from the
	// provider's ActivatedV4/ActivatedV6 flags and bound addresses.
	Families              []ExtenderFamily
	PeerPingCount         int
	PeerPingCosignedCount int
	PeerPingRejectedCount int
	PeerPingUnknownCount  int
	LastPeerPingTime      int64
	LimitedBySubnetsCount int
	LimitedBySourceCount  int
	Carriers              []ExtenderCarrierStats
	CarrierBytes          []ExtenderCarrierBytes
	// CarrierBytesSinceUnixMs is when the provider's saved lifetime byte totals
	// began. Zero from a provider that does not save them.
	CarrierBytesSinceUnixMs int64
	// ServiceBytes is everything the extender moved, by service. It is empty from
	// a provider that does not count it. ServiceBytesSinceUnixMs is when the saved
	// lifetime counts began, 0 when there are none.
	ServiceBytes            []ExtenderServiceBytes
	ServiceBytesSinceUnixMs int64
	Ports                   []ExtenderPort
	Dns53State              string
	Discovery               *ExtenderDiscovery

	// BindRoute says how an unprivileged provider gets TCP 443 on this host.
	// It is a host reading set by the printing commands, not by the provider.
	BindRoute string
}

var (
	portRoutePlatformFn = func() string { return runtime.GOOS }
	portRouteReadFileFn = os.ReadFile
	portRouteExecCmdFn  = func(name string, args ...string) ([]byte, error) {
		return exec.Command(name, args...).CombinedOutput()
	}
)

// detectBindRoute reports the active route for TCP 443 on Linux; empty
// elsewhere.
func detectBindRoute(binary, user string) string {
	return detectBindRouteWith(portRoutePlatformFn(), binary, user, portRouteReadFileFn, portRouteExecCmdFn)
}

func detectBindRouteWith(platform, binary, user string, readFile func(string) ([]byte, error), execCmd func(string, ...string) ([]byte, error)) string {
	if platform != "linux" {
		return ""
	}
	if user == "root" {
		return "root (no capability or sysctl needed)"
	}
	if readFile != nil {
		if data, err := readFile(extenderSysctlPortStartPath); err == nil {
			if val, err := strconv.Atoi(strings.TrimSpace(string(data))); err == nil && val >= 0 && val <= 443 {
				route := fmt.Sprintf("sysctl: port is available without a file capability (ip_unprivileged_port_start=%d)", val)
				if binary != "" && execCmd != nil {
					if out, err := execCmd("getcap", binary); err == nil && linuxHasBindCapability(binary, string(out)) {
						cmd := setupCommand{name: "sudo", args: []string{"setcap", "-r", binary}}.String()
						route += "; warning: binary still has a file capability, so a provider started with it is non-dumpable and may be unreadable to the updater. You must restart or hand off the provider after removing it. " + cmd
						if strings.TrimSpace(string(out)) != binary+" cap_net_bind_service=ep" {
							route += " removes ALL file capabilities; inspect getcap -n first and preserve other capabilities"
						}
					}
				}
				return route
			}
		}
	}
	if binary != "" && execCmd != nil {
		if out, err := execCmd("getcap", binary); err == nil && linuxHasBindCapability(binary, string(out)) {
			return "capability on the binary (cap_net_bind_service)"
		}
	}
	return "neither"
}

var socketExtenderFn = queryExtenderFromSocket

func queryExtenderFromSocket(p Provider) (*ExtenderReading, error) {
	if p.StateDir == "" {
		return nil, errors.New("no state directory")
	}
	sockPath := filepath.Join(p.StateDir, "provider.sock")
	resp, err := sendSocketRequest(sockPath, controlRequest{Cmd: "extender"})
	if err != nil {
		return nil, extenderSocketError(sockPath, err)
	}
	if !resp.OK || resp.Extender == nil || !resp.Extender.Known {
		return nil, errors.New("extender observation unavailable on control socket")
	}
	ex := resp.Extender
	roleState := "disabled"
	if ex.Enabled {
		switch {
		case ex.ActivatedV4 || ex.ActivatedV6:
			roleState = "active"
		case ex.Revoked:
			roleState = "revoked"
		case ex.ActivationRefused:
			roleState = "refused"
		case ex.ActivationFailed:
			roleState = "activation failed"
		case ex.ListenFailed:
			roleState = "listen failed"
		case ex.Listening:
			roleState = "listening"
		default:
			roleState = "enabled"
		}
	}
	var servedTotal uint64
	for _, c := range ex.Carriers {
		servedTotal += c.Served
	}
	families := []ExtenderFamily{
		{IpVersion: 4, State: familyState(ex.ActivatedV4), Ip: ex.Ipv4},
		{IpVersion: 6, State: familyState(ex.ActivatedV6), Ip: ex.Ipv6},
	}
	return &ExtenderReading{
		Source: SourceControlSocket, Known: ex.Known, Private: ex.Private, SecretCount: ex.SecretCount,
		SecretSource: ex.SecretSource, PrivateExtenders: ex.PrivateExtenders,
		PrivateExtendersSource: ex.PrivateExtendersSource, PrivateExtendersError: ex.PrivateExtendersError,
		RoleState: roleState, OffReason: ex.OffReason, Running: ex.Enabled, Bound: ex.Listening,
		ActivatedV4: ex.ActivatedV4, ActivatedV6: ex.ActivatedV6,
		Ipv4: ex.Ipv4, Ipv6: ex.Ipv6, LastRefusal: ex.LastActivationError,
		DnsPorts: ex.DnsPorts, ConnectionCount: ex.ConnectionCount, LiveClients: ex.ConnectionCount,
		Served: ExtenderServed{ProcessServed: servedTotal, WindowsUnavailable: true}, Families: families,
		PeerPingCount: ex.PeerPingCount, PeerPingCosignedCount: ex.PeerPingCosignedCount,
		PeerPingRejectedCount: ex.PeerPingRejectedCount, PeerPingUnknownCount: ex.PeerPingUnknownCount,
		LastPeerPingTime: ex.LastPeerPingTime, LimitedBySubnetsCount: ex.LimitedBySubnetsCount,
		LimitedBySourceCount: ex.LimitedBySourceCount, Carriers: ex.Carriers, CarrierBytes: ex.CarrierBytes, CarrierBytesSinceUnixMs: ex.CarrierBytesSinceUnixMs,
		ServiceBytes: ex.ServiceBytes, ServiceBytesSinceUnixMs: ex.ServiceBytesSinceUnixMs,
		Ports: ex.Ports, Dns53State: ex.Dns53State,
		Discovery: ex.Discovery,
	}, nil
}

// familyState maps the provider's per-family activation flag to the family
// state the blend ribbon shows.
func familyState(activated bool) string {
	if activated {
		return "activated"
	}
	return "not_active"
}

// Windows can report a network error when the Unix socket path does not exist.
func extenderSocketError(sockPath string, err error) error {
	_, statErr := os.Stat(sockPath)
	if errors.Is(err, os.ErrNotExist) || errors.Is(err, syscall.ECONNREFUSED) || errors.Is(statErr, os.ErrNotExist) {
		return fmt.Errorf("provider not running: no control socket: %w", err)
	}
	return fmt.Errorf("control socket unavailable: %w", err)
}

func ReadExtenderStatus(p Provider) ExtenderReading {
	if reading, err := socketExtenderFn(p); err == nil && reading != nil {
		return *reading
	}
	return ExtenderReading{Source: SourceUnknown, RoleState: "unavailable"}
}

func formatExtenderBlock(w io.Writer, reading ExtenderReading) {
	if reading.Source != SourceControlSocket {
		fmt.Fprintln(w, "\nExtender: unavailable")
		if reading.BindRoute != "" {
			fmt.Fprintf(w, "  Port route:        %s\n", reading.BindRoute)
		}
		return
	}
	fmt.Fprintf(w, "\nExtender:\n  Source:            %s\n  Role state:        %s\n", reading.Source, reading.RoleState)
	if reading.Private {
		fmt.Fprintf(w, "  Private mode:      %d shared secret(s) from %s; public activation and discovery skipped\n", reading.SecretCount, reading.SecretSource)
	}
	if len(reading.PrivateExtenders) > 0 {
		fmt.Fprintf(w, "  Private extender:  %s (from %s)\n", strings.Join(reading.PrivateExtenders, ", "), reading.PrivateExtendersSource)
	}
	if reading.PrivateExtendersError != "" {
		fmt.Fprintf(w, "  Private extender:  INVALID: %s\n", reading.PrivateExtendersError)
	}
	if reading.OffReason != "" {
		fmt.Fprintf(w, "  Reason:            %s\n", reading.OffReason)
	}
	if reading.BindRoute != "" {
		fmt.Fprintf(w, "  Port route:        %s\n", reading.BindRoute)
	}
	fmt.Fprintf(w, "  Listening:         %t\n  IPv4 activated:    %t\n  IPv6 activated:    %t\n", reading.Bound, reading.ActivatedV4, reading.ActivatedV6)
	if reading.Ipv4 != "" {
		fmt.Fprintf(w, "  IPv4:              %s\n", reading.Ipv4)
	}
	if reading.Ipv6 != "" {
		fmt.Fprintf(w, "  IPv6:              %s\n", reading.Ipv6)
	}
	if len(reading.Ports) > 0 {
		var ports []string
		for _, port := range reading.Ports {
			switch {
			case port.Disabled:
				ports = append(ports, port.Name+" disabled by setting")
			case port.Name == "webrtc" && port.Up:
				// webrtc binds no port; it offers the host over the direct slot
				ports = append(ports, port.Name+" active")
			case port.Up:
				ports = append(ports, port.Name+" bound")
			case port.Reason == "not_requested":
				ports = append(ports, port.Name+" not requested")
			case port.Reason == "unverified":
				ports = append(ports, port.Name+" requested, unverified")
			case port.Reason != "":
				text, _ := extenderPortReasonText(port.Reason)
				ports = append(ports, fmt.Sprintf("%s not bound (%s)", port.Name, text))
			case port.Error != "":
				ports = append(ports, fmt.Sprintf("%s not bound (%s)", port.Name, port.Error))
			default:
				ports = append(ports, port.Name+" not bound")
			}
		}
		fmt.Fprintf(w, "  Ports:             %s\n", strings.Join(ports, ", "))
	} else if reading.DnsPorts != "" {
		fmt.Fprintf(w, "  DNS ports:         %s\n", reading.DnsPorts)
	}
	if reading.LastRefusal != "" {
		fmt.Fprintf(w, "  Activation error:  %s\n", reading.LastRefusal)
	}
	fmt.Fprintf(w, "  Connections:       %d\n", reading.ConnectionCount)
	formatExtenderCarrierStats(w, reading.Carriers)
	formatExtenderTraffic(w, reading.CarrierBytes)
	formatExtenderServiceBytes(w, reading)
}

func formatExtenderCarrierStats(w io.Writer, carriers []ExtenderCarrierStats) {
	if len(carriers) == 0 {
		return
	}
	fmt.Fprintln(w, "  Carriers:")
	for _, c := range carriers {
		line := fmt.Sprintf("    %-9s served %d, refused %d", c.Carrier+":", c.Served, c.Refused)
		if len(c.RefusalsByStage) > 0 {
			stages := make([]string, 0, len(c.RefusalsByStage))
			for stage := range c.RefusalsByStage {
				stages = append(stages, stage)
			}
			slices.SortFunc(stages, func(a, b string) int {
				if c.RefusalsByStage[a] != c.RefusalsByStage[b] {
					if c.RefusalsByStage[a] > c.RefusalsByStage[b] {
						return -1
					}
					return 1
				}
				return strings.Compare(a, b)
			})
			parts := make([]string, 0, len(stages))
			for _, stage := range stages {
				parts = append(parts, fmt.Sprintf("%s %d", stage, c.RefusalsByStage[stage]))
			}
			line += " (" + strings.Join(parts, ", ") + ")"
		}
		fmt.Fprintln(w, line)
	}
}

// formatExtenderTraffic prints the traffic this extender relayed, per carrier, in
// human units. "in" is from clients and "out" is to clients. A carrier that
// counted any family figures gets an ipv4 and an ipv6 row under it, aligned
// with the carrier row, so the split reads as part of the same table.
func formatExtenderTraffic(w io.Writer, carriers []ExtenderCarrierBytes) {
	if len(carriers) == 0 {
		return
	}
	fmt.Fprintln(w, "  Traffic relayed (since the provider started):")
	fmt.Fprintf(w, "    %-9s %11s %11s %12s %12s  %s\n", "carrier", "in", "out", "rate in", "rate out", "connections")
	row := func(name string, in, out uint64, rateIn, rateOut string, live, total uint64) {
		fmt.Fprintf(w, "    %-9s %11s %11s %12s %12s  %d now, %d total\n", name,
			formatBytes(float64(in)), formatBytes(float64(out)), rateIn, rateOut, live, total)
	}
	var in, out uint64
	for _, c := range carriers {
		in += c.IngressBytes
		out += c.EgressBytes
		row(c.Carrier+":", c.IngressBytes, c.EgressBytes,
			formatBytes(float64(c.RateInBps))+"/s", formatBytes(float64(c.RateOutBps))+"/s", c.LiveConns, c.ConnsTotal)
		if c.IngressBytesV4 > 0 || c.EgressBytesV4 > 0 || c.LiveConnsV4 > 0 || c.ConnsTotalV4 > 0 ||
			c.IngressBytesV6 > 0 || c.EgressBytesV6 > 0 || c.LiveConnsV6 > 0 || c.ConnsTotalV6 > 0 {
			// The rate rings cover the carrier as a whole: a family has no
			// rate of its own, so the column is left blank rather than zeroed.
			row("  ipv4:", c.IngressBytesV4, c.EgressBytesV4, "-", "-", c.LiveConnsV4, c.ConnsTotalV4)
			row("  ipv6:", c.IngressBytesV6, c.EgressBytesV6, "-", "-", c.LiveConnsV6, c.ConnsTotalV6)
		}
		if in, out, live, total := c.unknownFamily(); in > 0 || out > 0 || live > 0 || total > 0 {
			row("  unknown:", in, out, "-", "-", live, total)
		}
	}
	fmt.Fprintf(w, "    %-9s %11s %11s\n", "all:", formatBytes(float64(in)), formatBytes(float64(out)))
}

func udp53ThresholdStatus(platform string, readFile func(string) ([]byte, error)) string {
	if platform != "linux" {
		return "UDP 53 sysctl threshold: not applicable on this platform"
	}
	data, err := readFile(extenderSysctlPortStartPath)
	if err != nil {
		return "UDP 53 sysctl threshold: unknown"
	}
	value, err := strconv.Atoi(strings.TrimSpace(string(data)))
	if err != nil || value < 0 || value > 65535 {
		return "UDP 53 sysctl threshold: unknown"
	}
	if value <= 53 {
		return fmt.Sprintf("UDP 53 sysctl threshold: in force (live value %d)", value)
	}
	return fmt.Sprintf("UDP 53 sysctl threshold: not in force (live value %d)", value)
}
