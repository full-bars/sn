package urnettools

import "testing"

func TestExtenderPopupLegacyPortErrorFallback(t *testing.T) {
	rows := extenderPopupRows(ExtenderReading{
		Source: SourceControlSocket, Running: true, RoleState: "serving",
		Ports: []ExtenderPort{
			{Name: "dns 4053", Up: false, Error: "address already in use"},
			{Name: "dns 53", Up: false, Reason: "address_in_use", Error: "old text"},
			{Name: "udp 443", Up: false, Reason: "not_requested"},
		},
	}, -1)
	got := map[string]extenderPopupRow{}
	for _, row := range rows {
		got[row.key] = row
	}
	if row := got["dns 4053"]; row.value != "DOWN: address already in use" {
		t.Fatalf("legacy error port = %+v, want DOWN plus Error text", row)
	}
	if row := got["dns 53"]; row.value != "DOWN: address already in use" {
		t.Fatalf("reason port = %+v, want Reason to win over Error", row)
	}
	if row := got["udp 443"]; row.value != "not requested" || row.level != topInfo {
		t.Fatalf("informational port = %+v, want not requested as info", row)
	}
}
