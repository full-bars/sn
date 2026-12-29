package miner

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"testing"
)

func TestProxyManagerInlineStartupPersistsProxyState(t *testing.T) {
	stateDir := withTempHome(t)
	if err := os.MkdirAll(stateDir, 0o700); err != nil {
		t.Fatalf("mkdir state dir: %v", err)
	}

	cfg := ProxyConfig{
		Auths:   map[string]*ProxyAuth{},
		Servers: make(map[string]string, 7),
	}
	for i := 1; i <= 7; i++ {
		cfg.Servers[fmt.Sprintf("198.51.100.%d:1080", i)] = ""
	}
	b, err := json.Marshal(cfg)
	if err != nil {
		t.Fatalf("marshal proxy config: %v", err)
	}
	if err := os.WriteFile(filepath.Join(stateDir, "proxy"), b, 0o600); err != nil {
		t.Fatalf("write internal proxy config: %v", err)
	}

	m := newProxyManager(defaultProxyManagerConfig())
	launch, _, err := m.start(context.Background())
	if err != nil {
		t.Fatalf("proxyManager.start: %v", err)
	}
	defer m.stop()
	if len(launch) != 7 {
		t.Fatalf("start returned %d launch proxies, want 7", len(launch))
	}

	state, err := readProxyState()
	if err != nil {
		t.Fatalf("readProxyState after start: %v", err)
	}
	if len(state.Proxies) != 7 {
		t.Fatalf("proxy.state has %d entries after start, want 7 (next_id=%d)", len(state.Proxies), state.NextID)
	}
	for _, s := range launch {
		entry, ok := state.Proxies[s.Key()]
		if !ok {
			t.Fatalf("missing proxy.state entry for %s", s.Key())
		}
		if entry.ID <= 0 {
			t.Fatalf("entry %s ID=%d, want > 0", s.Key(), entry.ID)
		}
		if entry.Source != "internal" {
			t.Fatalf("entry %s source=%q, want %q", s.Key(), entry.Source, "internal")
		}
	}

	// Simulate an empty proxy.state on disk followed by a live reload.
	if err := writeProxyState(&ProxyState{Source: "", NextID: state.NextID, Proxies: map[string]ProxyEntry{}}); err != nil {
		t.Fatalf("write empty proxy.state: %v", err)
	}
	reloaded, _, _, err := m.desiredForReload()
	if err != nil {
		t.Fatalf("desiredForReload: %v", err)
	}
	if len(reloaded) != 7 {
		t.Fatalf("desiredForReload returned %d proxies, want 7", len(reloaded))
	}
	repaired, err := readProxyState()
	if err != nil {
		t.Fatalf("readProxyState after desiredForReload: %v", err)
	}
	if len(repaired.Proxies) != 7 {
		t.Fatalf("proxy.state has %d entries after desiredForReload, want 7", len(repaired.Proxies))
	}
}
