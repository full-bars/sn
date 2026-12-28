package miner

import (
	"testing"
	"time"

	"github.com/urnetwork/connect"
)

func recordBackendFailures(tracker *connect.BackendHealthTracker, index int, now time.Time) {
	for range connect.BackendFailMinErrors {
		tracker.Record(index, "dial refused", now)
	}
}

// A stopped slot must not leave its record behind in the process health
// tracker. Reloads mint a new slot index each time, so a record that outlives
// its slot grows for the life of the process.
func TestUnregisterBackendSlotForgetsBackendHealth(t *testing.T) {
	const index = 424201
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	tracker := connect.BackendHealth()
	tracker.Forget(index)
	t.Cleanup(func() {
		unregisterBackendSlot(index)
		tracker.Forget(index)
	})

	registerBackendSlot(index, &connect.ProxySettings{Address: "192.0.2.10:1080"})
	recordBackendFailures(tracker, index, now)
	stale := []connect.BackendProxyState{{Index: index, Address: "192.0.2.10:1080", Up: true}}
	if w := tracker.TakeWindow(stale, now.Add(connect.BackendFailAfter)); len(w.Failing) != 1 {
		t.Fatalf("setup: tracker has no failing record, got %v", w.Failing)
	}

	unregisterBackendSlot(index)
	if w := tracker.TakeWindow(stale, now.Add(2*connect.BackendFailAfter)); len(w.Failing) != 0 {
		t.Fatalf("stopped slot left a health record: %v", w.Failing)
	}
}

// Requests on the direct path are recorded under index 0, and the direct slot
// is never registered. An unregister call for an index with no slot must leave
// that record alone.
func TestUnregisterBackendSlotKeepsDirectRecord(t *testing.T) {
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	tracker := connect.BackendHealth()
	tracker.Forget(0)
	t.Cleanup(func() { tracker.Forget(0) })

	recordBackendFailures(tracker, 0, now)
	unregisterBackendSlot(0)
	direct := []connect.BackendProxyState{{Index: 0, Address: "direct", Up: true}}
	if failing, _ := tracker.Check(direct, now.Add(connect.BackendFailAfter)); len(failing) != 1 {
		t.Fatalf("unregistering an unregistered index dropped the direct record: %v", failing)
	}
}

// An index reused for a new identity must not inherit the old identity's
// health, while re-registering the same identity keeps its history.
func TestRegisterBackendSlotForgetsOnKeyChange(t *testing.T) {
	const index = 424202
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	tracker := connect.BackendHealth()
	tracker.Forget(index)
	t.Cleanup(func() {
		unregisterBackendSlot(index)
		tracker.Forget(index)
	})

	registerBackendSlot(index, &connect.ProxySettings{Address: "192.0.2.11:1080"})
	recordBackendFailures(tracker, index, now)
	registerBackendSlot(index, &connect.ProxySettings{Address: "192.0.2.12:1080"})
	replaced := []connect.BackendProxyState{{Index: index, Address: "192.0.2.12:1080", Up: true}}
	if failing, _ := tracker.Check(replaced, now.Add(connect.BackendFailAfter)); len(failing) != 0 {
		t.Fatalf("new identity inherited the old health record: %v", failing)
	}

	recordBackendFailures(tracker, index, now.Add(10*time.Minute))
	registerBackendSlot(index, &connect.ProxySettings{Address: "192.0.2.12:1080"})
	if failing, _ := tracker.Check(replaced, now.Add(20*time.Minute)); len(failing) != 1 {
		t.Fatalf("same identity lost its health record: %v", failing)
	}
}
