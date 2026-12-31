package miner

import (
	"net"
	"os"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/urnetwork/connect/extender"
	"github.com/urnetwork/sdk"
)

// extender_detail.go carries the extender's descriptive fields for the control
// reply only.
//
// providerExtenderObservation stays a closed set of scalar facts: the listener
// compares it with == to decide whether anything changed, and the diagnostic
// record is built from it. Free text and live counters must not join it, or
// every ping would count as a change and an SDK error string would sit inside a
// type whose contract is that arbitrary text never reaches the output. The
// detail travels beside it and is read only by `urnet-tools extender status`
// and `top`.

// extenderDetailTextMax bounds each free-text field. The SDK error text is not
// bounded, and this reply is read over a local socket by a terminal.
const extenderDetailTextMax = 512

// extenderCarrierReading holds cumulative served and refused counts for one carrier.
type extenderCarrierReading struct {
	Carrier         string            `json:"carrier"`
	Served          uint64            `json:"served"`
	Refused         uint64            `json:"refused"`
	RefusalsByStage map[string]uint64 `json:"refusals_by_stage,omitempty"`
}

// extenderCarrierBytesReading is the traffic this extender relayed on one carrier: the
// cumulative bytes on each side, the rate at the last sample, the relayed connections
// open now and opened since the process started, and the last minutes of ingress plus
// egress as whole KiB. These are bytes this extender relayed, not earnings: the network
// credits contracts.
type extenderCarrierBytesReading struct {
	Carrier      string   `json:"carrier"`
	IngressBytes uint64   `json:"ingress_bytes"`
	EgressBytes  uint64   `json:"egress_bytes"`
	RateInBps    uint64   `json:"rate_in_bps,omitempty"`
	RateOutBps   uint64   `json:"rate_out_bps,omitempty"`
	LiveConns    uint64   `json:"live_conns"`
	ConnsTotal   uint64   `json:"conns_total"`
	Minutes      []uint32 `json:"minutes,omitempty"`
	// The IP family split of the same figures. Every relayed byte and
	// connection is counted in exactly one family, so the IPv4 figure above
	// is the sum of the two here. Omitted while both are zero.
	IngressBytesV4 uint64 `json:"ingress_bytes_v4,omitempty"`
	IngressBytesV6 uint64 `json:"ingress_bytes_v6,omitempty"`
	EgressBytesV4  uint64 `json:"egress_bytes_v4,omitempty"`
	EgressBytesV6  uint64 `json:"egress_bytes_v6,omitempty"`
	LiveConnsV4    uint64 `json:"live_conns_v4,omitempty"`
	LiveConnsV6    uint64 `json:"live_conns_v6,omitempty"`
	ConnsTotalV4   uint64 `json:"conns_total_v4,omitempty"`
	ConnsTotalV6   uint64 `json:"conns_total_v6,omitempty"`

	// What this carrier has relayed over the provider's lifetime, kept across
	// restarts (extender_bytes_tally.go). The detail's CarrierBytesSinceUnixMs
	// says when the count began.
	LifetimeIngressBytes   uint64 `json:"lifetime_ingress_bytes,omitempty"`
	LifetimeEgressBytes    uint64 `json:"lifetime_egress_bytes,omitempty"`
	LifetimeIngressBytesV4 uint64 `json:"lifetime_ingress_bytes_v4,omitempty"`
	LifetimeIngressBytesV6 uint64 `json:"lifetime_ingress_bytes_v6,omitempty"`
	LifetimeEgressBytesV4  uint64 `json:"lifetime_egress_bytes_v4,omitempty"`
	LifetimeEgressBytesV6  uint64 `json:"lifetime_egress_bytes_v6,omitempty"`
}

type providerExtenderDetail struct {
	OffReason           string `json:"off_reason,omitempty"`
	Ipv4                string `json:"ipv4,omitempty"`
	Ipv6                string `json:"ipv6,omitempty"`
	LastActivationError string `json:"last_activation_error,omitempty"`
	// ListenError is the SDK's per-carrier bind/lost error text
	// ("<carrier>: <error>; ..."), carriers stopped by failure only.
	ListenError           string                   `json:"listen_error,omitempty"`
	DnsPorts              string                   `json:"dns_ports,omitempty"`
	ConnectionCount       int                      `json:"connection_count,omitempty"`
	PeerPingCount         int                      `json:"peer_ping_count,omitempty"`
	PeerPingCosignedCount int                      `json:"peer_ping_cosigned_count,omitempty"`
	PeerPingRejectedCount int                      `json:"peer_ping_rejected_count,omitempty"`
	PeerPingUnknownCount  int                      `json:"peer_ping_unknown_count,omitempty"`
	LastPeerPingTime      int64                    `json:"last_peer_ping_time,omitempty"`
	LimitedBySubnetsCount int                      `json:"limited_by_subnets_count,omitempty"`
	LimitedBySourceCount  int                      `json:"limited_by_source_count,omitempty"`
	Carriers              []extenderCarrierReading `json:"carriers,omitempty"`
	// CarrierBytes is the traffic this extender relayed, per carrier.
	CarrierBytes []extenderCarrierBytesReading `json:"carrier_bytes,omitempty"`
	// CarrierBytesSinceUnixMs is when the saved lifetime byte totals began.
	CarrierBytesSinceUnixMs int64 `json:"carrier_bytes_since_unix_ms,omitempty"`
	// ServiceBytes is every byte the extender moved, by service, and
	// ServiceBytesSinceUnixMs when its saved lifetime totals began.
	ServiceBytes            []extenderServiceBytesReading `json:"service_bytes,omitempty"`
	ServiceBytesSinceUnixMs int64                         `json:"service_bytes_since_unix_ms,omitempty"`
	Ports                   []extenderPortReading         `json:"ports,omitempty"`
	Dns53State              string                        `json:"dns53_state,omitempty"`
	// WebRtcCarrier is true while the extender offers the peer-to-peer webrtc
	// carrier. It binds no port; the control reading lists it as a carrier port.
	WebRtcCarrier bool `json:"webrtc_carrier,omitempty"`
	// Private mode and the operator's private extender override, metadata
	// only: secret values never leave the provider process or the 0600 file.
	Private                bool     `json:"private,omitempty"`
	SecretCount            int      `json:"secret_count,omitempty"`
	SecretSource           string   `json:"secret_source,omitempty"`
	PrivateExtenders       []string `json:"private_extenders,omitempty"`
	PrivateExtendersSource string   `json:"private_extenders_source,omitempty"`
	PrivateExtendersError  string   `json:"private_extenders_error,omitempty"`
}

// extenderPortReading reports status for one extender carrier port.
type extenderPortReading struct {
	Name     string `json:"name"`
	Up       bool   `json:"up"`
	Error    string `json:"error,omitempty"`
	Disabled bool   `json:"disabled,omitempty"`
	// Reason says why a port that is not up is down: address_in_use,
	// permission_denied, unknown or not_requested.
	Reason string `json:"reason,omitempty"`
}

var dns53States = []string{
	"bound", "disabled", "address_in_use", "permission_denied", "unknown", "not_requested", "pending",
}

// dns53ProbeFunc probes whether port 53 can bind on UDP. It can be overridden in tests.
var dns53ProbeFunc = defaultDns53Probe

func defaultDns53Probe() error {
	pc, err := net.ListenPacket("udp", ":53")
	if err == nil {
		pc.Close()
		return nil
	}
	return err
}

func dnsPortsContain(dnsPorts, port string) bool {
	fields := strings.FieldsFunc(dnsPorts, func(r rune) bool {
		return r == ',' || r == ' ' || r == ';'
	})
	for _, f := range fields {
		if f == port {
			return true
		}
	}
	return false
}

func dnsPortsContain53(dnsPorts string) bool { return dnsPortsContain(dnsPorts, "53") }

// listenCarrierErrors parses the SDK status ListenError text into per-carrier
// bind errors: "<carrier>: <error>" entries joined by "; ".
func listenCarrierErrors(text string) map[string]string {
	out := map[string]string{}
	for _, part := range strings.Split(text, "; ") {
		carrier, msg, ok := strings.Cut(strings.TrimSpace(part), ": ")
		if !ok {
			continue
		}
		switch carrier {
		case "tcp", "quic", "dns":
			out[carrier] = strings.TrimSpace(msg)
		}
	}
	return out
}

func detailListenError(detail *providerExtenderDetail, carrier string) string {
	if detail == nil {
		return ""
	}
	return listenCarrierErrors(detail.ListenError)[carrier]
}

// bindReasonFromText classifies the SDK's listen error text (the only form the
// status carries) for the port reason shown to an operator.
func bindReasonFromText(msg string) string {
	lower := strings.ToLower(msg)
	switch {
	case strings.Contains(lower, "address already in use"):
		return BindFailureAddressInUse
	case strings.Contains(lower, "permission denied"), strings.Contains(lower, "operation not permitted"):
		return BindFailurePermissionDenied
	default:
		return BindFailureUnknown
	}
}

func determineDns53State(obs *providerExtenderObservation, detail *providerExtenderDetail, state *controlState) string {
	if state != nil {
		if v, ok := state.get("extender_udp53"); ok {
			if strings.EqualFold(strings.TrimSpace(v), "off") {
				return "disabled"
			}
		} else if !extenderCarrierEnvEnabled("extender_udp53", os.Getenv) {
			return "not_requested"
		}
	} else if disabled, explicit := extenderCarrierDisabled("extender_udp53", os.Getenv); explicit && disabled {
		return "not_requested"
	}
	switch strings.ToLower(strings.TrimSpace(os.Getenv("URNETWORK_EXTENDER_DNS53"))) {
	case "off", "0", "false", "no":
		return "not_requested"
	}
	if msg := detailListenError(detail, "dns"); msg != "" {
		return bindReasonFromText(msg)
	}
	if detail != nil && dnsPortsContain53(detail.DnsPorts) {
		return "bound"
	}
	if obs == nil || !obs.Known || !obs.Enabled || !obs.Listening {
		return "pending"
	}
	if dns53ProbeFunc != nil {
		err := dns53ProbeFunc()
		if err != nil {
			if reason := ClassifyBindError(err); reason != "" {
				return reason
			}
			return BindFailureUnknown
		}
	}
	return "pending"
}

func buildExtenderPortReadings(obs *providerExtenderObservation, detail *providerExtenderDetail, state *controlState) []extenderPortReading {
	if obs == nil || !obs.Known {
		return nil
	}
	cfg := extenderCarrierConfigFromState(state)
	var ports []extenderPortReading
	// A port is Up only from an observed bind result this process has: the SDK
	// reports failed carriers in ListenError and the bound DNS ports in
	// DnsPorts. Anything else requested is unverified, not claimed bound.
	portReading := func(name string, requested bool, carrier string, bound bool) extenderPortReading {
		if !requested {
			return extenderPortReading{Name: name, Disabled: true}
		}
		if msg := detailListenError(detail, carrier); msg != "" {
			return extenderPortReading{Name: name, Error: extenderDetailText(msg), Reason: bindReasonFromText(msg)}
		}
		if bound {
			return extenderPortReading{Name: name, Up: true}
		}
		return extenderPortReading{Name: name, Reason: "unverified"}
	}
	dns4053Bound := obs.Listening
	if detail != nil {
		dns4053Bound = obs.Listening && dnsPortsContain(detail.DnsPorts, "4053")
	}
	ports = append(ports,
		portReading("tcp 443", cfg.tcp443, "tcp", obs.Listening),
		portReading("udp 443", cfg.udp443, "quic", obs.Listening),
		portReading("dns 4053", cfg.udp4053, "dns", dns4053Bound),
	)
	dns53 := determineDns53State(obs, detail, state)
	switch dns53 {
	case "disabled":
		ports = append(ports, extenderPortReading{Name: "dns 53", Disabled: true})
	case "bound":
		ports = append(ports, extenderPortReading{Name: "dns 53", Up: true})
	case "pending":
		// nothing is known until the role finishes binding
	default:
		ports = append(ports, extenderPortReading{Name: "dns 53", Reason: dns53})
	}
	if detail != nil && detail.WebRtcCarrier {
		ports = append(ports, extenderPortReading{Name: "webrtc", Up: true})
	}
	return ports
}

// providerExtenderControlReading is the control reply's extender object: the
// observation's keys and the detail's keys in one flat JSON object.
type providerExtenderControlReading struct {
	providerExtenderObservation
	providerExtenderDetail
}

// extenderDetailText makes one descriptive field safe to put on the control
// reply: control characters (a terminal escape in an error string would be
// executed by the reader's terminal) become spaces, runs of whitespace
// collapse, and the length is bounded without cutting a UTF-8 sequence.
func extenderDetailText(s string) string {
	s = strings.Map(func(r rune) rune {
		if unicode.IsControl(r) {
			return ' '
		}
		return r
	}, s)
	s = strings.Join(strings.Fields(s), " ")
	if len(s) <= extenderDetailTextMax {
		return s
	}
	cut := extenderDetailTextMax
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return s[:cut]
}

// extenderDetailError is extenderDetailText for the SDK's activation error,
// which is arbitrary text from outside this process (a server reply, a
// network error quoting a URL). It is redacted with the same rules the
// incident bundle uses before it can reach `extender status` or `top`.
// Redaction runs on the full text first so a secret straddling the length
// bound is not left half-visible.
func extenderDetailError(s string) string {
	return extenderDetailText(incidentRedact(s))
}

func extenderDetailFromStatus(status *sdk.ExtenderProvideStatus) providerExtenderDetail {
	if status == nil {
		return providerExtenderDetail{}
	}
	return providerExtenderDetail{
		Ipv4:                  extenderDetailText(status.Ipv4),
		Ipv6:                  extenderDetailText(status.Ipv6),
		LastActivationError:   extenderDetailError(status.LastActivationError),
		ListenError:           extenderDetailText(status.ListenError),
		DnsPorts:              extenderDetailText(status.DnsPorts),
		ConnectionCount:       status.ConnectionCount,
		PeerPingCount:         status.PeerPingCount,
		PeerPingCosignedCount: status.PeerPingCosignedCount,
		PeerPingRejectedCount: status.PeerPingRejectedCount,
		PeerPingUnknownCount:  status.PeerPingUnknownCount,
		LastPeerPingTime:      status.LastPeerPingTime,
		LimitedBySubnetsCount: status.LimitedBySubnetsCount,
		LimitedBySourceCount:  status.LimitedBySourceCount,
		WebRtcCarrier:         status.WebRtcCarrier,
	}
}

func extenderCarrierReadings(base []extenderCarrierReading) []extenderCarrierReading {
	if len(base) > 0 {
		return slices.Clone(base)
	}
	servedByCarrier := extender.ProcessCarrierServedCounts()
	refusalsByCarrier := extender.ProcessCarrierRefusalCounts()
	carriers := extender.ExtenderCarrierPorts()
	out := make([]extenderCarrierReading, 0, len(carriers))
	for _, carrier := range carriers {
		served := servedByCarrier[carrier]
		stages := refusalsByCarrier[carrier]
		var refused uint64
		for _, count := range stages {
			refused += count
		}
		var byStage map[string]uint64
		if len(stages) > 0 {
			byStage = stages
		}
		out = append(out, extenderCarrierReading{
			Carrier:         carrier,
			Served:          served,
			Refused:         refused,
			RefusalsByStage: byStage,
		})
	}
	return out
}

// extenderBytesSample keeps the rate samples at least a second apart, however many
// readers (the control reply, the metrics scrape) ask in a short time.
var extenderBytesSample struct {
	sync.Mutex
	last time.Time
}

// extenderCarrierBytesReadings reads the process wide relayed traffic in the canonical
// carrier order, after folding a sample into the rates and the minute history when the
// last one is a second old.
func extenderCarrierBytesReadings(now time.Time) []extenderCarrierBytesReading {
	extenderBytesSample.Lock()
	if extenderBytesSample.last.IsZero() || now.Sub(extenderBytesSample.last) >= time.Second {
		extender.SampleProcessCarrierRates(now)
		extenderBytesSample.last = now
	}
	extenderBytesSample.Unlock()
	stats, _, lifetime := extenderBytesObserveProcess(now)
	out := extenderCarrierBytesReadingsFrom(stats)
	for i := range out {
		l := lifetime[out[i].Carrier]
		out[i].LifetimeIngressBytes, out[i].LifetimeEgressBytes = l.IngressBytes, l.EgressBytes
		out[i].LifetimeIngressBytesV4, out[i].LifetimeIngressBytesV6 = l.IngressBytesV4, l.IngressBytesV6
		out[i].LifetimeEgressBytesV4, out[i].LifetimeEgressBytesV6 = l.EgressBytesV4, l.EgressBytesV6
	}
	return out
}

// extenderCarrierBytesReadingsFrom lays one process-wide stats reading out in
// the canonical carrier order.
func extenderCarrierBytesReadingsFrom(stats map[string]extender.ExtenderCarrierByteStats) []extenderCarrierBytesReading {
	carriers := extender.ExtenderCarrierPorts()
	out := make([]extenderCarrierBytesReading, 0, len(carriers))
	for _, carrier := range carriers {
		s := stats[carrier]
		out = append(out, extenderCarrierBytesReading{
			Carrier: carrier, IngressBytes: s.IngressBytes, EgressBytes: s.EgressBytes,
			RateInBps: s.RateInBps, RateOutBps: s.RateOutBps,
			LiveConns: s.LiveConns, ConnsTotal: s.ConnsTotal, Minutes: s.Minutes,
			IngressBytesV4: s.IngressBytesV4, IngressBytesV6: s.IngressBytesV6,
			EgressBytesV4: s.EgressBytesV4, EgressBytesV6: s.EgressBytesV6,
			LiveConnsV4: s.LiveConnsV4, LiveConnsV6: s.LiveConnsV6,
			ConnsTotalV4: s.ConnsTotalV4, ConnsTotalV6: s.ConnsTotalV6,
		})
	}
	return out
}
