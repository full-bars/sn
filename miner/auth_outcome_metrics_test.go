package miner

import (
	"errors"
	"fmt"
	"net/http"
	"strings"
	"testing"

	"github.com/urnetwork/connect"

	"github.com/urfoundation/sn/clientauth"
)

func resetAuthOutcomeCounts(t *testing.T) {
	t.Helper()
	for i := range authOutcomeCounts {
		authOutcomeCounts[i].Store(0)
	}
	t.Cleanup(func() {
		for i := range authOutcomeCounts {
			authOutcomeCounts[i].Store(0)
		}
	})
}

func TestClassifyAuthOutcome(t *testing.T) {
	cases := []struct {
		name string
		err  error
		want int
	}{
		{"ok", nil, authOutcomeOK},
		{"rate limited", &connect.HttpStatusError{StatusCode: http.StatusTooManyRequests}, authOutcomeRateLimited},
		{"wrapped rate limit", fmt.Errorf("sign in: %w", &connect.HttpStatusError{StatusCode: http.StatusTooManyRequests}), authOutcomeRateLimited},
		{"client limit", &clientauth.RegistrationRefusedError{Code: "client_limit"}, authOutcomeRejected},
		{"client revoked", &clientauth.RegistrationRefusedError{Code: "client_revoked"}, authOutcomeRejected},
		{"other refusal code", &clientauth.RegistrationRefusedError{Code: "retained_client_mismatch"}, authOutcomeError},
		{"network failure", errors.New("dial tcp: i/o timeout"), authOutcomeError},
		{"server error", &connect.HttpStatusError{StatusCode: http.StatusBadGateway}, authOutcomeError},
	}
	for _, c := range cases {
		if got := classifyAuthOutcome(c.err); got != c.want {
			t.Errorf("%s: outcome %s, want %s", c.name, authOutcomeNames[got], authOutcomeNames[c.want])
		}
	}
}

// Every finished attempt reaches the counter through the one hook the slot
// launcher already calls, on success and on failure.
func TestReportProviderAuthResultCountsTheOutcome(t *testing.T) {
	resetAuthOutcomeCounts(t)
	reportProviderAuthResult(nil, nil)
	reportProviderAuthResult(nil, nil)
	reportProviderAuthResult(nil, &connect.HttpStatusError{StatusCode: http.StatusTooManyRequests})
	reportProviderAuthResult(nil, errors.New("boom"))

	var b strings.Builder
	writeAuthOutcomeMetrics(&b)
	out := b.String()
	for _, want := range []string{
		"# TYPE urnet_auth_outcomes_total counter\n",
		`urnet_auth_outcomes_total{result="ok"} 2` + "\n",
		`urnet_auth_outcomes_total{result="rejected"} 0` + "\n",
		`urnet_auth_outcomes_total{result="rate_limited"} 1` + "\n",
		`urnet_auth_outcomes_total{result="error"} 1` + "\n",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("metrics lack %q:\n%s", want, out)
		}
	}
}
