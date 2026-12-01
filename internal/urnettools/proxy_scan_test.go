package urnettools

import (
	"bufio"
	"encoding/json"
	"net"
	"path/filepath"
	"strings"
	"testing"
)

func TestProxyScanCommandWiring(t *testing.T) {
	dir := shortSocketDir(t)
	ln, err := net.Listen("unix", filepath.Join(dir, "provider.sock"))
	if err != nil {
		t.Fatalf("listen unix: %v", err)
	}
	t.Cleanup(func() { ln.Close() })
	gotCh := make(chan controlRequest, 1)
	go func() {
		conn, err := ln.Accept()
		if err != nil {
			return
		}
		defer conn.Close()
		line, err := bufio.NewReader(conn).ReadBytes('\n')
		if err != nil {
			return
		}
		var req controlRequest
		if err := json.Unmarshal(line, &req); err != nil {
			return
		}
		gotCh <- req
		_ = json.NewEncoder(conn).Encode(controlResponse{OK: true, Value: "started"})
	}()

	p := Provider{StateDir: dir, User: "test"}
	if err := cmdProxyScanTarget(p, false); err != nil {
		t.Fatalf("scan target: %v", err)
	}
	got := <-gotCh
	if got.Cmd != "proxy_scan" {
		t.Fatalf("command=%q, want proxy_scan", got.Cmd)
	}
	if err := cmdProxyScanTarget(p, true); err != nil {
		t.Fatalf("dry-run scan target: %v", err)
	}
}

func TestProxyHelpListsScan(t *testing.T) {
	if help := newProxyCmd().Long; !strings.Contains(help, "scan") {
		t.Fatalf("proxy help does not list scan: %s", help)
	}
	if err := cmdProxy([]string{"bogus-subcommand"}, false, false); err == nil || !strings.Contains(err.Error(), "scan") {
		t.Fatalf("proxy subcommand error does not list scan: %v", err)
	}
}

func TestStatusShowsScanAndDirect(t *testing.T) {
	s := topFlowing(t)
	s.Proxies.Scan = &SnapshotProxyScan{Running: true, Checked: 2, Total: 5, Reason: "running"}
	s.Proxies.Direct = &SnapshotDirectCapability{UDP: "ok", IPv6: "yes", UDPExit: "198.51.100.2"}
	out := renderLiveBlock(s, liveOpts{}, "")
	if !strings.Contains(out, "2/5") {
		t.Fatalf("status has no scan progress: %s", out)
	}
	if !strings.Contains(out, "udp ok") || !strings.Contains(out, "ipv6 yes") {
		t.Fatalf("status has no direct result: %s", out)
	}
}

func TestScanSocketPathFollowsStateDir(t *testing.T) {
	dir := t.TempDir()
	prev := sendProxyScanRequest
	t.Cleanup(func() { sendProxyScanRequest = prev })
	var gotPath string
	sendProxyScanRequest = func(sockPath string) (controlResponse, error) {
		gotPath = sockPath
		return controlResponse{OK: true, Value: "started"}, nil
	}
	if err := cmdProxyScanTarget(Provider{StateDir: dir}, false); err != nil {
		t.Fatalf("scan target: %v", err)
	}
	if want := filepath.Join(dir, "provider.sock"); gotPath != want {
		t.Fatalf("socket path = %q, want %q", gotPath, want)
	}
}

func TestProxyScanRejectsEmptyStateDir(t *testing.T) {
	prev := sendProxyScanRequest
	t.Cleanup(func() { sendProxyScanRequest = prev })
	called := false
	sendProxyScanRequest = func(sockPath string) (controlResponse, error) {
		called = true
		return controlResponse{OK: true, Value: "started"}, nil
	}

	if err := cmdProxyScanTarget(Provider{User: "test"}, false); err == nil {
		t.Fatal("expected error when StateDir is empty, got nil")
	}
	if called {
		t.Fatal("sendProxyScanRequest was called with empty StateDir")
	}
	if err := cmdProxyScanTarget(Provider{User: "test"}, true); err != nil {
		t.Fatalf("dry-run with empty StateDir failed: %v", err)
	}
	if called {
		t.Fatal("sendProxyScanRequest was called during dry-run with empty StateDir")
	}
}

func TestProxyScanRejectsPositionalOperands(t *testing.T) {
	prevSend := sendProxyScanRequest
	t.Cleanup(func() { sendProxyScanRequest = prevSend })
	called := false
	sendProxyScanRequest = func(sockPath string) (controlResponse, error) {
		called = true
		return controlResponse{OK: true, Value: "started"}, nil
	}

	for _, args := range [][]string{
		{"scan", "unexpected"},
		{"scan", "--unit", "provider-a", "extra"},
		{"scan", "--file=proxies.txt"},
	} {
		err := cmdProxy(args, false, false)
		if err == nil || !strings.Contains(err.Error(), "proxy scan takes no positional arguments") {
			t.Fatalf("cmdProxy(%v) = %v, want positional argument error", args, err)
		}
	}
	if called {
		t.Fatal("sendProxyScanRequest was called despite positional operand")
	}

	dir := shortSocketDir(t)
	if err := cmdProxy([]string{"scan", "--state-dir", dir}, false, false); err != nil {
		if strings.Contains(err.Error(), "positional") {
			t.Fatalf("documented no-operand scan rejected as positional: %v", err)
		}
		if !strings.Contains(err.Error(), "matches no provider") && !strings.Contains(err.Error(), "no providers found") {
			t.Fatalf("documented no-operand scan unexpected error: %v", err)
		}
	}
}
