package miner

import "testing"

// CPU time never goes back while the process runs, and the collectors carry it.
func TestReadProcessCPUSecondsDoesNotGoBack(t *testing.T) {
	first, ok := readProcessCPUSeconds()
	if !ok {
		t.Skip("the platform does not report process CPU time")
	}
	x := 0
	for i := 0; i < 3_000_000; i++ {
		x += i % 7
	}
	_ = x
	second, _ := readProcessCPUSeconds()
	if first < 0 || second < first {
		t.Fatalf("cpu seconds went back: %v then %v", first, second)
	}
	if r := collectMinerResources(); r.CPUSeconds == nil || *r.CPUSeconds < second {
		t.Fatalf("the snapshot resources lost the cpu figure: %v", r.CPUSeconds)
	}
	if r := collectMinerResources(); r.CPUAtUnixMilli == nil || *r.CPUAtUnixMilli <= 0 {
		t.Fatalf("the cpu figure carries no read time: %v", r.CPUAtUnixMilli)
	}
	if r := collectMetricsResources(); r.CPUSeconds == nil {
		t.Fatal("the gauge resources lost the cpu figure")
	}
}
