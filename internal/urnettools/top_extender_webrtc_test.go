package urnettools

import (
	"bytes"
	"strings"
	"testing"
)

// WebRTC bytes show in the box and in status, and the part with no known
// family is named as such.
func TestWebRtcBytesShowWithUnknownFamily(t *testing.T) {
	r := ExtenderReading{Source: SourceControlSocket, Running: true, CarrierBytes: []ExtenderCarrierBytes{{
		Carrier: "webrtc", IngressBytes: 4096, EgressBytes: 2048, IngressBytesV4: 1024, EgressBytesV4: 1024,
		ConnsTotal: 3, ConnsTotalV4: 1,
	}}}
	m := extenderTestModel(t)
	m.extender = r
	var box []string
	for _, row := range m.extenderLines() {
		box = append(box, row.key+" "+row.value)
	}
	text := strings.Join(box, "\n")
	for _, want := range []string{"webrtc ↓4.0 KiB ↑2.0 KiB", "other ↓3.0 KiB ↑1.0 KiB family unknown"} {
		if !strings.Contains(text, want) {
			t.Errorf("box missing %q:\n%s", want, text)
		}
	}
	var status bytes.Buffer
	formatExtenderTraffic(&status, r.CarrierBytes)
	for _, want := range []string{"webrtc:", "unknown:", "0 now, 2 total"} {
		if !strings.Contains(status.String(), want) {
			t.Errorf("status missing %q:\n%s", want, status.String())
		}
	}
}

// The count is open connections, so every screen calls it that. One client can
// hold several.
func TestExtenderOpenConnectionsAreNotCalledClients(t *testing.T) {
	r := ExtenderReading{Source: SourceControlSocket, Running: true, ConnectionCount: 5, LiveClients: 5}
	m := extenderTestModel(t)
	m.extender = r
	found := false
	for _, row := range m.extenderLines() {
		found = found || (row.key == "conns" && row.value == "5 open")
	}
	if !found {
		t.Error("box has no conns row")
	}
	popup := false
	for _, row := range extenderPopupRows(r, -1) {
		if row.key == "clients" {
			t.Errorf("pop-out row is labelled clients: %+v", row)
		}
		popup = popup || (row.key == "conns" && row.value == "5 open")
	}
	if !popup {
		t.Error("pop-out has no conns row")
	}
}
