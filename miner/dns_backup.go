package miner

import "strings"

// resolveDnsBackup reports whether the backup DoH servers are on. They are on
// unless the stored setting is off.
func resolveDnsBackup(state *controlState) bool {
	value, _ := state.get("dns_backup")
	return !strings.EqualFold(strings.TrimSpace(value), "off")
}
