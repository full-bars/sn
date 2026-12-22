package urnettools

import (
	"encoding/json"
	"testing"
)

func TestExtenderServedUnavailableWindowsFormatNA(t *testing.T) {
	unavailable := ExtenderServed{ProcessServed: 17, WindowsUnavailable: true}
	if got := extenderServedText(unavailable); got != "n/a 24h n/a 7d 17 process" {
		t.Fatalf("unavailable served text = %q, want n/a windows", got)
	}
	zero := ExtenderServed{Last24h: 0, Last7d: 0, ProcessServed: 0}
	if got := extenderServedText(zero); got != "0 24h 0 7d 0 process" {
		t.Fatalf("reported zero served text = %q, want numeric zero", got)
	}
}

func TestExtenderServedUnmarshalTracksWindowPresence(t *testing.T) {
	var absent ExtenderServed
	if err := json.Unmarshal([]byte(`{"lifetime":7}`), &absent); err != nil {
		t.Fatal(err)
	}
	if !absent.WindowsUnavailable || absent.ProcessServed != 7 {
		t.Fatalf("absent windows decoded %+v, want unavailable lifetime 7", absent)
	}
	var present ExtenderServed
	if err := json.Unmarshal([]byte(`{"last_24h":0,"last_7d":0,"lifetime":0}`), &present); err != nil {
		t.Fatal(err)
	}
	if present.WindowsUnavailable {
		t.Fatalf("reported zero windows decoded %+v, want numeric zeros", present)
	}
	if got := extenderServedText(present); got != "0 24h 0 7d 0 process" {
		t.Fatalf("reported zero windows text = %q", got)
	}
}

func TestExtenderPopupShowsUnavailableWindowsAsNA(t *testing.T) {
	servedOf := func(r ExtenderReading) string {
		for _, row := range extenderPopupRows(r, -1) {
			if row.key == "served" {
				return row.value
			}
		}
		return ""
	}
	unavailable := ExtenderReading{Source: SourceControlSocket, Running: true, RoleState: "serving",
		Served: ExtenderServed{ProcessServed: 9, WindowsUnavailable: true}}
	if got := servedOf(unavailable); got != "n/a 24h n/a 7d 9 process" {
		t.Fatalf("unavailable popup served = %q, want n/a windows", got)
	}
	zero := ExtenderReading{Source: SourceControlSocket, Running: true, RoleState: "serving",
		Served: ExtenderServed{Last24h: 0, Last7d: 0, ProcessServed: 9}}
	if got := servedOf(zero); got != "0 24h 0 7d 9 process" {
		t.Fatalf("reported zero popup served = %q, want numeric zero", got)
	}
}
