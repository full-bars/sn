package miner

import (
	"encoding/json"
	"testing"
	"time"
)

// udpStoreWithResult seeds one identity's completed relay verdict.
func udpStoreWithResult(key string, result proxyUDPResult, now time.Time) *proxyUDPCheckStore {
	store := &proxyUDPCheckStore{
		entries:      map[string]*proxyUDPCheckEntry{},
		slots:        make(chan struct{}, udpCheckMaxConcurrent),
		detachedRuns: map[string]*proxyUDPCheckRun{},
	}
	store.entries[key] = &proxyUDPCheckEntry{result: result, at: now}
	return store
}

func udpStoreWithRunningCheck(key string) *proxyUDPCheckStore {
	store := &proxyUDPCheckStore{
		entries:      map[string]*proxyUDPCheckEntry{},
		slots:        make(chan struct{}, udpCheckMaxConcurrent),
		detachedRuns: map[string]*proxyUDPCheckRun{},
	}
	store.entries[key] = &proxyUDPCheckEntry{result: proxyUDPResult{Status: proxyUDPOK}, at: time.Unix(1000, 0), done: make(chan struct{})}
	return store
}

// withUDPCheck swaps the package store for the test's and restores it.
func withUDPCheck(t *testing.T, store *proxyUDPCheckStore) {
	t.Helper()
	previous := globalProxyUDPCheck
	globalProxyUDPCheck = store
	t.Cleanup(func() { globalProxyUDPCheck = previous })
}

// withV6Ledger installs a controller over a fresh ledger, records the given
// verdicts, and clears the process handle on cleanup.
func withV6Ledger(t *testing.T, now time.Time, verdicts map[string]v6Verdict) *v6Ledger {
	t.Helper()
	ledger := newV6Ledger(func() time.Time { return now })
	for key, verdict := range verdicts {
		ledger.Record(key, verdict)
	}
	setProcessV6Pins(newV6PinController(ledger, nil))
	t.Cleanup(func() { setProcessV6Pins(nil) })
	return ledger
}

func TestProxyCellCheckDetailDirectSlot(t *testing.T) {
	withUDPCheck(t, udpStoreWithResult("direct", proxyUDPResult{Status: proxyUDPOK}, time.Unix(1000, 0)))
	withV6Ledger(t, time.Unix(1000, 0), map[string]v6Verdict{"direct": v6Yes})

	udp, tcpExit, udpExit, ipv6, ipv6UDP := proxyCellCheckDetail(proxyCellRaw{Index: 0, Key: "direct", State: ProxyCellUp})
	if udp != "direct" || tcpExit != "" || udpExit != "" || ipv6 != "" || ipv6UDP != "" {
		t.Fatalf("direct slot detail = %q %q %q %q %q, want direct with no exits", udp, tcpExit, udpExit, ipv6, ipv6UDP)
	}
}

func TestProxyCellCheckDetailRelayOKWithIPv6(t *testing.T) {
	now := time.Unix(1000, 0)
	withUDPCheck(t, udpStoreWithResult("10.0.0.1:1080", proxyUDPResult{
		Status:  proxyUDPOK,
		TCPExit: "203.0.113.7",
		UDPExit: "203.0.113.7",
	}, now))
	withV6Ledger(t, now, map[string]v6Verdict{"10.0.0.1:1080": v6Yes})

	udp, tcpExit, udpExit, ipv6, ipv6UDP := proxyCellCheckDetail(proxyCellRaw{Index: 1, Key: "10.0.0.1:1080", State: ProxyCellUp})
	if udp != "ok" || tcpExit != "203.0.113.7" || udpExit != "203.0.113.7" {
		t.Fatalf("relay row = %q %q %q, want ok with both exits", udp, tcpExit, udpExit)
	}
	if ipv6 != "yes" || ipv6UDP != "yes" {
		t.Fatalf("ipv6 row = %q %q, want yes/yes", ipv6, ipv6UDP)
	}
}

func TestProxyCellCheckDetailUDPFailureStates(t *testing.T) {
	cases := []struct {
		name     string
		status   proxyUDPStatus
		wantUDP  string
		wantIPv6 string
	}{
		{"no relay", proxyUDPNoRelay, "no_relay", "no"},
		{"exit mismatch", proxyUDPExitMismatch, "mismatch", "mismatch"},
		{"unknown result", proxyUDPUnknown, "unknown", ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			now := time.Unix(1000, 0)
			withUDPCheck(t, udpStoreWithResult("10.0.0.9:1080", proxyUDPResult{Status: tc.status}, now))
			withV6Ledger(t, now, map[string]v6Verdict{"10.0.0.9:1080": v6Yes})

			udp, _, _, ipv6, ipv6UDP := proxyCellCheckDetail(proxyCellRaw{Index: 3, Key: "10.0.0.9:1080", State: ProxyCellUp})
			if udp != tc.wantUDP {
				t.Fatalf("udp = %q, want %q", udp, tc.wantUDP)
			}
			if ipv6 != "yes" {
				t.Fatalf("ipv6 = %q, want yes", ipv6)
			}
			if ipv6UDP != tc.wantIPv6 {
				t.Fatalf("ipv6_udp = %q, want %q", ipv6UDP, tc.wantIPv6)
			}
		})
	}
}

func TestProxyCellCheckDetailIPv6No(t *testing.T) {
	now := time.Unix(1000, 0)
	withUDPCheck(t, udpStoreWithResult("10.0.0.2:1080", proxyUDPResult{Status: proxyUDPOK}, now))
	withV6Ledger(t, now, map[string]v6Verdict{"10.0.0.2:1080": v6No})

	_, _, _, ipv6, ipv6UDP := proxyCellCheckDetail(proxyCellRaw{Index: 2, Key: "10.0.0.2:1080", State: ProxyCellUp})
	if ipv6 != "no" || ipv6UDP != "" {
		t.Fatalf("ipv6 row = %q %q, want no with no udp state", ipv6, ipv6UDP)
	}
}

func TestProxyCellCheckDetailNoEvidence(t *testing.T) {
	t.Run("no check and no controller", func(t *testing.T) {
		withUDPCheck(t, &proxyUDPCheckStore{entries: map[string]*proxyUDPCheckEntry{}})
		setProcessV6Pins(nil)
		udp, tcpExit, udpExit, ipv6, ipv6UDP := proxyCellCheckDetail(proxyCellRaw{Index: 4, Key: "10.0.0.4:1080", State: ProxyCellUp})
		if udp != "unchecked" || tcpExit != "" || udpExit != "" || ipv6 != "" || ipv6UDP != "" {
			t.Fatalf("cold detail = %q %q %q %q %q, want unchecked with no ipv6", udp, tcpExit, udpExit, ipv6, ipv6UDP)
		}
	})
	t.Run("check running", func(t *testing.T) {
		withUDPCheck(t, udpStoreWithRunningCheck("10.0.0.5:1080"))
		setProcessV6Pins(nil)
		udp, _, _, _, _ := proxyCellCheckDetail(proxyCellRaw{Index: 5, Key: "10.0.0.5:1080", State: ProxyCellUp})
		if udp != "unchecked" {
			t.Fatalf("udp = %q while a check runs, want unchecked", udp)
		}
	})
	t.Run("expired ledger verdict", func(t *testing.T) {
		clock := time.Unix(1000, 0)
		ledger := newV6Ledger(func() time.Time { return clock })
		ledger.Record("10.0.0.6:1080", v6Yes)
		setProcessV6Pins(newV6PinController(ledger, nil))
		t.Cleanup(func() { setProcessV6Pins(nil) })
		withUDPCheck(t, &proxyUDPCheckStore{entries: map[string]*proxyUDPCheckEntry{}})

		clock = clock.Add(v6YesTTL + time.Minute)
		_, _, _, ipv6, _ := proxyCellCheckDetail(proxyCellRaw{Index: 6, Key: "10.0.0.6:1080", State: ProxyCellUp})
		if ipv6 != "" {
			t.Fatalf("expired verdict reported %q, want absent", ipv6)
		}
	})
}

func TestProxyCellCheckDetailNonIPExitsDropped(t *testing.T) {
	now := time.Unix(1000, 0)
	withUDPCheck(t, udpStoreWithResult("10.0.0.7:1080", proxyUDPResult{
		Status:  proxyUDPOK,
		TCPExit: "not-an-ip",
		UDPExit: "also not an ip",
	}, now))
	setProcessV6Pins(nil)

	_, tcpExit, udpExit, _, _ := proxyCellCheckDetail(proxyCellRaw{Index: 7, Key: "10.0.0.7:1080", State: ProxyCellUp})
	if tcpExit != "" || udpExit != "" {
		t.Fatalf("exits = %q %q, want both dropped", tcpExit, udpExit)
	}
}

func TestProxyCellDetailWireFields(t *testing.T) {
	now := time.Unix(1000, 0)
	withUDPCheck(t, udpStoreWithResult("10.0.0.8:1080", proxyUDPResult{
		Status:  proxyUDPOK,
		TCPExit: "203.0.113.7",
	}, now))
	withV6Ledger(t, now, map[string]v6Verdict{"10.0.0.8:1080": v6Yes})

	rawBytes, err := json.Marshal(ProxyCellDetail{
		Index:   8,
		Addr:    "10.0.0.8:1080",
		State:   ProxyCellUp,
		UDP:     "ok",
		TCPExit: "203.0.113.7",
		IPv6:    "yes",
		IPv6UDP: "yes",
	})
	if err != nil {
		t.Fatal(err)
	}
	var decoded map[string]any
	if err := json.Unmarshal(rawBytes, &decoded); err != nil {
		t.Fatal(err)
	}
	for _, field := range []string{"udp", "tcp_exit", "ipv6", "ipv6_udp"} {
		if _, ok := decoded[field]; !ok {
			t.Fatalf("wire JSON has no %q: %s", field, rawBytes)
		}
	}

	// A record with no check state must not carry the fields at all, so an
	// older client cannot read an empty string as a verdict.
	bare, err := json.Marshal(ProxyCellDetail{Index: 9, Addr: "10.0.0.9:1080"})
	if err != nil {
		t.Fatal(err)
	}
	var bareDecoded map[string]any
	if err := json.Unmarshal(bare, &bareDecoded); err != nil {
		t.Fatal(err)
	}
	for _, field := range []string{"udp", "tcp_exit", "udp_exit", "ipv6", "ipv6_udp"} {
		if _, ok := bareDecoded[field]; ok {
			t.Fatalf("absent %q was serialized: %s", field, bare)
		}
	}
}
