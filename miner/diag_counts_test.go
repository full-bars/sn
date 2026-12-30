package miner

import (
	"testing"
)

// The diagnostic summary total is the configured pool, held and parked
// included, not only the up/down buckets.
func TestDiagProxyCountIncludesHeldAndParked(t *testing.T) {
	original := minerControlSnapshot
	t.Cleanup(func() { minerControlSnapshot = original })
	minerControlSnapshot = func() (*nodeSnapshot, error) {
		return &nodeSnapshot{
			ProxiesKnown: true,
			Proxies: snapshotProxies{
				Up: 100, Held: 20, Parked: 880, DirectExcluded: true,
			},
		}, nil
	}
	st := collectDiagStats()
	if st.ProxyCount != 1000 {
		t.Fatalf("diag proxy total = %d, want 1000 (100 up, 20 held, 880 parked)", st.ProxyCount)
	}
	if st.ProxyHeld != 20 || st.ProxyParked != 880 {
		t.Fatalf("diag held=%d parked=%d, want 20/880", st.ProxyHeld, st.ProxyParked)
	}
}
