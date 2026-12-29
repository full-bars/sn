package urnettools

import (
	"bytes"
	"strings"
	"testing"
)

// While the webrtc carrier offers the host, tcp 443 being blocked must not
// read as "not listed", and the webrtc port row says active, not bound.
func TestExtenderWebRtcOfferingWording(t *testing.T) {
	r := ExtenderReading{
		Source:    SourceControlSocket,
		RoleState: "tcp_unavailable",
		Running:   true,
		Ports: []ExtenderPort{
			{Name: "tcp 443", Up: false, Error: "address already in use"},
			{Name: "webrtc", Up: true},
		},
	}
	var b bytes.Buffer
	formatExtenderBlock(&b, r)
	text := b.String()
	if !strings.Contains(text, "webrtc active") {
		t.Fatalf("status block lacks webrtc active:\n%s", text)
	}
	if strings.Contains(text, "webrtc bound") {
		t.Fatalf("status block says webrtc bound:\n%s", text)
	}

	rows := extenderPopupRows(r, -1)
	found := false
	for _, row := range rows {
		if row.key == "state" {
			found = true
			if !strings.Contains(row.value, "webrtc active") || strings.Contains(row.value, "NOT listed") {
				t.Fatalf("popup state row = %q", row.value)
			}
		}
		if row.key == "webrtc" && row.value != "active" {
			t.Fatalf("popup webrtc row = %q, want active", row.value)
		}
	}
	if !found {
		t.Fatal("popup has no state row")
	}

	// Without webrtc, the blocked tcp still says NOT listed.
	plain := r
	plain.Ports = []ExtenderPort{{Name: "tcp 443", Up: false, Error: "address already in use"}}
	for _, row := range extenderPopupRows(plain, -1) {
		if row.key == "state" && !strings.Contains(row.value, "NOT listed") {
			t.Fatalf("plain popup state row = %q, want NOT listed", row.value)
		}
	}
}
