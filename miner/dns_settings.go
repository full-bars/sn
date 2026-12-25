package miner

import (
	"strings"
)

// The dns_backup key turns the backup DoH servers of the pinned connect on or
// off. They are on by default; the miner replays a persisted value at startup
// before any provider starts a lookup, and a set or clear applies live.

// dnsBackupEnabledValue reports whether a control value leaves the backups on.
// Any case of off turns them off; anything else is on, the default.
func dnsBackupEnabledValue(value string) bool {
	return !strings.EqualFold(strings.TrimSpace(value), "off")
}

// dnsBackupValue is the effective dns_backup setting for state: the stored
// value when it has one, else the startup default from controlLiveDefaults.
func dnsBackupValue(state *controlState) string {
	value := controlLiveDefaults["dns_backup"]
	if v, ok := state.get("dns_backup"); ok && strings.TrimSpace(v) != "" {
		value = strings.TrimSpace(v)
	}
	return value
}

// replayDnsBackupAtStartup applies the persisted dns_backup setting before the
// first DoH lookup of the process. The switch is process state in the pinned
// connect, which a restart resets to on, so a persisted off has to reach it
// before any provider builds a transport. A key with no persisted value takes
// the default from controlLiveDefaults.
func replayDnsBackupAtStartup(state *controlState) {
	value := dnsBackupValue(state)
	if err := applyControlLiveSideEffect("dns_backup", value); err != nil {
		tlog("[control] failed to apply dns_backup=%s at startup: %s\n", value, err)
	}
}
