package miner

import (
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync/atomic"

	"github.com/urnetwork/connect"

	"github.com/urfoundation/sn/clientauth"
)

// Provider sign-in attempts by outcome, for the urnet_auth_outcomes_total
// counter. The index is the position in authOutcomeNames.
var authOutcomeCounts [4]atomic.Uint64

const (
	authOutcomeOK = iota
	authOutcomeRejected
	authOutcomeRateLimited
	authOutcomeError
)

var authOutcomeNames = [...]string{"ok", "rejected", "rate_limited", "error"}

// classifyAuthOutcome sorts one finished sign-in attempt. A nil error is ok. A
// 429 is rate_limited. An answer that refused the credential or the client (a
// rejected network token, a client limit, a revoked client) is rejected. Every
// other failure, such as a network error or a timeout, is error.
func classifyAuthOutcome(err error) int {
	if err == nil {
		return authOutcomeOK
	}
	var status *connect.HttpStatusError
	if errors.As(err, &status) && status.StatusCode == http.StatusTooManyRequests {
		return authOutcomeRateLimited
	}
	if clientauth.IsNetworkCredentialRejected(err) || clientauth.IsClientLimitRefused(err) || clientauth.IsClientRevoked(err) {
		return authOutcomeRejected
	}
	return authOutcomeError
}

func recordAuthOutcome(err error) {
	authOutcomeCounts[classifyAuthOutcome(err)].Add(1)
}

func writeAuthOutcomeMetrics(b *strings.Builder) {
	b.WriteString("# HELP urnet_auth_outcomes_total Provider authentication attempts by outcome.\n# TYPE urnet_auth_outcomes_total counter\n")
	for i, name := range authOutcomeNames {
		fmt.Fprintf(b, "urnet_auth_outcomes_total{result=%q} %d\n", name, authOutcomeCounts[i].Load())
	}
	b.WriteString("# HELP urnet_identity_recovery_total Provider identity recovery events.\n# TYPE urnet_identity_recovery_total counter\n")
	for event, count := range identityRecoveryStatus() {
		fmt.Fprintf(b, "urnet_identity_recovery_total{event=%q} %d\n", event, count)
	}
}
