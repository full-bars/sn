package miner

// controlLiveValue reads a setting that the control socket both applies live and persists.
// The persisted control state comes first, because it is loaded at startup and so survives a
// restart. The in-process override state is the fallback for a value set before that state exists.
func controlLiveValue(key string) (string, bool) {
	if state := globalControlState; state != nil {
		if value, ok := state.get(key); ok {
			return value, true
		}
	}
	return globalProxyControlState.get(key)
}
