package miner

import (
	"encoding/json"
	"reflect"
	"testing"

	"github.com/urfoundation/sn/miner/cpuwindow"
)

func TestCPUWindowControlJSON(t *testing.T) {
	old := cpuWindowRead
	t.Cleanup(func() { cpuWindowRead = old })
	cpuWindowRead = func() cpuwindow.Reply { return cpuwindow.Reply{State: "warming", Rows: []cpuwindow.Row{}} }
	b, err := json.Marshal(handleControlRequest(newControlState(), controlRequest{Cmd: "cpu_window"}))
	if err != nil {
		t.Fatal(err)
	}
	want := `{"cpu_window":{"state":"warming","age_ms":0,"samples":0,"lost":0,"truncated":false,"rows":[]},"ok":true}`
	var got, exp map[string]any
	if err := json.Unmarshal(b, &got); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal([]byte(want), &exp); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(got, exp) {
		t.Fatalf("got %s want %s", b, want)
	}
}
