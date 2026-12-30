// Miner daemon diagnostics borrow one bounded exporter. Callback output never
// waits on stdout and never retains credentials, identities or raw errors.
package miner

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"strings"
	"sync/atomic"
	"time"

	"github.com/urfoundation/sn/clientauth"
	"github.com/urfoundation/sn/diagnostics"
)

const providerDiagnosticSchema = "urnetwork-provider-diagnostics-v1"

// Fixed events select their own domain; provider indices are numeric facts,
// never dynamic queue names or labels. These facts grant no serving authority.
type providerDiagnosticEvent uint8

const (
	providerAuthenticationWait providerDiagnosticEvent = iota
	providerJwtSaveFailed
	providerRejectionSaveFailed
	providerAuthenticationRejected
	providerClientKeySaveFailed
	providerTlsKeySaveFailed
	providerExtenderKeySaveFailed
	providerExtenderIdentityInvalid
	providerIdentityReady
	providerExtenderObserved
	providerStarted
	providerWorkerFailed
	providerStatusStarted
	providerStatusFailed
	providerStatusNotice
	providerStartupRecoveryRequired
	providerClientLimitRefused
	providerClientAllocationUnresolved
	providerWorkCaptureRequired
	providerContractCaptureRequired
	providerNetworkSignInRejected
	providerNetworkTokenRenewed
	providerNetworkTokenRenewalWait
	providerNetworkTokenRenewalStopped
	providerNetworkSignInQuarantined
	providerLegacyImportCommitted
	providerLegacyImportFallback
	providerLegacyImportSkipped
	providerLegacyImportSummary
	// a proxy slot's udp goes through its proxy (proxy_slot_udp.go)
	providerProxyUdpEnabled
	// a proxy slot carries tcp only: its proxy carries no udp now
	providerProxyUdpTcpOnly
	// no DNS over HTTPS server clients use answers from here (exit_dns.go)
	providerExitDnsBlocked
)

// LegacyImport reports the fork-only automatic import of 3.23-fix saved
// identities for this run: slots that reused a saved client_id and slots that
// fell back to a new client identity. Scalar counters only, never an identity.
type providerLegacyImportStatus struct {
	Imported int `json:"imported"`
	Fallback int `json:"fallback"`
}

// The guidance of a rejected or no longer renewable network sign-in. The
// operator form is the one a provide --all-operators child needs.
const providerNetworkSignInGuidance = "Run `provider auth` to sign in again (for an operator of provide --all-operators: `provider auth --operator=<domain>`)."

// Immutable scalar status can be compared without formatting SDK error strings.
// The last activation time identifies the attempt, so a refusal that repeats
// the same booleans after a new attempt is still a new refusal, while a
// standing error re-read beside another changed fact is the same attempt.
type providerExtenderObservation struct {
	Known             bool   `json:"known"`
	Enabled           bool   `json:"enabled"`
	Listening         bool   `json:"listening"`
	ListenFailed      bool   `json:"listen_failed"`
	ActivatedV4       bool   `json:"activated_v4"`
	ActivatedV6       bool   `json:"activated_v6"`
	ActivationFailed  bool   `json:"activation_failed"`
	ActivationTime    int64  `json:"activation_time"`
	ActivationRefused bool   `json:"activation_refused"`
	Revoked           bool   `json:"revoked"`
	PortMapping       string `json:"port_mapping,omitempty"`
}

// Optional operational delivery evidence is independent of status=ok, which
// retains its existing process-liveness meaning. Counters describe one run.
type providerDiagnosticStatus struct {
	Schema         string                      `json:"schema"`
	Authentication diagnostics.Snapshot        `json:"authentication"`
	Keys           diagnostics.Snapshot        `json:"keys"`
	Extender       diagnostics.Snapshot        `json:"extender"`
	Runtime        diagnostics.Snapshot        `json:"runtime"`
	LegacyImport   *providerLegacyImportStatus `json:"legacy_import,omitempty"`
}

// Tests observe actual construction and joined closure, without replacing the
// authentication, file or lifecycle operations that own these events.
type providerDiagnosticHooks struct {
	afterCreate func(*providerDiagnostics)
	afterClose  func(*providerDiagnostics, error)
}

// A private key avoids collisions with protocol and authentication contexts.
type providerDiagnosticHooksKey struct{}

// Concurrent producers share only this explicit instance's four fixed queues.
type providerDiagnostics struct {
	exporter *diagnostics.Exporter

	legacyImportImportedCount atomic.Int64
	legacyImportFallbackCount atomic.Int64
}

// Refused sinks remain visible through snapshots; no synchronous fallback is
// attempted. The owning run must close this object on every subsequent exit.
func newProviderDiagnostics(ctx context.Context, writer io.Writer) (*providerDiagnostics, error) {
	exporter, err := diagnostics.New(ctx, writer, []string{"authentication", "keys", "extender", "runtime"})
	if err != nil {
		return nil, err
	}
	return &providerDiagnostics{exporter: exporter}, nil
}

// providerDiagnosticFallbackWriter receives the records that must survive a
// primary stream the exporter had to refuse. The exporter admits only writers
// that can promise a bounded, cancellable write: a stdout redirected to a
// regular file is refused, which used to drop the closed
// startup_recovery_required message of a refused startup with it. The
// fallback is a best-effort console write, like tlog. A variable so tests can
// capture the fallback without touching the process stderr.
var providerDiagnosticFallbackWriter io.Writer = os.Stderr

// requiredDiagnostic selects the records that must not be hidden by a refused
// primary stream: the custody/admission recovery messages, the client-limit and
// unresolved-allocation refusals, and the automatic legacy import's decisions,
// which are the only account of why a 3.23-fix state did or did not migrate.
// Ordinary status noise keeps the existing best-effort contract.
func requiredDiagnostic(code string) bool {
	switch code {
	case "startup_recovery_required",
		"client_limit_refused",
		"client_allocation_unresolved",
		"legacy_import_committed",
		"legacy_import_fallback",
		"legacy_import_skipped",
		"legacy_import_summary":
		return true
	}
	return false
}

// offerRecord delivers one complete bounded record through the exporter. When
// a required record is refused because the destination is unavailable (a
// refused sink, not a momentarily full queue), it is written to the fallback
// so a startup refusal still names its recovery.
func (self *providerDiagnostics) offerRecord(domain, code string, raw []byte) {
	if self == nil || self.exporter == nil {
		return
	}
	if self.exporter.Offer(domain, raw) {
		return
	}
	if !requiredDiagnostic(code) || self.exporter.Snapshot(domain).Outcome != "unavailable" {
		return
	}
	if providerDiagnosticFallbackWriter != nil {
		fmt.Fprintf(providerDiagnosticFallbackWriter, "%s", raw)
	}
}

// The original sink remains caller-owned; exporter descriptors and worker join.
func (self *providerDiagnostics) close() error {
	if self == nil {
		return nil
	}
	return self.exporter.Close()
}

// Missing publication is omitted, never synthesized as successful delivery.
func (self *providerDiagnostics) snapshot() *providerDiagnosticStatus {
	if self == nil {
		return nil
	}
	return &providerDiagnosticStatus{
		Schema:         providerDiagnosticSchema,
		Authentication: self.exporter.Snapshot("authentication"),
		Keys:           self.exporter.Snapshot("keys"),
		Extender:       self.exporter.Snapshot("extender"),
		Runtime:        self.exporter.Snapshot("runtime"),
		LegacyImport: &providerLegacyImportStatus{
			Imported: int(self.legacyImportImportedCount.Load()),
			Fallback: int(self.legacyImportFallbackCount.Load()),
		},
	}
}

// The fork-only legacy import reports one line per slot plus one summary.
// These records keep the fixed diagnostics schema; their added fields are
// scalar display facts (a client id prefix, a slot name, a target filename),
// never credentials.
func (self *providerDiagnostics) legacyImportCommitted(clientID8, slot, target string) {
	self.offerLegacyImport("authentication", "legacy_import_committed", clientID8, slot, "wrote "+target,
		"The saved 3.23-fix identity was proven against the server key and imported; the original files are untouched and 3.23-fix rollback stays possible.")
}

func (self *providerDiagnostics) legacyImportFallback(clientID8, slot, reason string) {
	self.offerLegacyImport("authentication", "legacy_import_fallback", clientID8, slot, "new client will be registered; reason="+reason,
		"The saved 3.23-fix client_id "+clientID8+" could not be reused ("+reason+"); a new client identity is registered for this slot. The original files are untouched; --adopt-legacy-provider-key stays available as a manual override.")
}

func (self *providerDiagnostics) legacyImportSkipped(reason, detail string) {
	self.offerLegacyImport("runtime", "legacy_import_skipped", "", "", reason+": "+detail, "")
}

func (self *providerDiagnostics) legacyImportSummary(imported, fallback, skipped int) {
	self.legacyImportImportedCount.Store(int64(imported))
	self.legacyImportFallbackCount.Store(int64(fallback))
	self.offerLegacyImport("runtime", "legacy_import_summary", "", "",
		fmt.Sprintf("imported=%d fallback=%d skipped=%d", imported, fallback, skipped),
		"Automatic 3.23-fix identity import finished: imported slots reused their saved client_id, fallback slots register a new client identity.")
}

func (self *providerDiagnostics) offerLegacyImport(domain, code, clientID8, slot, detail, guidance string) {
	if self == nil {
		return
	}
	file := ""
	if code == "legacy_import_committed" || code == "legacy_import_fallback" {
		file = legacyClientJwtStoreName
	}
	record := struct {
		Schema        string `json:"schema"`
		Domain        string `json:"domain"`
		Event         string `json:"event"`
		Provider      uint64 `json:"provider"`
		ProviderKnown bool   `json:"provider_known"`
		Cause         string `json:"cause"`
		RetryMs       uint64 `json:"retry_ms"`
		ClientId8     string `json:"client_id8,omitempty"`
		Slot          string `json:"slot,omitempty"`
		Detail        string `json:"detail,omitempty"`
		File          string `json:"file,omitempty"`
		Guidance      string `json:"guidance,omitempty"`
	}{Schema: providerDiagnosticSchema, Domain: domain, Event: code, Cause: "none", ClientId8: clientID8, Slot: slot, Detail: detail, File: file, Guidance: guidance}
	raw, encodeErr := json.Marshal(record)
	if encodeErr != nil {
		return
	}
	self.offerRecord(domain, code, append(raw, '\n'))
}

// isHttpRequestAttemptsExhausted reports whether err came from the HTTP retry
// loop exhausting its attempts (typically an unreachable API, dead proxy, or
// bad proxy credentials rather than a missing or altered provider identity).
func isHttpRequestAttemptsExhausted(err error) bool {
	return err != nil && strings.Contains(err.Error(), "http request attempts exhausted")
}

// Preserve the existing wire vocabulary without invoking foreign methods.
// Opaque joins/custom wrappers remain unknown; original custody keeps the error.
func providerDiagnosticCause(err error) string {
	switch diagnostics.ClassifyCause(err) {
	case diagnostics.CauseNone:
		return "none"
	case diagnostics.CauseCanceled:
		return "canceled"
	case diagnostics.CauseTimeout:
		return "timeout"
	case diagnostics.CausePermission:
		return "permission"
	case diagnostics.CauseUnavailable:
		return "unavailable"
	}
	return "unknown" // No new miner wire cause is introduced for transport.
}

// Serialization has fixed field/count bounds before queue admission. An accepted
// offer means queued; only exporter snapshots report completed sink writes.
func (self *providerDiagnostics) observe(event providerDiagnosticEvent, provider uint64, known bool, err error, retry time.Duration, extender *providerExtenderObservation) {
	self.observeFile(event, provider, known, err, retry, extender, "")
}

// observeFile records an event that names a local file, such as the file a
// rejected network sign-in was set aside as. A path is no credential.
func (self *providerDiagnostics) observeFile(event providerDiagnosticEvent, provider uint64, known bool, err error, retry time.Duration, extender *providerExtenderObservation, file string) {
	if self == nil {
		return
	}
	domain, code := "runtime", "unknown"
	switch event {
	case providerAuthenticationWait:
		domain, code = "authentication", "retry_wait"
	case providerJwtSaveFailed:
		domain, code = "authentication", "jwt_save_failed"
	case providerRejectionSaveFailed:
		domain, code = "authentication", "rejection_save_failed"
	case providerAuthenticationRejected:
		domain, code = "authentication", "rejected"
	case providerClientKeySaveFailed:
		domain, code = "keys", "client_key_save_failed"
	case providerTlsKeySaveFailed:
		domain, code = "keys", "tls_key_save_failed"
	case providerExtenderKeySaveFailed:
		domain, code = "keys", "extender_key_save_failed"
	case providerExtenderIdentityInvalid:
		domain, code = "keys", "extender_identity_invalid"
	case providerIdentityReady:
		domain, code = "keys", "identity_available"
	case providerExtenderObserved:
		domain, code = "extender", "observed"
	case providerStarted:
		code = "provider_started"
	case providerWorkerFailed:
		code = "provider_worker_failed"
	case providerStatusStarted:
		code = "status_started"
	case providerStatusFailed:
		code = "status_failed"
	case providerStatusNotice:
		code = "http_notice"
	case providerStartupRecoveryRequired:
		domain, code = "authentication", "startup_recovery_required"
	case providerClientLimitRefused:
		domain, code = "authentication", "client_limit_refused"
	case providerClientAllocationUnresolved:
		domain, code = "authentication", "client_allocation_unresolved"
	case providerWorkCaptureRequired:
		code = "whole_work_capture_required"
	case providerContractCaptureRequired:
		code = "original_contract_capture_required"
	case providerNetworkSignInRejected:
		domain, code = "authentication", "network_sign_in_rejected"
	case providerNetworkTokenRenewed:
		domain, code = "authentication", "network_sign_in_renewed"
	case providerNetworkTokenRenewalWait:
		domain, code = "authentication", "network_sign_in_renewal_retry"
	case providerNetworkTokenRenewalStopped:
		domain, code = "authentication", "network_sign_in_renewal_stopped"
	case providerNetworkSignInQuarantined:
		domain, code = "authentication", "network_sign_in_quarantined"
	case providerProxyUdpEnabled:
		domain, code = "proxy", "proxy_udp_enabled"
	case providerProxyUdpTcpOnly:
		domain, code = "proxy", "proxy_udp_tcp_only"
	case providerExitDnsBlocked:
		code = minerFindingExitDnsBlocked
	}
	// Count the failure codes where they are classified. This is the only
	// producer of the persistent error store (metrics_errors.go): the event
	// stream is fixed and bounded, and counting here means the series can only
	// move for an event the node actually recorded.
	if persistentErrorCategory(code) {
		IncrPersistentError(code)
	}
	if event != providerExtenderObserved {
		extender = nil
	}
	if retry < 0 {
		retry = 0
	}
	guidance := ""
	if event == providerStartupRecoveryRequired {
		if isHttpRequestAttemptsExhausted(err) {
			guidance = "Could not reach the URnetwork API (http request attempts exhausted). Check network or proxy connectivity and proxy credentials; the provider's saved identity is intact."
		} else {
			guidance = "Check proxy slots and restore original provider custody. Known new work: --allow-client-registration. Verified original legacy key/JWT: --adopt-legacy-provider-key. See miner/PROVIDER-REGISTRATION.md."
		}
	}
	// A client-limit refusal is the network's answer, not a custody fault: no
	// key or credential was lost, and the recovery flags of the custody event
	// would send the operator after an identity that is intact. The server's
	// own sentence names which limit it was, so it is carried to the operator.
	if event == providerClientLimitRefused {
		guidance = "The network refused a new provider client because its client limit is reached. Remove an unused device or disconnect a client, then start the provider again. The provider's own custody is intact: --allow-client-registration and --adopt-legacy-provider-key do not apply."
		if message := clientauth.RegistrationRefusalMessage(err); message != "" {
			guidance = "The network refused a new provider client: " + message + " Remove an unused device or disconnect a client, then start the provider again. The provider's own custody is intact: --allow-client-registration and --adopt-legacy-provider-key do not apply."
		}
	}
	// An unknown fallback allocation is neither a custody fault nor a refusal
	// to report and forget: the network may hold a client, so the operator
	// must check before the slot is allowed to mint again.
	if event == providerClientAllocationUnresolved {
		guidance = "An earlier provider client allocation for this slot never returned an answer, so the provider will not create a second client automatically. Check the network's client list for a client this provider key registered; the slot keeps a `.registration.allocation` side file beside its credential, for example `.provider.jwt.registration.allocation`. Once you know no client was allocated, delete that file and start the provider again. Do not delete it while a client may exist."
	}
	if event == providerWorkCaptureRequired {
		guidance = "Restore the reviewed whole-work profile, original provider identity and private outbox. Supply --whole-work-capture and --whole-work-capture-sha256. See miner/PROVIDER-WHOLE-WORK.md."
	}
	if event == providerNetworkSignInRejected {
		guidance = "The network sign-in in the state directory's jwt was rejected or has expired. " + providerNetworkSignInGuidance + " A provider slot that could not register starts after a restart."
	}
	if event == providerNetworkSignInQuarantined {
		guidance = "The network sign-in in the state directory's jwt was rejected or has expired and was set aside as " + file + ". The supervisor signs in again with the hotkey, rate limited; `provider auth --operator=<domain>` signs in now."
	}
	if event == providerNetworkTokenRenewalStopped {
		guidance = "Renewal of the network sign-in in the state directory's jwt stopped; it keeps working until it expires. " + providerNetworkSignInGuidance
	}
	if event == providerProxyUdpTcpOnly {
		guidance = "This proxy slot's proxy carries no UDP now (SOCKS5 UDP ASSOCIATE), so the slot exits TCP only, never from this host's address, and fails the network's UDP checks. A proxy that supports UDP ASSOCIATE carries UDP; an extender needs a direct slot."
	}
	if event == providerContractCaptureRequired {
		guidance = "Restore the approved original contract profile, provider key and prepared source custody. Supply --original-contract-capture and --original-contract-capture-sha256. See miner/PROVIDER-WHOLE-WORK.md."
	}
	record := struct {
		Schema        string                       `json:"schema"`
		Domain        string                       `json:"domain"`
		Event         string                       `json:"event"`
		Provider      uint64                       `json:"provider"`
		ProviderKnown bool                         `json:"provider_known"`
		Cause         string                       `json:"cause"`
		RetryMs       uint64                       `json:"retry_ms"`
		Extender      *providerExtenderObservation `json:"extender,omitempty"`
		Guidance      string                       `json:"guidance,omitempty"`
		File          string                       `json:"file,omitempty"`
	}{Schema: providerDiagnosticSchema, Domain: domain, Event: code, Provider: provider, ProviderKnown: known, Cause: providerDiagnosticCause(err), RetryMs: uint64(retry / time.Millisecond), Extender: extender, Guidance: guidance, File: file}
	raw, encodeErr := json.Marshal(record)
	if encodeErr != nil {
		return // All fields above are scalar; no arbitrary marshaler is invoked.
	}
	self.offerRecord(domain, code, append(raw, '\n'))
}

// observeGuided records an event with caller-supplied guidance, for findings
// whose text is built from the check result (exit_dns.go).
func (self *providerDiagnostics) observeGuided(event providerDiagnosticEvent, provider uint64, known bool, err error, retry time.Duration, extender *providerExtenderObservation, file string, extraGuidance string) {
	if self == nil {
		return
	}
	domain, code := "runtime", "unknown"
	switch event {
	case providerExitDnsBlocked:
		code = minerFindingExitDnsBlocked
	default:
		// Fall back to the standard observeFile path for other events.
		self.observeFile(event, provider, known, err, retry, extender, file)
		return
	}
	if persistentErrorCategory(code) {
		IncrPersistentError(code)
	}
	if retry < 0 {
		retry = 0
	}
	record := struct {
		Schema        string                       `json:"schema"`
		Domain        string                       `json:"domain"`
		Event         string                       `json:"event"`
		Provider      uint64                       `json:"provider"`
		ProviderKnown bool                         `json:"provider_known"`
		Cause         string                       `json:"cause"`
		RetryMs       uint64                       `json:"retry_ms"`
		Extender      *providerExtenderObservation `json:"extender,omitempty"`
		Guidance      string                       `json:"guidance,omitempty"`
		File          string                       `json:"file,omitempty"`
	}{Schema: providerDiagnosticSchema, Domain: domain, Event: code, Provider: provider, ProviderKnown: known, Cause: providerDiagnosticCause(err), RetryMs: uint64(retry / time.Millisecond), Guidance: extraGuidance, File: file}
	raw, encodeErr := json.Marshal(record)
	if encodeErr != nil {
		return
	}
	self.offerRecord(domain, code, append(raw, '\n'))
}
