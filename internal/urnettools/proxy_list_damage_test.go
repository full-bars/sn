package urnettools

import (
	"encoding/json"
	"strings"
	"testing"
	"time"
)

func TestProxyListDamageIsReportedEverywhere(t *testing.T) {
	var s NodeSnapshot
	if err := json.Unmarshal([]byte(`{"proxy_list_damaged":{"path":"/home/u/.urnetwork/proxy","off":true}}`), &s); err != nil {
		t.Fatal(err)
	}
	if s.ProxyListDamaged == nil {
		t.Fatal("the field did not decode")
	}

	lines := strings.Join(proxyListDamageLines(s.ProxyListDamaged), "\n")
	for _, want := range []string{"saved proxies are OFF", "/home/u/.urnetwork/proxy", "move it away"} {
		if !strings.Contains(lines, want) {
			t.Errorf("status lines lack %q: %s", want, lines)
		}
	}

	// The status command prints the warning and the repair hint.
	orig := fetchSnapshotFn
	t.Cleanup(func() { fetchSnapshotFn = orig })
	fetchSnapshotFn = func(Provider) (*NodeSnapshot, json.RawMessage, error) {
		return &s, nil, nil
	}
	out := captureStdout(t, func() { printLiveBlock(Provider{}) })
	for _, want := range []string{"Live (provider", "saved proxies are OFF", "/home/u/.urnetwork/proxy", "move it away"} {
		if !strings.Contains(out, want) {
			t.Errorf("status output lacks %q:\n%s", want, out)
		}
	}

	alerts := topAlerts(&s, ExtenderReading{}, nil, time.Now())
	if len(alerts) != 1 || alerts[0].key != "proxy-list" || alerts[0].level != topBad {
		t.Fatalf("alerts = %+v", alerts)
	}

	now := time.Unix(1_800_000_000, 0)
	m := &topModel{}
	m.noteProxyList(now, nil, &s)
	m.noteProxyList(now, &s, &s)
	if len(m.events) != 2 || !strings.Contains(m.events[0].Text, "move away /home/u/.urnetwork/proxy") || !strings.Contains(m.events[1].Text, "saved proxies are OFF") {
		t.Fatalf("events = %+v", m.events)
	}
	m.noteProxyList(now, &s, &NodeSnapshot{})
	if len(m.events) != 3 || m.events[2].Text != "proxy list repaired" {
		t.Fatalf("events = %+v", m.events)
	}
}
