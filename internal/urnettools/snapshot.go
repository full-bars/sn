package urnettools

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"golang.org/x/term"
)

// NodeSnapshot is the client-side mirror of the provider's live status
// snapshot (schema v1, see testdata/livestatus). Fields are only ever added
// by the provider, never renamed or removed, and readers ignore fields they
// do not know. Optional fields are pointers: the provider omits what the
// platform cannot supply, and nil must stay distinguishable from zero.
type NodeSnapshot struct {
	V               int              `json:"v"`
	Version         string           `json:"version"`
	PreviousVersion *string          `json:"previous_version,omitempty"`
	StartedAt       string           `json:"started_at,omitempty"`
	Now             string           `json:"now,omitempty"`
	UptimeSeconds   float64          `json:"uptime_seconds"`
	State           string           `json:"state"` // starting, degraded, idle, flowing
	Busy            bool             `json:"busy"`
	RestartPending  bool             `json:"restart_pending"`
	H3Mode          string           `json:"h3_mode,omitempty"`
	Rate            SnapshotRate     `json:"rate"`
	Clients         int              `json:"clients"`
	Sessions        SnapshotSessions `json:"sessions"`
	Proxies         SnapshotProxies  `json:"proxies"`
	// ProxiesKnown is false when the provider could not read proxy.state; nil
	// from a provider that predates the field.
	ProxiesKnown *bool             `json:"proxies_known,omitempty"`
	Pressure     float64           `json:"pressure"`
	Restart      SnapshotRestart   `json:"restart"`
	Resources    SnapshotResources `json:"resources"`
	IdleHint     *string           `json:"idle_hint,omitempty"`
	StateReason  *string           `json:"state_reason,omitempty"`
	// Offline says why the node cannot get online and what to try. Nil while it
	// is online, and from a provider that predates it.
	Offline *SnapshotOffline `json:"offline,omitempty"`
	// Traffic is billable versus total bytes. Nil from a provider that
	// predates it.
	Traffic *SnapshotTraffic `json:"traffic,omitempty"`
	// ClientIDs is the running slots split by how this run's identity
	// started. Nil from a provider that predates the field or has not started
	// a provide run, so zeros never mean "measured, all minted".
	ClientIDs *SnapshotClientIDs `json:"client_ids,omitempty"`
	// Actions are the provider's newest operator and capacity actions, oldest
	// first. Nil from a provider that predates them.
	Actions []SnapshotAction `json:"actions,omitempty"`
	// IdentityRecovery counts identity self-heal events since start.
	IdentityRecovery map[string]uint64 `json:"identity_recovery,omitempty"`
	// ProxyListDamaged reports a saved proxy list that cannot be used. Nil
	// from a provider that predates the field.
	ProxyListDamaged *ProxyListDamage `json:"proxy_list_damaged,omitempty"`
}

// ProxyListDamage mirrors the provider's report of a saved proxy list that
// cannot be used.
type ProxyListDamage struct {
	Path string `json:"path"`
	Off  bool   `json:"off"`
}

// SnapshotOffline mirrors the provider's offline notice.
type SnapshotOffline struct {
	Since   time.Time             `json:"since"`
	Problem string                `json:"problem"`
	Steps   []SnapshotOfflineStep `json:"steps,omitempty"`
}

// SnapshotOfflineStep is one setting to try and what it reveals.
type SnapshotOfflineStep struct {
	Do      string `json:"do"`
	Reveals string `json:"reveals"`
}

// SnapshotAction is one entry of the provider's operator feed. Seq counts up for
// the life of the provider process.
type SnapshotAction struct {
	Seq   uint64 `json:"seq"`
	At    string `json:"at"`
	Level string `json:"level"` // info or warn
	Text  string `json:"text"`
}

// SnapshotTraffic mirrors the provider's traffic block: session byte totals,
// the total-traffic rate that sits beside the billable Rate, and the saved
// lifetime totals when the provider sends them.
type SnapshotTraffic struct {
	// DirectSession also identifies providers reporting process-only session totals.
	DirectSession *SessionBytes `json:"direct_session,omitempty"`

	BillableBytes         uint64  `json:"billable_bytes"`
	TotalBytes            uint64  `json:"total_bytes"`
	LifetimeBillableBytes *uint64 `json:"lifetime_billable_bytes,omitempty"`
	LifetimeTotalBytes    *uint64 `json:"lifetime_total_bytes,omitempty"`
	// LifetimeTrafficSince is when the saved traffic totals began. Nil from a
	// provider that predates the field or has no exact start to show.
	LifetimeTrafficSince *time.Time `json:"lifetime_traffic_since,omitempty"`
	// LifetimeMovedSince dates the moved total alone. Approx means the total
	// includes bytes from before a start was recorded.
	LifetimeMovedSince       *time.Time `json:"lifetime_moved_since,omitempty"`
	LifetimeMovedSinceApprox bool       `json:"lifetime_moved_since_approx,omitempty"`
	TotalNowBps              float64    `json:"total_now_bps"`
	TotalAvg1mBps            float64    `json:"total_avg_1m_bps"`
	TotalAvg5mBps            float64    `json:"total_avg_5m_bps"`
	TotalHistoryBps          []float64  `json:"total_history_bps"` // oldest first, newest last

	// Directions is the same rate and history figures split by rx and tx, and
	// by IP family. Nil from a provider that predates them.
	Directions *SnapshotTrafficDirections `json:"directions,omitempty"`
}

// SnapshotTrafficDirection is one direction's billable or total rate, with the
// same per-second history as SnapshotRate.
type SnapshotTrafficDirection struct {
	NowBps     float64   `json:"now_bps"`
	Avg1mBps   float64   `json:"avg_1m_bps"`
	Avg5mBps   float64   `json:"avg_5m_bps"`
	HistoryBps []float64 `json:"history_bps"`
}

// SnapshotTrafficDirections is the billable versus total split by direction:
// rx (download, toward the client) and tx (upload, away from the client).
type SnapshotTrafficDirections struct {
	BillableRx SnapshotTrafficDirection `json:"billable_rx"`
	BillableTx SnapshotTrafficDirection `json:"billable_tx"`
	TotalRx    SnapshotTrafficDirection `json:"total_rx"`
	TotalTx    SnapshotTrafficDirection `json:"total_tx"`
	// Families is the per-family split, nil from a provider with no IPv6
	// counters to split on.
	Families *SnapshotTrafficFamilies `json:"families,omitempty"`
}

// SnapshotFamilySplit is one directional quantity split by IP family: V4
// derived from the base rate, V6 counted directly.
type SnapshotFamilySplit struct {
	V4 SnapshotTrafficDirection `json:"v4"`
	V6 SnapshotTrafficDirection `json:"v6"`
}

// SnapshotTrafficFamilies is the IP family split of the directional quantities.
type SnapshotTrafficFamilies struct {
	BillableRx SnapshotFamilySplit `json:"billable_rx"`
	BillableTx SnapshotFamilySplit `json:"billable_tx"`
	TotalRx    SnapshotFamilySplit `json:"total_rx"`
	TotalTx    SnapshotFamilySplit `json:"total_tx"`
}

// LiveTraffic is the light reply to the "traffic" command: live counter sums
// and the provider's clock when they were read. top polls it at up to 100ms and
// derives rates from the deltas. The sums drop when a proxy is removed or
// respawns, so a decrease is skipped, not read as negative traffic.
//
// The directional sums and their IPv6 shares are pointers so a provider that
// predates them leaves them nil instead of sending a zero that reads as "no
// IPv6 traffic".
type LiveTraffic struct {
	ProcessEpoch  int64  `json:"process_epoch,omitempty"`
	AtUnixNano    int64  `json:"at_unix_nano"`
	BillableBytes uint64 `json:"billable_bytes"`
	TotalBytes    uint64 `json:"total_bytes"`

	BillableRxBytes *uint64 `json:"billable_rx_bytes,omitempty"`
	BillableTxBytes *uint64 `json:"billable_tx_bytes,omitempty"`
	TotalRxBytes    *uint64 `json:"total_rx_bytes,omitempty"`
	TotalTxBytes    *uint64 `json:"total_tx_bytes,omitempty"`

	BillableRxBytesV6 *uint64 `json:"billable_rx_bytes_v6,omitempty"`
	BillableTxBytesV6 *uint64 `json:"billable_tx_bytes_v6,omitempty"`
	TotalRxBytesV6    *uint64 `json:"total_rx_bytes_v6,omitempty"`
	TotalTxBytesV6    *uint64 `json:"total_tx_bytes_v6,omitempty"`

	// Transports is the per-kind transport block of the reply. Nil from a
	// provider that predates it, which is every provider until the transport
	// counters land in connect.
	Transports *LiveTransports `json:"transports,omitempty"`
}

// LiveTransport is one transport kind's cumulative counters plus its live
// connection gauge. A nil Up means the provider omitted the gauge.
type LiveTransport struct {
	BytesTx         uint64  `json:"bytes_tx"`
	BytesRx         uint64  `json:"bytes_rx"`
	FramesTx        uint64  `json:"frames_tx"`
	FramesRx        uint64  `json:"frames_rx"`
	Up              *int64  `json:"up,omitempty"`
	Attempts        *uint64 `json:"attempts,omitempty"`
	Failures        *uint64 `json:"failures,omitempty"`
	LastErrorClass  string  `json:"last_error_class,omitempty"`
	LastErrorStage  string  `json:"last_error_stage,omitempty"` // optional H3 setup, resolve, dial or auth
	OldestSessionMS *int64  `json:"oldest_session_ms,omitempty"`
	NextRetryMS     *int64  `json:"next_retry_ms,omitempty"`
	DatagramDrops   *uint64 `json:"datagram_drops,omitempty"`
}

// LiveTransports is the per-kind transport block of the traffic reply. A kind
// the provider does not run is absent; h1_websocket and h1_plus are always
// present so a provider with H1+ off reports zero for it. Window shares are
// reported in the order h3, h1_websocket, h1_plus, dns, dns_pump.
type LiveTransports struct {
	H1WebSocket *LiveTransport `json:"h1_websocket,omitempty"`
	H1Plus      *LiveTransport `json:"h1_plus,omitempty"`
	H3          *LiveTransport `json:"h3,omitempty"`
	DNS         *LiveTransport `json:"dns,omitempty"`
	DNSPump     *LiveTransport `json:"dns_pump,omitempty"`
}

// errTrafficUnsupported means the provider predates the "traffic" command. top
// then falls back to the snapshot's own once-a-second rates.
var errTrafficUnsupported = errors.New("provider does not answer the traffic command")

// fetchLiveTraffic asks the provider for its live counters over the control
// socket.
func fetchLiveTraffic(p Provider) (*LiveTraffic, error) {
	if p.StateDir == "" {
		return nil, fmt.Errorf("%w: provider has no state dir", errSnapshotUnavailable)
	}
	resp, err := sendSocketRequestTimeout(filepath.Join(p.StateDir, "provider.sock"), controlRequest{Cmd: "traffic"}, topLightTimeout)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", errSnapshotUnavailable, err)
	}
	if !resp.OK {
		if strings.HasPrefix(resp.Error, "unknown command") {
			return nil, errTrafficUnsupported
		}
		return nil, fmt.Errorf("%w: %s", errSnapshotUnavailable, resp.Error)
	}
	if resp.Traffic == nil {
		return nil, fmt.Errorf("%w: provider returned no traffic", errSnapshotUnavailable)
	}
	// Older replies can include restored bytes in just one half of a split.
	if resp.Traffic.ProcessEpoch == 0 {
		return nil, errTrafficUnsupported
	}
	return resp.Traffic, nil
}

// whyRow returns the label and text of the "why" line for the node's current
// state: the idle hint when idle, the state reason when starting or degraded.
// ok is false when there is nothing to say (flowing, or no text).
func (s *NodeSnapshot) whyRow() (label, text string, ok bool) {
	switch s.State {
	case "idle":
		if s.IdleHint != nil && *s.IdleHint != "" {
			return "why idle", *s.IdleHint, true
		}
	case "starting", "degraded":
		if s.StateReason != nil && *s.StateReason != "" {
			return "why " + s.State, *s.StateReason, true
		}
	}
	return "", "", false
}

// SnapshotRate carries bytes per second. Floats decode integers too, so a
// provider that later reports fractional rates does not break the reader.
type SnapshotRate struct {
	NowBps                 float64 `json:"now_bps"`
	Avg1mBps               float64 `json:"avg_1m_bps"`
	Avg5mBps               float64 `json:"avg_5m_bps"`
	HistoryIntervalSeconds float64 `json:"history_interval_seconds"`
	// HistorySeq is the absolute index of the newest history sample (the count
	// of samples the provider has ever recorded). Zero from a provider that
	// predates it, in which case the graph falls back to the snapshot's clock.
	HistorySeq uint64    `json:"history_seq,omitempty"`
	HistoryBps []float64 `json:"history_bps"` // oldest first, newest last
}

type SnapshotSessions struct {
	PQE       int `json:"pqe"`
	Classical int `json:"classical"`
	// TLSOnly is the live count of peers being served now with no verified
	// end to end session. Nil from a provider that does not report it.
	TLSOnly *int `json:"tls_only,omitempty"`
	// Lifetime is the persisted all-time breakdown across restarts. Nil from
	// a provider that does not report it.
	Lifetime  *SnapshotSessionLifetime `json:"lifetime,omitempty"`
	Handshake *SnapshotHandshake       `json:"handshake,omitempty"`
}

// SnapshotSessionLifetime mirrors the provider's all-time session totals:
// PQE and Classical count sessions opened, TLSOnly counts peers served and
// gone without a verified end to end session. Each is a pointer so a missing
// field stays unknown rather than zero.
type SnapshotSessionLifetime struct {
	PQE       *uint64 `json:"pqe,omitempty"`
	Classical *uint64 `json:"classical,omitempty"`
	TLSOnly   *uint64 `json:"tls_only,omitempty"`
}

type SnapshotHandshake struct {
	Attempts       *int64                   `json:"attempts,omitempty"`
	TLSOK          *int64                   `json:"tls_ok,omitempty"`
	TLSFailed      *int64                   `json:"tls_failed,omitempty"`
	Verified       *int64                   `json:"verified,omitempty"`
	IdentityFailed *int64                   `json:"identity_failed,omitempty"`
	PQE            *int64                   `json:"pqe,omitempty"`
	NoPQE          *int64                   `json:"no_pqe,omitempty"`
	Curves         []SnapshotHandshakeCurve `json:"curves,omitempty"`
}

type SnapshotHandshakeCurve struct {
	Curve string `json:"curve,omitempty"`
	Count *int64 `json:"count,omitempty"`
}

type SnapshotProxies struct {
	// SavedUnreached overlaps live states and is never part of the denominator.
	SavedUnreached int `json:"saved_unreached,omitempty"`

	Held         int   `json:"held,omitempty"`
	HeldUntilMin int64 `json:"held_until_min,omitempty"`
	HeldUntilMax int64 `json:"held_until_max,omitempty"`
	// HeldWhy is the held clients per cause. Nil while nothing is held, or
	// from a provider or platform that does not say why.
	HeldWhy        *SnapshotHeldWhy `json:"held_why,omitempty"`
	Up             int              `json:"up"`
	Degraded       int              `json:"degraded"`
	Connecting     int              `json:"connecting"`
	Dead           int              `json:"dead"`
	DirectExcluded bool             `json:"direct_excluded,omitempty"`
	// Parked is the proxies the trim cap holds back on purpose: not running and
	// not down, so they are not part of the four counts above. A provider that
	// does not report it omits the field.
	Parked int `json:"parked,omitempty"`
	// A provider that predates trim reporting omits these; zeros then mean
	// "not reported", never "uncapped".
	TrimReported  bool   `json:"trim_reported,omitempty"`
	Configured    int    `json:"configured,omitempty"`
	TrimCap       int    `json:"trim_cap,omitempty"`
	TrimCapSource string `json:"trim_cap_source,omitempty"`

	// Scan is the one-shot capability scan's progress, omitted by a provider
	// that has not started one.
	Scan *SnapshotProxyScan `json:"scan,omitempty"`
	// Direct is the box's native capability, never counted as a proxy.
	Direct *SnapshotDirectCapability `json:"direct,omitempty"`
	// ClientIPv6 counts clients' IPv6 dials through proxies, over restarts.
	// Nil from a provider that does not count them.
	ClientIPv6 *SnapshotClientIPv6 `json:"client_ipv6,omitempty"`
}

// SnapshotClientIPv6 sums those dials. Rescued are the ones the former
// per-proxy rule would have refused that connected.
type SnapshotClientIPv6 struct {
	OK      uint64 `json:"ok"`
	Failed  uint64 `json:"failed"`
	Rescued uint64 `json:"rescued"`
	// Bytes and DirectBytes are the billable IPv6 traffic through the current
	// proxies and on the direct connection, over restarts.
	Bytes       uint64 `json:"billable_bytes"`
	DirectBytes uint64 `json:"direct_billable_bytes"`
}

// SnapshotProxyScan mirrors the provider's one-shot scan state.
type SnapshotProxyScan struct {
	Running bool      `json:"running"`
	Started time.Time `json:"started,omitempty"`
	Checked int       `json:"checked"`
	Total   int       `json:"total"`
	Reason  string    `json:"reason,omitempty"`
}

// SnapshotDirectCapability is display-only; it is not a proxy.
type SnapshotDirectCapability struct {
	UDP     string    `json:"udp,omitempty"`
	IPv6    string    `json:"ipv6,omitempty"`
	TCPExit string    `json:"tcp_exit,omitempty"`
	UDPExit string    `json:"udp_exit,omitempty"`
	At      time.Time `json:"at,omitempty"`
}

// SnapshotClientIDs is the running provider slots by how this run's identity
// started: reused from a stored login, or minted. Per run, not a lifetime
// total.
type SnapshotClientIDs struct {
	Reused int `json:"reused"`
	Minted int `json:"minted"`
}

type SnapshotRestart struct {
	Reason        string `json:"reason"` // update, hotswap, manual, clean, unclean, first-start
	CleanShutdown bool   `json:"clean_shutdown"`
}

type SnapshotResources struct {
	HeapInuseBytes uint64  `json:"heap_inuse_bytes"`
	MemLimitBytes  *uint64 `json:"mem_limit_bytes,omitempty"`
	RSSBytes       *uint64 `json:"rss_bytes,omitempty"`
	// CPUSeconds is the CPU time the provider process has used. top turns the
	// change between polls into a load. Nil from a provider that does not send it.
	CPUSeconds *float64 `json:"cpu_seconds,omitempty"`
	// CPUAtUnixMilli is when the provider read CPUSeconds. Nil from a provider
	// that does not send it.
	CPUAtUnixMilli *int64                 `json:"cpu_at_unix_milli,omitempty"`
	Goroutines     int                    `json:"goroutines"`
	OpenFDs        *int                   `json:"open_fds,omitempty"`
	FDLimit        *int                   `json:"fd_limit,omitempty"`
	Threads        *uint64                `json:"threads,omitempty"`
	TasksMax       *uint64                `json:"tasks_max,omitempty"`
	SwapUsedBytes  *uint64                `json:"swap_used_bytes,omitempty"`
	SwapTotalBytes *uint64                `json:"swap_total_bytes,omitempty"`
	Host           *SnapshotHostResources `json:"host,omitempty"`
}

// SnapshotHostResources reports the Linux system visible through procfs.
// A nil field means the kernel did not supply that reading.
type SnapshotHostResources struct {
	CPUBusyJiffies    *uint64 `json:"cpu_busy_jiffies,omitempty"`
	CPUTotalJiffies   *uint64 `json:"cpu_total_jiffies,omitempty"`
	CPUCores          *uint64 `json:"cpu_cores,omitempty"`
	MemTotalBytes     *uint64 `json:"mem_total_bytes,omitempty"`
	MemFreeBytes      *uint64 `json:"mem_free_bytes,omitempty"`
	MemAvailableBytes *uint64 `json:"mem_available_bytes,omitempty"`
	BuffersBytes      *uint64 `json:"buffers_bytes,omitempty"`
	CachedBytes       *uint64 `json:"cached_bytes,omitempty"`
	SwapTotalBytes    *uint64 `json:"swap_total_bytes,omitempty"`
	SwapFreeBytes     *uint64 `json:"swap_free_bytes,omitempty"`
}

// errSnapshotUnavailable means no snapshot could be had: the provider is not
// running, its socket is unreachable, or it predates the "snapshot" command.
// Callers skip the live block on it; only --json turns it into an error.
var errSnapshotUnavailable = errors.New("live status unavailable")

// fetchSnapshot asks the provider for its live snapshot over the control
// socket. Every failure to obtain one wraps errSnapshotUnavailable so a
// caller can skip the live block with a single errors.Is check.
func fetchSnapshot(p Provider) (*NodeSnapshot, error) {
	snap, _, err := fetchSnapshotRaw(p)
	return snap, err
}

// fetchSnapshotRaw is fetchSnapshot that also returns the snapshot object
// exactly as the provider sent it, so --json can print fields this build of
// the tool does not know about.
func fetchSnapshotRaw(p Provider) (*NodeSnapshot, json.RawMessage, error) {
	if p.StateDir == "" {
		return nil, nil, fmt.Errorf("%w: provider has no state dir", errSnapshotUnavailable)
	}
	sockPath := filepath.Join(p.StateDir, "provider.sock")
	resp, err := sendSocketRequest(sockPath, controlRequest{Cmd: "snapshot"})
	if err != nil {
		return nil, nil, fmt.Errorf("%w: %w", errSnapshotUnavailable, err)
	}
	if !resp.OK || resp.Snapshot == nil {
		reason := resp.Error
		if reason == "" {
			reason = "provider returned no snapshot"
		}
		return nil, nil, fmt.Errorf("%w: %s", errSnapshotUnavailable, reason)
	}
	var raw struct {
		Snapshot json.RawMessage `json:"snapshot"`
	}
	if err := json.Unmarshal(resp.Raw, &raw); err != nil {
		return nil, nil, fmt.Errorf("%w: %w", errSnapshotUnavailable, err)
	}
	return resp.Snapshot, raw.Snapshot, nil
}

// printSnapshotJSON prints the provider's raw snapshot for scripts. When no
// snapshot is available it says why and returns an error (non-zero exit).
// When discoveryCutShort is set the document also carries
// "discovery_cut_short": true; it is absent otherwise, so existing consumers
// see the provider's snapshot byte for byte.
func printSnapshotJSON(p Provider, discoveryCutShort bool) error {
	_, raw, err := fetchSnapshotFn(p)
	if err != nil {
		return fmt.Errorf("no live status from %s: %w (is the provider running and new enough to answer \"snapshot\"?)", providerLabel(p), err)
	}
	if discoveryCutShort {
		var doc map[string]json.RawMessage
		if err := json.Unmarshal(raw, &doc); err != nil {
			return fmt.Errorf("live status from %s is not valid JSON: %w", providerLabel(p), err)
		}
		doc["discovery_cut_short"] = json.RawMessage("true")
		if raw, err = json.Marshal(doc); err != nil {
			return err
		}
	}
	var out bytes.Buffer
	if err := json.Indent(&out, raw, "", "  "); err != nil {
		return fmt.Errorf("live status from %s is not valid JSON: %w", providerLabel(p), err)
	}
	out.WriteByte('\n')
	_, err = os.Stdout.Write(out.Bytes())
	return err
}

// statusLiveOpts reads the drawing options for stdout.
func statusLiveOpts() liveOpts {
	fd := int(os.Stdout.Fd())
	isTTY := term.IsTerminal(fd)
	width := 0
	if isTTY {
		if w, _, err := term.GetSize(fd); err == nil {
			width = w
		}
	}
	return liveOptsFromEnv(isTTY, width)
}

// printLiveBlock appends the live section under the classic status output
// when the provider answers, and prints a short socket hint when a running
// provider's control socket does not answer.
func printLiveBlock(p Provider) {
	snap, _, err := fetchSnapshotFn(p)
	if err != nil {
		if p.Running {
			var hint *socketHintError
			if errors.As(err, &hint) {
				fmt.Println()
				fmt.Println(hint.Error())
			}
		}
		return
	}
	fmt.Println()
	fmt.Print(renderLiveBlock(snap, statusLiveOpts(), pressureSummaryLine(p.StateDir)))
	if d := snap.ProxyListDamaged; d != nil {
		fmt.Println()
		for _, line := range proxyListDamageLines(d) {
			fmt.Println(line)
		}
	}
}

// proxyListDamageLines says what a damaged proxy list means and what to do.
func proxyListDamageLines(d *ProxyListDamage) []string {
	path := sanitizeSummary(d.Path)
	what := "WARNING: the proxy list " + path + " is damaged. Running proxies are unchanged, but a restart starts with the saved proxies OFF."
	if d.Off {
		what = "WARNING: the saved proxies are OFF. The proxy list " + path + " is damaged."
	}
	return []string{
		what,
		"  Repair the file, or move it away and add your proxies again: urnet-tools proxy add <file>",
	}
}

// pressureSummaryLine reads the provider's persisted one-sentence pressure
// summary so `status` can show plain language, not just the score. Best
// effort: a missing or unreadable file (an older provider, or its monitor
// stopped) simply renders nothing.
//
// The read goes through readStateFileNoFollow: status may run with elevated
// privileges against a state dir the provider user owns, and a symlink
// planted at pressure_status must not be followed into an arbitrary file.
func pressureSummaryLine(stateDir string) string {
	if stateDir == "" {
		return ""
	}
	b, err := readStateFileNoFollow(stateDir, "pressure_status")
	if err != nil {
		return ""
	}
	var st struct {
		Summary string `json:"summary"`
	}
	if err := json.Unmarshal(b, &st); err != nil {
		return ""
	}
	return sanitizeSummary(strings.Join(strings.Fields(st.Summary), " "))
}

// sanitizeSummary keeps a persisted sentence fit for display: whitespace is
// already collapsed by the caller; here control runes are dropped (a planted
// or corrupt file must not dump escape sequences into a possibly-root
// terminal -- the read is already no-follow, this is content hygiene) and
// the result is capped at 200 runes with an ellipsis.
func sanitizeSummary(s string) string {
	runes := []rune(s)
	var b strings.Builder
	n := 0
	for i := 0; i < len(runes); i++ {
		r := runes[i]
		if r == 0x1b { // ESC: drop the whole escape sequence
			i++
			for i < len(runes) && !((runes[i] >= 'A' && runes[i] <= 'Z') || (runes[i] >= 'a' && runes[i] <= 'z')) {
				i++
			}
			continue
		}
		if r < 32 || r == 127 || (r >= 128 && r < 160) {
			continue
		}
		if n >= 200 {
			b.WriteString("...")
			break
		}
		b.WriteRune(r)
		n++
	}
	return b.String()
}

// printProviderSummary prints one compact row per provider, fetching the
// snapshots concurrently so one slow socket does not stall the rest.
func printProviderSummary(providers []Provider) {
	rows := make([]providerRow, len(providers))
	var wg sync.WaitGroup
	for i, p := range providers {
		rows[i] = providerRow{Name: providerLabel(p), Running: p.Running, Version: p.Version}
		wg.Add(1)
		go func(i int, p Provider) {
			defer wg.Done()
			if snap, _, err := fetchSnapshotFn(p); err == nil {
				rows[i].Snap = snap
			}
		}(i, p)
	}
	wg.Wait()
	fmt.Printf("%d providers found; use a target (--unit / --user / --network / --network-id / --state-dir) for detail:\n\n", len(providers))
	fmt.Print(renderProviderTable(rows, statusLiveOpts()))
}

// SessionBytes holds both traffic counters for the current provider process.
type SessionBytes struct {
	Billable uint64 `json:"billable"`
	Total    uint64 `json:"total"`
}
