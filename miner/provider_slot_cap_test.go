package miner

import (
	"fmt"
	"testing"

	"github.com/urnetwork/connect"
)

// More slots than the census holds are cut to the bound instead of refusing
// the start: the direct slot and the curated proxies stay, URL proxies go last.
func TestCapProviderSlotsKeepsDirectAndCuratedFirst(t *testing.T) {
	const limit = 4096
	settings := []*connect.ProxySettings{nil}
	source := map[string]string{}
	add := func(kind string, n int) {
		for i := range n {
			s := &connect.ProxySettings{Network: "tcp", Address: fmt.Sprintf("%s-%d.invalid:1080", kind, i)}
			source[s.Key()] = kind
			settings = append(settings, s)
		}
	}
	// URL entries come first, so order alone would drop the curated ones
	add("url", 4000)
	add("file", 200)

	kept, dropped := capProviderSlots(settings, source, limit)
	if len(kept) != limit || dropped != 4201-limit || kept[0] != nil {
		t.Fatalf("kept=%d dropped=%d first=%v", len(kept), dropped, kept[0])
	}
	curated := 0
	for _, s := range kept[1:] {
		if source[s.Key()] == "file" {
			curated++
		}
	}
	if curated != 200 {
		t.Fatalf("curated kept = %d, want 200", curated)
	}
	// configured order is preserved, and the dropped URL entries are the last
	if kept[1].Address != "url-0.invalid:1080" || kept[len(kept)-1].Address != "file-199.invalid:1080" {
		t.Fatalf("order changed: %s .. %s", kept[1].Address, kept[len(kept)-1].Address)
	}
	if err := validateProviderRegistrationSlots(kept); err != nil {
		t.Fatalf("capped list is refused: %v", err)
	}

	small := settings[:10]
	if kept, dropped := capProviderSlots(small, source, limit); dropped != 0 || len(kept) != 10 {
		t.Fatalf("small list changed: %d %d", len(kept), dropped)
	}
}
