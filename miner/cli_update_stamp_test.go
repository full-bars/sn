package miner

import "testing"

func TestReleaseStampComparison(t *testing.T) {
	for _, pair := range [][2]string{{"v2026.9.8-42-sn", "2026.09.08+42"}, {"2026.11.5+9", "v2026.11.05-9"}, {"dev", "dev"}} {
		if !sameMinerVersion(pair[0], pair[1]) {
			t.Errorf("versions should match: %q %q", pair[0], pair[1])
		}
	}
	for _, pair := range [][2]string{{"2026.9.8+42", "2026.9.8-43"}, {"dev", "vdev"}, {"2026.9.8+42-dirty", "2026.9.8-42"}} {
		if sameMinerVersion(pair[0], pair[1]) {
			t.Errorf("versions should differ: %q %q", pair[0], pair[1])
		}
	}
	a, ok := parseMinerReleaseVersion("2026.9.30+10")
	if !ok {
		t.Fatal("bad stamp")
	}
	b, ok := parseMinerReleaseVersion("v2026.10.1-1-sn")
	if !ok || !b.newerThan(a) {
		t.Fatal("date ordering")
	}
}
