// A provide-intent fallback allocation has no server registration row. When
// its reply is lost the network may already hold the client, so the provider
// must not mint another, and the operator must be told how to check before
// clearing the marker. Both records are startup refusals that must survive a
// refused diagnostic destination.
package miner

import (
	"bytes"
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/urfoundation/sn/clientauth"
)

func TestProviderUnknownAllocationIsNotCustodyRecovery(t *testing.T) {
	unresolved := fmt.Errorf("provider client identity requires recovery: %w", &clientauth.RegistrationRefusedError{Code: "client_allocation_unresolved"})
	if providerAuthenticationRecoveryEvent(unresolved) != providerClientAllocationUnresolved {
		t.Fatal("an unknown fallback allocation was reported as custody recovery")
	}
	sink := &providerDiagnosticRecorder{records: make(chan []byte, 8)}
	output := newProviderDiagnosticTestOwner(t, sink)
	output.observe(providerClientAllocationUnresolved, 0, false, unresolved, 0, nil)
	var record struct {
		Domain   string `json:"domain"`
		Event    string `json:"event"`
		Guidance string `json:"guidance"`
	}
	if err := json.Unmarshal(sink.next(t), &record); err != nil {
		t.Fatal(err)
	}
	if record.Domain != "authentication" || record.Event != "client_allocation_unresolved" {
		t.Fatalf("unknown allocation recorded as %s/%s", record.Domain, record.Event)
	}
	if !strings.Contains(record.Guidance, "registration.allocation") || !strings.Contains(record.Guidance, "will not create a second client") || strings.Contains(record.Guidance, "--allow-client-registration") {
		t.Fatalf("guidance does not explain the marker and its recovery: %s", record.Guidance)
	}
}

// A client-limit refusal and an unknown allocation are startup refusals the
// operator must see even when the diagnostic destination is refused, like the
// custody recovery message they replaced.
func TestProviderStartupRefusalsSurviveARejectedDiagnosticSink(t *testing.T) {
	previous := providerDiagnosticFallbackWriter
	var fallback bytes.Buffer
	providerDiagnosticFallbackWriter = &fallback
	t.Cleanup(func() { providerDiagnosticFallbackWriter = previous })

	sink := &providerRefusedWriter{}
	output := newProviderDiagnosticTestOwner(t, sink)
	limited := fmt.Errorf("provider client identity requires recovery: %w", &clientauth.RegistrationRefusedError{Code: "client_limit", Message: "Client limit exceeded."})
	output.observe(providerClientLimitRefused, 0, false, limited, 0, nil)
	unresolved := fmt.Errorf("provider client identity requires recovery: %w", &clientauth.RegistrationRefusedError{Code: "client_allocation_unresolved"})
	output.observe(providerClientAllocationUnresolved, 0, false, unresolved, 0, nil)
	if sink.calls.Load() != 0 {
		t.Fatalf("the refused sink was called %d times", sink.calls.Load())
	}
	text := fallback.String()
	for _, want := range []string{`"event":"client_limit_refused"`, "Client limit exceeded.", `"event":"client_allocation_unresolved"`, "registration.allocation"} {
		if !strings.Contains(text, want) {
			t.Fatalf("stderr fallback lost %q: %s", want, text)
		}
	}
}
