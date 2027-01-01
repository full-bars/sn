package miner

import (
	"encoding/json"
	"fmt"
	"strconv"
	"time"
)

// control_report.go holds the typed payloads the control socket's data
// commands answer with. Their JSON shape is the wire contract with
// urnet-tools (internal/urnettools/snapshot.go, internals.go): fields are
// only ever added, never renamed or removed, and optional fields are omitted
// when the miner cannot supply them. The P2b wiring in
// control_report_miner.go fills them from the miner's real state; the
// builders here are the honest fallbacks for the parts the miner has no
// source for.

// nodeSnapshot is the typed picture of the node served by the "snapshot"
// command. Schema v1, same shape as the 3.23-fix provider's NodeSnapshot.
type nodeSnapshot struct {
	V               int       `json:"v"`
	Version         string    `json:"version"`
	PreviousVersion string    `json:"previous_version,omitempty"`
	StartedAt       time.Time `json:"started_at"`
	Now             time.Time `json:"now"`
	UptimeSeconds   float64   `json:"uptime_seconds"`

	// State is one of starting, degraded, idle, flowing.
	State string `json:"state"`
	// StateReason says why the node is starting or degraded.
	StateReason    string `json:"state_reason,omitempty"`
	Busy           bool   `json:"busy"`
	RestartPending bool   `json:"restart_pending"`
	H3Mode         string `json:"h3_mode,omitempty"`

	Rate          snapshotRate           `json:"rate"`
	Clients       int64                  `json:"clients"`
	UniqueClients *snapshotUniqueClients `json:"unique_clients,omitempty"`
	Sessions      snapshotSessions       `json:"sessions"`
	// CountsKnown is false when the counters were unavailable. Clients and
	// Sessions are then zeros that mean "not read", not "none".
	CountsKnown bool            `json:"-"`
	Proxies     snapshotProxies `json:"proxies"`
	// ClientIDs is the live pool's identity provenance for this run, beside
	// the proxy counts. Omitted until a provide run has started.
	ClientIDs *snapshotClientIDs `json:"client_ids,omitempty"`
	// ProxiesKnown is false when the proxy state could not be read. The
	// counts are then zeros that mean "unknown", not "no proxies", and a
	// sample must not publish them as if they were measurements. Sent on the
	// wire so a reader can refuse to render an unknown zero.
	ProxiesKnown bool `json:"proxies_known"`
	// IdentityRecovery counts identity self-heal events since start.
	IdentityRecovery map[string]uint64 `json:"identity_recovery,omitempty"`
	// ProxyListDamaged reports a saved proxy list that cannot be used, so
	// status and top can warn until it is repaired.
	ProxyListDamaged *ProxyListDamage `json:"proxy_list_damaged,omitempty"`
	Pressure         float64          `json:"pressure"`
	Restart          snapshotRestart  `json:"restart"`

	Resources snapshotResources `json:"resources"`

	// IdleHint says why the node is idle. Set only when State is idle.
	IdleHint string `json:"idle_hint,omitempty"`

	// Offline is set while the direct connection has been down long enough to
	// tell the operator: what failed and what to try.
	Offline *OfflineReport `json:"offline,omitempty"`

	// Traffic carries the byte totals and the total-traffic rate.
	Traffic *snapshotTraffic `json:"traffic,omitempty"`

	// Actions are the newest operator actions (a setting changed, a trim cap
	// set), oldest first. A viewer remembers the last Seq it saw and shows only
	// newer ones. Omitted when nothing has happened yet.
	Actions []OperatorAction `json:"actions,omitempty"`

	// MinerNotes is an additive field (clients ignore unknown fields) naming
	// data the miner cannot supply or qualifying what it does supply, so the
	// reply never reads as more complete than it is.
	MinerNotes []string `json:"miner_notes,omitempty"`
}

// total is the pool size the state derivation and hints use.
func (p snapshotProxies) total() int {
	return p.Up + p.Degraded + p.Connecting + p.Dead + p.Held
}

// snapshotUniqueClients counts distinct source client IDs observed while
// serving traffic.
type snapshotUniqueClients struct {
	Lifetime int       `json:"lifetime"`
	Hour     int       `json:"hour"`
	Day      int       `json:"day"`
	Since    time.Time `json:"since"`
}

// snapshotTraffic is billable versus total traffic.
type snapshotTraffic struct {
	// DirectSession also identifies providers reporting process-only session totals.
	DirectSession *snapshotSessionBytes `json:"direct_session,omitempty"`

	BillableBytes         uint64  `json:"billable_bytes"`
	TotalBytes            uint64  `json:"total_bytes"`
	LifetimeBillableBytes *uint64 `json:"lifetime_billable_bytes,omitempty"`
	LifetimeTotalBytes    *uint64 `json:"lifetime_total_bytes,omitempty"`
	// LifetimeTrafficSince is when the saved traffic totals began. Omitted
	// when the store is not running or has no exact start to report.
	LifetimeTrafficSince *time.Time `json:"lifetime_traffic_since,omitempty"`
	// LifetimeMovedSince dates the moved total alone, approximate when the
	// total includes bytes from before a start was recorded.
	LifetimeMovedSince       *time.Time `json:"lifetime_moved_since,omitempty"`
	LifetimeMovedSinceApprox bool       `json:"lifetime_moved_since_approx,omitempty"`
	TotalNowBps              float64    `json:"total_now_bps"`
	TotalAvg1mBps            float64    `json:"total_avg_1m_bps"`
	TotalAvg5mBps            float64    `json:"total_avg_5m_bps"`
	TotalHistoryBps          []float64  `json:"total_history_bps"`

	// Directions is the same rate and history figures split by rx and tx,
	// which is how the reader tells download from upload. Omitted by a
	// provider that predates the directional counters.
	Directions *snapshotTrafficDirections `json:"directions,omitempty"`
}

// snapshotSessionBytes holds both traffic counters for the current provider
// process, separate from the saved lifetime totals.
type snapshotSessionBytes struct {
	Billable uint64 `json:"billable"`
	Total    uint64 `json:"total"`
}

// snapshotTrafficDirection is one direction's billable or total rate, sampled
// with the same history as snapshotRate.
type snapshotTrafficDirection struct {
	NowBps     float64   `json:"now_bps"`
	Avg1mBps   float64   `json:"avg_1m_bps"`
	Avg5mBps   float64   `json:"avg_5m_bps"`
	HistoryBps []float64 `json:"history_bps"`
}

// snapshotTrafficDirections is the billable versus total split by direction:
// rx (download, toward the client) and tx (upload, away from the client), and
// the per-family split of each when the provider counts IPv6.
type snapshotTrafficDirections struct {
	BillableRx snapshotTrafficDirection `json:"billable_rx"`
	BillableTx snapshotTrafficDirection `json:"billable_tx"`
	TotalRx    snapshotTrafficDirection `json:"total_rx"`
	TotalTx    snapshotTrafficDirection `json:"total_tx"`
	// Families is the per-family split, nil when the provider has no IPv6
	// counters to split on.
	Families *snapshotTrafficFamilies `json:"families,omitempty"`
}

// snapshotFamilySplit is one directional quantity split by IP family: V4
// derived from the base counter, V6 counted directly.
type snapshotFamilySplit struct {
	V4 snapshotTrafficDirection `json:"v4"`
	V6 snapshotTrafficDirection `json:"v6"`
}

// snapshotTrafficFamilies is the IP family split of the directional quantities.
type snapshotTrafficFamilies struct {
	BillableRx snapshotFamilySplit `json:"billable_rx"`
	BillableTx snapshotFamilySplit `json:"billable_tx"`
	TotalRx    snapshotFamilySplit `json:"total_rx"`
	TotalTx    snapshotFamilySplit `json:"total_tx"`
}

// liveTraffic is the light reply to the "traffic" command. The directional
// byte sums and their IPv6 shares are always sent, so a zero is a real zero; a
// reader that does not find the fields at all is talking to a provider that
// predates them and has no direction or family split to draw.
type liveTraffic struct {
	ProcessEpoch  int64  `json:"process_epoch,omitempty"`
	AtUnixNano    int64  `json:"at_unix_nano"`
	BillableBytes uint64 `json:"billable_bytes"`
	TotalBytes    uint64 `json:"total_bytes"`

	BillableRxBytes uint64 `json:"billable_rx_bytes"`
	BillableTxBytes uint64 `json:"billable_tx_bytes"`
	TotalRxBytes    uint64 `json:"total_rx_bytes"`
	TotalTxBytes    uint64 `json:"total_tx_bytes"`

	BillableRxBytesV6 uint64 `json:"billable_rx_bytes_v6"`
	BillableTxBytesV6 uint64 `json:"billable_tx_bytes_v6"`
	TotalRxBytesV6    uint64 `json:"total_rx_bytes_v6"`
	TotalTxBytesV6    uint64 `json:"total_tx_bytes_v6"`

	// Transports is the per-kind transport block. A provider that predates it
	// sends nothing here.
	Transports *liveTransports `json:"transports,omitempty"`
}

// liveTransport is one transport kind's cumulative payload counters and the
// number of its connections up now. The counters are cumulative like the byte
// totals, so a reader derives a window share from two samples. The diagnostic
// fields are optional: a provider omits the ones it has no source for.
type liveTransport struct {
	BytesTx         uint64  `json:"bytes_tx"`
	BytesRx         uint64  `json:"bytes_rx"`
	FramesTx        uint64  `json:"frames_tx"`
	FramesRx        uint64  `json:"frames_rx"`
	Up              int64   `json:"up"`
	Attempts        *uint64 `json:"attempts,omitempty"`
	Failures        *uint64 `json:"failures,omitempty"`
	LastErrorClass  string  `json:"last_error_class,omitempty"`
	OldestSessionMS *int64  `json:"oldest_session_ms,omitempty"`
	NextRetryMS     *int64  `json:"next_retry_ms,omitempty"`
	DatagramDrops   *uint64 `json:"datagram_drops,omitempty"`
}

// liveTransports is the per-kind transport block of the traffic reply. The two
// H1 carriers are always present because they are the segments the bar splits;
// a mode the provider never ran is left out rather than sent as zeros.
type liveTransports struct {
	H1WebSocket *liveTransport `json:"h1_websocket,omitempty"`
	H1Plus      *liveTransport `json:"h1_plus,omitempty"`
	H3          *liveTransport `json:"h3,omitempty"`
	DNS         *liveTransport `json:"dns,omitempty"`
	DNSPump     *liveTransport `json:"dns_pump,omitempty"`
}

// snapshotRate is billable throughput in bytes per second, with the per-second
// history ring (oldest first).
type snapshotRate struct {
	NowBps                 float64   `json:"now_bps"`
	Avg1mBps               float64   `json:"avg_1m_bps"`
	Avg5mBps               float64   `json:"avg_5m_bps"`
	HistoryIntervalSeconds float64   `json:"history_interval_seconds"`
	HistorySeq             uint64    `json:"history_seq,omitempty"`
	HistoryBps             []float64 `json:"history_bps"`
}

type snapshotSessions struct {
	PQE       int64 `json:"pqe"`
	Classical int64 `json:"classical"`
	// TLSOnly is the live count of peers being served now with no verified
	// end to end session: only the transport TLS to the platform protects
	// their traffic. Omitted from a provider that predates it.
	TLSOnly *int64 `json:"tls_only,omitempty"`
	// Lifetime is the persisted all-time encryption total across restarts.
	// Omitted when the lifetime store is not running.
	Lifetime  *snapshotSessionLifetime `json:"lifetime,omitempty"`
	Handshake *snapshotHandshake       `json:"handshake,omitempty"`
}

// snapshotSessionLifetime is the all-time persisted encryption breakdown.
// PQE and Classical count sessions; TLSOnly counts peers.
type snapshotSessionLifetime struct {
	PQE       int64 `json:"pqe"`
	Classical int64 `json:"classical"`
	TLSOnly   int64 `json:"tls_only"`
}

type snapshotHandshake struct {
	Attempts       *int64                   `json:"attempts,omitempty"`
	TLSOK          *int64                   `json:"tls_ok,omitempty"`
	TLSFailed      *int64                   `json:"tls_failed,omitempty"`
	Verified       *int64                   `json:"verified,omitempty"`
	IdentityFailed *int64                   `json:"identity_failed,omitempty"`
	PQE            *int64                   `json:"pqe,omitempty"`
	NoPQE          *int64                   `json:"no_pqe,omitempty"`
	Curves         []snapshotHandshakeCurve `json:"curves,omitempty"`
}

type snapshotHandshakeCurve struct {
	Curve string `json:"curve,omitempty"`
	Count *int64 `json:"count,omitempty"`
}

type snapshotProxies struct {
	// SavedUnreached overlaps live states and is never part of the denominator.
	SavedUnreached int `json:"saved_unreached,omitempty"`

	Up         int `json:"up"`
	Degraded   int `json:"degraded"`
	Connecting int `json:"connecting"`
	Dead       int `json:"dead"`
	// DirectExcluded is true when the counters above already exclude the
	// direct connection at index 0. Older and inclusive providers omit it.
	DirectExcluded bool `json:"direct_excluded,omitempty"`
	// Parked is the proxies the trim cap holds back on purpose. They are not
	// running and not down, so they stay out of the four counts above and out
	// of total(), which is the pool the state derivation judges. Zero means
	// nothing is held back, or the provider has not published its running set.
	Parked       int   `json:"parked,omitempty"`
	Held         int   `json:"held,omitempty"`
	HeldUntilMin int64 `json:"held_until_min,omitempty"`
	HeldUntilMax int64 `json:"held_until_max,omitempty"`
	// HeldWhy is the held clients per cause. Omitted while nothing is held or
	// the platform does not say why.
	HeldWhy *SnapshotHeldWhy `json:"held_why,omitempty"`

	// A provider that predates trim reporting omits these; zeros then mean
	// "not reported", never "uncapped". TrimReported is the presence flag that
	// keeps a cleared cap from looking like an old build.
	TrimReported  bool   `json:"trim_reported,omitempty"`
	Configured    int    `json:"configured,omitempty"`
	TrimCap       int    `json:"trim_cap,omitempty"`
	TrimCapSource string `json:"trim_cap_source,omitempty"`

	// Scan is the one-shot capability scan's progress. Omitted until a scan
	// has started; a finished scan stays visible for the next status read.
	Scan *snapshotProxyScan `json:"scan,omitempty"`
	// Direct is the box's native capability, display-only and never a proxy.
	Direct *snapshotDirectCapability `json:"direct,omitempty"`
	// ClientIPv6 counts clients' IPv6 dials through proxies, over restarts.
	ClientIPv6 *snapshotClientIPv6 `json:"client_ipv6,omitempty"`
}

// snapshotClientIPv6 sums those dials. Rescued are the ones the former
// per-proxy rule would have refused that connected.
type snapshotClientIPv6 struct {
	OK      uint64 `json:"ok"`
	Failed  uint64 `json:"failed"`
	Rescued uint64 `json:"rescued"`
	// Bytes and DirectBytes are the billable IPv6 traffic through the current
	// proxies and on the direct connection, over restarts.
	Bytes       uint64 `json:"billable_bytes"`
	DirectBytes uint64 `json:"direct_billable_bytes"`
}

// snapshotProxyScan mirrors the miner's one-shot scan state.
type snapshotProxyScan struct {
	Running bool      `json:"running"`
	Started time.Time `json:"started,omitempty"`
	Checked int       `json:"checked"`
	Total   int       `json:"total"`
	Reason  string    `json:"reason,omitempty"`
}

// snapshotDirectCapability is the native identity's display-only result.
type snapshotDirectCapability struct {
	UDP     string    `json:"udp,omitempty"`
	IPv6    string    `json:"ipv6,omitempty"`
	TCPExit string    `json:"tcp_exit,omitempty"`
	UDPExit string    `json:"udp_exit,omitempty"`
	At      time.Time `json:"at,omitempty"`
}

// snapshotClientIDs is the running slots split by how this run's identity
// started: reused from a stored login, or minted. It is per run, not a
// lifetime total. The node snapshot carries it as a pointer so a provider
// whose provide run has not started omits the block instead of reporting two
// zeros that would read as "every slot minted".
type snapshotClientIDs struct {
	Reused int `json:"reused"`
	Minted int `json:"minted"`
}

type snapshotRestart struct {
	Reason        string `json:"reason"`
	CleanShutdown bool   `json:"clean_shutdown"`
}

type snapshotResources struct {
	HeapInuseBytes uint64  `json:"heap_inuse_bytes"`
	MemLimitBytes  *uint64 `json:"mem_limit_bytes,omitempty"`
	RSSBytes       *uint64 `json:"rss_bytes,omitempty"`
	// CPUSeconds is the user and system CPU time the process has used since it
	// started. A reader divides the change between two reads by the time between
	// them to get a load, where 1.0 is one core.
	CPUSeconds *float64 `json:"cpu_seconds,omitempty"`
	// CPUAtUnixMilli is when CPUSeconds was read. A reader divides by the time
	// between two of these, so the load does not depend on how long a reply took.
	CPUAtUnixMilli *int64                 `json:"cpu_at_unix_milli,omitempty"`
	Goroutines     int                    `json:"goroutines"`
	OpenFDs        *int                   `json:"open_fds,omitempty"`
	FDLimit        *int                   `json:"fd_limit,omitempty"`
	Threads        *uint64                `json:"threads,omitempty"`
	TasksMax       *uint64                `json:"tasks_max,omitempty"`
	SwapUsedBytes  *uint64                `json:"swap_used_bytes,omitempty"`
	SwapTotalBytes *uint64                `json:"swap_total_bytes,omitempty"`
	Host           *snapshotHostResources `json:"host,omitempty"`
}

// snapshotHostResources reports the Linux system visible through procfs.
// A nil field means the kernel did not supply that reading.
type snapshotHostResources struct {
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

// nodeInternals is the reply to "internals".
type nodeInternals struct {
	TlsHello nodeTlsHello `json:"tls_hello"`

	// PlatformAuth is the platform server check (platform_auth.go).
	PlatformAuth *NodePlatformAuth `json:"platform_auth,omitempty"`

	AtUnixNano int64 `json:"at_unix_nano"`

	Goroutines uint64 `json:"goroutines"`

	HeapObjectsBytes uint64 `json:"heap_objects_bytes"`
	HeapStacksBytes  uint64 `json:"heap_stacks_bytes"`
	HeapGoalBytes    uint64 `json:"heap_goal_bytes"`
	GOGC             int64  `json:"gogc"`

	GCCycles   uint64 `json:"gc_cycles"`
	AllocBytes uint64 `json:"alloc_bytes"`

	IntervalSeconds float64 `json:"interval_seconds"`
	GCPauseP99Ms    float64 `json:"gc_pause_p99_ms"`
	SchedLatP99Ms   float64 `json:"sched_latency_p99_ms"`
	GCCPUFraction   float64 `json:"gc_cpu_fraction"`
}

// goroutineGroup is one place goroutines are parked.
type goroutineGroup struct {
	Func  string `json:"func"`
	Count int    `json:"count"`
}

// goroutineGroups is the reply to "goroutines".
type goroutineGroups struct {
	AtUnixNano int64            `json:"at_unix_nano"`
	Total      int              `json:"total"`
	Groups     []goroutineGroup `json:"groups"`
}

// minerControlVersion is the version the "version" command reports: what the
// running process is, not what is on disk under its name.
func minerControlVersion() string {
	if v := RequireVersion(); v != "" {
		return v
	}
	return "dev"
}

// minerControlSnapshot builds the node snapshot. The real builder lives in
// control_report_miner.go; this indirection keeps the socket dispatch stable
// across the P2a and P2b commits.
var minerControlSnapshot = func() (*nodeSnapshot, error) {
	return nil, fmt.Errorf("snapshot is not available in this build")
}

// minerControlTraffic returns the live counter reply.
var minerControlTraffic = func() (*liveTraffic, error) {
	return nil, fmt.Errorf("traffic is not available in this build")
}

// minerControlInternals returns the runtime read.
var minerControlInternals = func() (*nodeInternals, error) {
	return nil, fmt.Errorf("internals is not available in this build")
}

// minerControlGoroutines returns the grouped goroutine profile.
var minerControlGoroutines = func() (*goroutineGroups, error) {
	return nil, fmt.Errorf("goroutines is not available in this build")
}

// minerControlTrimPreview renders what `proxy trim <count>` would shed. The
// running provider is the only process that knows its running set.
var minerControlTrimPreview = func(count int) (string, error) {
	return "", fmt.Errorf("the control socket is not available in this build")
}

// proxyAuditStatus and its parked-proxy element are defined in
// proxy_manager_audit_status.go. The control socket replies with that snapshot.

// minerControlAuditStatus returns the proxy audit engine's last tick, or
// (nil, nil) when the miner has no audit engine. A non-nil error is reported
// to the client verbatim.
var minerControlAuditStatus = func() (*proxyAuditStatus, error) {
	return nil, nil
}

// minerLedgerTail returns the newest capacity-decision ledger entries
// (<state>/autopilot.jsonl), newest last. An absent file is an empty list.
func minerLedgerTail(limit int) (string, error) {
	path, err := providerStatePath("autopilot.jsonl")
	if err != nil {
		return "", err
	}
	return ledgerTailFromFile(path, limit)
}

// ledgerTailFromFile reads at most the last limit entries from path and renders
// them as the JSON array the control socket's Value carries. It is the miner's
// port of v33's ledgerTail: an absent file is an empty list, and a line that
// does not parse (or carries no actor) is skipped rather than poisoning the
// reply. The encoder re-emits the same {t,actor,action,from,to,mode,reason}
// objects the writer appended, so `urnet-tools autopilot log` reads either
// build's file.
//
// A scanner error after some entries parsed (an overlong or torn trailing line)
// must not hide them: the ledger's promise is that one corrupt line cannot bury
// the rest of the timeline. Only a file that yielded nothing is an error.
func ledgerTailFromFile(path string, limit int) (string, error) {
	entries, err := ledgerTail(path, limit)
	if err != nil {
		if len(entries) == 0 {
			return "", err
		}
		tlog("[ledger] warn: %s: %v (serving the %d entries read before it)\n", path, err, len(entries))
	}
	if entries == nil {
		entries = []ledgerEntry{}
	}
	b, err := json.Marshal(entries)
	if err != nil {
		return "", err
	}
	return string(b), nil
}

// minerLedgerLimit clamps a ledger request the way v33 does: default 20, at
// most 200.
func minerLedgerLimit(n int) int {
	if n <= 0 {
		n = 20
	}
	if n > 200 {
		n = 200
	}
	return n
}

// atomize is a tiny helper so callers can express "unsigned counter reading"
// from a signed source without a branch at every site.
func atomize(v uint64) uint64 { return v }

// itoa is strconv.Itoa spelled once so the socket file stays short.
func itoa(n int) string { return strconv.Itoa(n) }
