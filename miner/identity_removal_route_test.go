package miner

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/urnetwork/connect"

	"github.com/urfoundation/sn/clientauth"
)

// removalCheckFixture serves the platform's "client does not exist" answer
// and counts every request that reaches it.
func removalCheckFixture(t *testing.T) (dir, apiUrl string, requests *atomic.Int32) {
	t.Helper()
	dir = t.TempDir()
	t.Setenv("URNETWORK_STATE_DIR", dir)
	t.Setenv("DISABLE_DIRECT_IP", "")
	count := &atomic.Int32{}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		count.Add(1)
		if r.URL.Path == "/network/auth-client" {
			_, _ = w.Write([]byte(`{"error":{"message":"Client does not exist."}}`))
			return
		}
		w.WriteHeader(http.StatusNotFound)
	}))
	t.Cleanup(server.Close)
	if err := clientauth.WriteToken(filepath.Join(dir, "jwt"), providerRegistrationTestToken(t, "", "bootstrap")); err != nil {
		t.Fatal(err)
	}
	return dir, server.URL, count
}

func writeRemovalClient(t *testing.T, path, clientId string) {
	t.Helper()
	if err := clientauth.WriteToken(path, providerRegistrationTestToken(t, clientId, "client")); err != nil {
		t.Fatal(err)
	}
}

func removalTestContext(t *testing.T) context.Context {
	return context.WithValue(t.Context(), providerRegistrationHooksKey{}, providerRegistrationHooks{
		confirmationSleep: func(ctx context.Context, _ time.Duration) error { return ctx.Err() },
	})
}

// A proxied slot confirms removal over its own proxy and never dials the host
// address.
func TestRemovalCheckUsesTheSlotsProxy(t *testing.T) {
	dir, apiUrl, requests := removalCheckFixture(t)
	relay, relayed := newSyntheticSocksRelay(t)
	proxy := &connect.ProxySettings{Network: "tcp", Address: relay}
	identities := newProviderSlotIdentities([]*connect.ProxySettings{proxy})
	clientPath := filepath.Join(dir, providerClientJwtName(identities, proxy))
	writeRemovalClient(t, clientPath, "00000000-0000-0000-0000-000000000201")
	routes := newRemovalRouteTable()
	routes.remember(identities, []*connect.ProxySettings{nil, proxy})

	var checks int
	check := newRemovalCheck(removalTestContext(t), apiUrl, filepath.Join(dir, "jwt"), func(path string) (*connect.ProxySettings, bool) {
		checks++
		settings, ok := routes.routeFor(path)
		if !ok || settings != proxy {
			t.Fatalf("check %d did not select the slot proxy", checks)
		}
		return settings, ok
	})
	if !check(nil, clientPath) {
		t.Fatal("the proxied slot did not confirm the removal over its proxy")
	}
	if checks != 2 || requests.Load() < 2 {
		t.Fatalf("got %d checks and %d requests, want both confirmations", checks, requests.Load())
	}
	if atomic.LoadInt64(relayed) < 2 {
		t.Fatal("the proxied slot's removal check dialed directly")
	}
}

// A proxied slot whose proxy is unreachable keeps its credential: the removal
// check never falls back to the host address.
func TestRemovalCheckProxiedSlotFailsClosedWhenProxyIsDown(t *testing.T) {
	dir, apiUrl, requests := removalCheckFixture(t)
	proxy := &connect.ProxySettings{Network: "tcp", Address: "127.0.0.1:1"}
	identities := newProviderSlotIdentities([]*connect.ProxySettings{proxy})
	clientPath := filepath.Join(dir, providerClientJwtName(identities, proxy))
	writeRemovalClient(t, clientPath, "00000000-0000-0000-0000-000000000204")
	routes := newRemovalRouteTable()
	routes.remember(identities, []*connect.ProxySettings{proxy})

	ctx, cancel := context.WithTimeout(t.Context(), 250*time.Millisecond)
	defer cancel()
	check := newRemovalCheck(ctx, apiUrl, filepath.Join(dir, "jwt"), routes.routeFor)
	if check(nil, clientPath) {
		t.Fatal("a slot with a dead proxy confirmed removal")
	}
	if requests.Load() != 0 {
		t.Fatalf("a dead proxy fell back to the host address: %d requests", requests.Load())
	}
}

// A slot whose proxy route is unknown keeps its credential: the check never
// falls back to the host address for a proxy credential path.
func TestRemovalCheckNeverFallsBackForUnknownProxySlot(t *testing.T) {
	dir, apiUrl, requests := removalCheckFixture(t)
	clientPath := filepath.Join(dir, ".provider-0123456789abcdef.jwt")
	writeRemovalClient(t, clientPath, "00000000-0000-0000-0000-000000000202")
	check := newRemovalCheck(removalTestContext(t), apiUrl, filepath.Join(dir, "jwt"), newRemovalRouteTable().routeFor)
	if check(nil, clientPath) {
		t.Fatal("an unknown proxy slot confirmed removal")
	}
	if requests.Load() != 0 {
		t.Fatalf("an unknown proxy slot dialed the host address: %d requests", requests.Load())
	}
}

// The direct slot confirms over the host route only while direct is on.
func TestRemovalCheckDirectSlotHonoursDirectOff(t *testing.T) {
	dir, apiUrl, requests := removalCheckFixture(t)
	clientPath := filepath.Join(dir, ".provider.jwt")
	writeRemovalClient(t, clientPath, "00000000-0000-0000-0000-000000000203")
	routes := newRemovalRouteTable()
	check := newRemovalCheck(removalTestContext(t), apiUrl, filepath.Join(dir, "jwt"), routes.routeFor)

	if err := os.WriteFile(filepath.Join(dir, "direct"), []byte("off"), 0o600); err != nil {
		t.Fatal(err)
	}
	if check(nil, clientPath) {
		t.Fatal("the direct slot confirmed removal with direct off")
	}
	if requests.Load() != 0 {
		t.Fatalf("direct off still dialed the host address: %d requests", requests.Load())
	}

	if err := os.WriteFile(filepath.Join(dir, "direct"), []byte("on"), 0o600); err != nil {
		t.Fatal(err)
	}
	if !check(nil, clientPath) {
		t.Fatal("the direct slot did not confirm removal with direct on")
	}
	if requests.Load() == 0 {
		t.Fatal("direct-on removal sent no request")
	}
}

// A route added by a later reload is used for that slot's removal check.
func TestRemovalRouteTableRemembersReloadedProxies(t *testing.T) {
	identities := newProviderSlotIdentities(nil)
	routes := newRemovalRouteTable()
	proxy := &connect.ProxySettings{Network: "tcp", Address: "127.0.0.1:1080"}
	routes.remember(identities, []*connect.ProxySettings{proxy})
	clientPath := filepath.Join(t.TempDir(), providerClientJwtName(identities, proxy))
	if got, ok := routes.routeFor(clientPath); !ok || got != proxy {
		t.Fatalf("routeFor(%s) = %v, %v; want the remembered proxy", filepath.Base(clientPath), got, ok)
	}
}
