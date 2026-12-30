package miner

import (
	"sort"
	"sync"
	"time"

	"github.com/urnetwork/connect"
)

// backendSlotTable holds the slots this run launched, so the backend health
// reporter can classify every proxy slot from the live health registry. The key
// of a slot is its identity key (address, with the user when it has one), the
// same key the live health registry and the reaper use.
var backendSlotTable = struct {
	sync.Mutex
	slots map[int]backendSlot
}{slots: map[int]backendSlot{}}

type backendSlot struct {
	address string
	key     string
}

// registerBackendSlot publishes one launched slot under its slot index and
// stamps the index on the settings, so a request made through this slot is
// counted against it.
func registerBackendSlot(index int, settings *connect.ProxySettings) {
	if settings == nil {
		return
	}
	settings.Index = index
	key := settings.Key()
	backendSlotTable.Lock()
	previous, existed := backendSlotTable.slots[index]
	backendSlotTable.slots[index] = backendSlot{
		address: settings.Address,
		key:     key,
	}
	backendSlotTable.Unlock()
	// An index reused for a different identity must not inherit the health
	// record of the identity it replaced.
	if existed && previous.key != key {
		connect.BackendHealth().Forget(index)
	}
}

// unregisterBackendSlot drops a slot that stopped. The direct slot (index 0)
// has no proxy settings and is never registered. Only a registered slot's
// health record is forgotten: requests on the direct path are recorded under
// index 0, and the direct slot stopping is not that path changing identity.
func unregisterBackendSlot(index int) {
	backendSlotTable.Lock()
	_, existed := backendSlotTable.slots[index]
	delete(backendSlotTable.slots, index)
	backendSlotTable.Unlock()
	if existed {
		connect.BackendHealth().Forget(index)
	}
}

// proxyBackendStates lists every launched proxy slot with what the live health
// registry knows about it, for the backend health summary. Like the provider's
// registry snapshot it changes no baseline, so it can be called at any rate.
func proxyBackendStates() []connect.BackendProxyState {
	now := time.Now()

	backendSlotTable.Lock()
	indices := make([]int, 0, len(backendSlotTable.slots))
	for index := range backendSlotTable.slots {
		indices = append(indices, index)
	}
	sort.Ints(indices)
	slots := make([]backendSlot, len(indices))
	for i, index := range indices {
		slots[i] = backendSlotTable.slots[index]
	}
	backendSlotTable.Unlock()

	states := make([]connect.BackendProxyState, 0, len(slots))
	proxyLiveHealthRegistry.Lock()
	defer proxyLiveHealthRegistry.Unlock()
	expireConnectingLocked(now)
	for i, index := range indices {
		slot := slots[i]
		entry := proxyLiveHealthRegistry.byKey[slot.key]
		held := !entry.platformHoldUntil(now).IsZero()
		states = append(states, connect.BackendProxyState{
			Index:   index,
			Address: slot.address,
			Up:      entry.Health == "up",
			// An identity in its first connect, or one nothing has observed
			// yet, is starting, not down. A held identity is counted as held
			// instead.
			Starting: entry.Health == "connecting" || (entry.Health == "" && !held),
			Held:     held,
		})
	}
	return states
}
