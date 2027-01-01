package urnettools

import (
	"fmt"
	"os"
	"strconv"
	"strings"
	"time"
)

// This file restores urnet-tools commands that the Go rewrite STRIPPED from
// the legacy shell tool (Provider_Install_Linux.sh + urnet-tools.ps1):
//
//	auth            authenticate a provider (delegates to the provider binary)
//	choose-network  switch API/connect URLs (delegates to the provider binary)
//	fast-auth       toggle the auth-rate-limiter bypass marker
//	set             read/write/clear runtime tunings in ~/.urnetwork
//
// auth and choose-network delegate to the targeted provider binary via
// providerSubcommand (the same pattern proxy/summary use). They
// must NOT run parseGlobalFlags first, because the provider binary's own -f
// (force-overwrite the JWT) has to reach the provider rather than being
// consumed by the tool. fast-auth and set are file operations in the
// provider's state dir (~/.urnetwork), matching the files the provider reads
// at runtime.

// stripDryRunFlag extracts -n/--dry-run from args. Used by the delegation
// commands (auth/choose-network) that must honour dry-run rather than forward
// it to a provider binary that rejects it.
func stripDryRunFlag(args []string) (bool, []string) {
	dry := false
	var rest []string
	for _, a := range args {
		if a == "-n" || a == "--dry-run" {
			dry = true
			continue
		}
		rest = append(rest, a)
	}
	return dry, rest
}

// cmdAuth restores `urnet-tools auth [<auth-code>] [target]`. It delegates
// to the targeted provider binary's `auth` subcommand, streaming output and
// error to this process. The provider already prompts to overwrite an
// existing JWT unless -f is given (provider/main.go auth()), so user flags
// including the provider's own -f are passed through untouched rather than
// the tool forcing an overwrite.
func cmdAuth(args []string) error {
	if hasHelpFlag(args) {
		fmt.Fprint(os.Stderr, `urnet-tools auth: authenticate a provider

Usage: urnet-tools auth [<auth-code>] [target]

Authenticate the targeted provider against the URnetwork API. Omit the auth
code to type it at a hidden prompt. Pass -f to overwrite existing credentials
without a confirmation prompt.

Provider flags pass through (for example --api_url=...). Run 'providers' to
see each provider's --unit, --user, and --network.
`)
		return nil
	}
	dryRun, args := stripDryRunFlag(args)
	t, rest, err := parseTargetFlagsLenient(args)
	if err != nil {
		return err
	}
	p, err := selectTarget(Discover(), t)
	if err != nil {
		return err
	}
	// Audience trail without an extra prompt (auth is a consequential write).
	_, _ = confirmGate("authenticate "+providerLabel(p), p, true, dryRun)
	if dryRun {
		fmt.Printf("[dry-run] would delegate 'provider auth' on %s\n", providerLabel(p))
		return nil
	}
	return providerSubcommand(p, append([]string{"auth"}, rest...)...)
}

// cmdChooseNetwork restores `urnet-tools choose-network [target]` with either
// two positional URLs or --reset. It delegates to the provider binary's
// `choose_network` subcommand, which saves the API/connect URLs as the chosen
// network (or, with --reset, clears the saved network and reverts to the main
// network).
func cmdChooseNetwork(args []string) error {
	if hasHelpFlag(args) {
		fmt.Fprint(os.Stderr, `urnet-tools choose-network: set the network the provider connects to

Usage: urnet-tools choose-network <api_url> <connect_url> [target]
       urnet-tools choose-network main|beta [target]
       urnet-tools choose-network --reset [target]

Save an API URL (http/https) and connect URL (ws/wss) as the provider's chosen
network. Pass main or beta to select a built-in network preset without typing
URLs. Pass --reset to clear the saved network and revert to main. Delegates to
the provider binary and streams its output.
`)
		return nil
	}
	dryRun, args := stripDryRunFlag(args)
	t, rest, err := parseTargetFlagsLenient(args)
	if err != nil {
		return err
	}
	p, err := selectTarget(Discover(), t)
	if err != nil {
		return err
	}
	// Audience trail without an extra prompt (repointing the network is
	// consequential).
	_, _ = confirmGate("choose network "+providerLabel(p), p, true, dryRun)
	if dryRun {
		fmt.Printf("[dry-run] would delegate 'provider choose_network' on %s\n", providerLabel(p))
		return nil
	}
	return providerSubcommand(p, append([]string{"choose_network"}, rest...)...)
}

// cmdFastAuth restores `urnet-tools fast-auth on|off|status [target]`: it
// manages the ~/.urnetwork/fast_auth marker file that bypasses the provider's
// auth rate limiter. Existence of the marker is the on/off state (the
// provider treats any presence of the file as unlocked), matching the legacy
// shell do_fast_auth. Honours --dry-run and the confirm/force gate.
func cmdFastAuth(args []string, force, dryRun bool) error {
	// Parse the full arg list for target flags FIRST, then take the action
	// token from what remains. This matches cmdSet and means a target flag
	// placed before the action (e.g. `fast-auth --unit myunit on`) is handled
	// instead of the action silently dropping and the command erroring
	// misleadingly.
	t, rest, err := parseTargetFlags(args)
	if err != nil {
		return err
	}
	sub := ""
	if len(rest) > 0 {
		sub = rest[0]
		rest = rest[1:]
	}
	if len(rest) > 0 {
		return fmt.Errorf("fast-auth takes on|off|status only (got %v)", rest)
	}
	p, err := selectTarget(Discover(), t)
	if err != nil {
		return err
	}
	// Cross-user elevation for mutating forms (on/off); status is read-only
	// and needs no elevation.
	if (sub == "on" || sub == "off") && !dryRun {
		if elevated, err := maybeElevateForCrossUser("fast-auth", p, args, force, dryRun); elevated {
			return err
		}
	}
	if p.StateDir == "" {
		return fmt.Errorf("provider %s has no resolvable state dir", providerLabel(p))
	}
	switch sub {
	case "on", "off":
		// Mirrors the audit-trail + confirm convention used by report set/off and
		// the tune commands: even -f prints the target line to stderr; without
		// -f the operator must type an explicit yes.
		ok, err := confirmGate("fast-auth "+sub+" "+providerLabel(p), p, force, dryRun)
		if err != nil {
			return err
		}
		if !ok {
			return nil // dry-run or declined: confirmGate printed the audit line
		}
		return setFastAuthMarker(p, sub == "on", dryRun)
	case "", "status":
		val, _, found, _ := queryControlOverride(p, "fast_auth")
		if found && strings.EqualFold(val, "on") {
			fmt.Printf("fast-auth: on for %s (rate limiter bypassed)\n", providerLabel(p))
		} else {
			fmt.Printf("fast-auth: off for %s (rate limiter active) — use 'fast-auth on' to bypass\n", providerLabel(p))
		}
	default:
		// Unknown action is rejected, never silently treated as status: a typo
		// must not enable the bypass.
		return fmt.Errorf("fast-auth action must be on, off, or status (got %q)", sub)
	}
	return nil
}

// validateSetValue rejects values the provider would silently discard (it keeps
// the startup default for an unparseable/out-of-range value), so the command
// never reports an effect that provably cannot take place.
func validateSetValue(key, value string) error {
	switch key {
	case "proxy-url-refresh", "cleanup-interval":
		d, err := time.ParseDuration(value)
		if err != nil {
			return fmt.Errorf("%s: invalid duration %q (use e.g. 30s, 5m, 1h)", key, value)
		}
		min := 10 * time.Second
		if key == "cleanup-interval" {
			min = time.Minute
		}
		if d < min {
			return fmt.Errorf("%s: %s is below the minimum %s", key, value, min)
		}
	case "proxy-url-max":
		if n, err := strconv.Atoi(value); err != nil || n < 0 {
			return fmt.Errorf("%s: must be a non-negative integer (got %q)", key, value)
		}
	case "cleanup-scope":
		switch value {
		case "none", "url", "all":
		default:
			return fmt.Errorf("%s: must be none, url, or all (got %q)", key, value)
		}
	case "h3-datagram", "h3-datagram-send":
		switch value {
		case "on", "off":
		default:
			return fmt.Errorf("%s: must be on or off (got %q)", key, value)
		}
	case "platform-auth", "platform_auth":
		switch strings.ToLower(strings.TrimSpace(value)) {
		case "default", "on", "off":
		default:
			return fmt.Errorf("%s: must be default, on or off (got %q)", key, value)
		}
	case "tls-hello", "tls_hello":
		_, err := canonicalTlsHelloValue(value)
		return err
	case "h3":
		switch strings.ToLower(strings.TrimSpace(value)) {
		case "off", "direct", "on", "all", "auto", "0":
			return nil
		}
		// A count must be positive, matching the provider's parseH3Mode: zero
		// is the "0" alias for off handled above, and a stray zero spelling
		// such as "00" is not a count.
		if n, err := strconv.Atoi(strings.TrimSpace(value)); err == nil && n > 0 {
			return nil
		}
		return fmt.Errorf("h3: must be off, direct, a positive proxy count, or all (got %q)", value)
	}
	return nil
}

// setKeyFiles maps a user-facing `set` key to the filename the provider reads
// in its state dir. Mirrors the legacy _set_key_to_file table.
var setKeyFiles = map[string]string{
	"node-name":             "node_name",
	"proxy-url-max":         "proxy_url_max",
	"mem-shed":              "mem_shed",
	"metrics-proxy-series":  "metrics_proxy_series",
	"metrics-cache-seconds": "metrics_cache_seconds",
	"proxy-url-refresh":     "proxy_url_refresh",
	"cleanup-scope":         "proxy_dead_cleanup_scope",
	"cleanup-interval":      "proxy_dead_cleanup_interval",
	"fast-auth":             "fast_auth",
}

// setKeyHelps describes each key for `set help` / usage.
var setKeyHelps = []string{
	"  extender            on|off        enable or disable the extender role (default: on)",
	"  extender-udp443     on|off        QUIC carrier on UDP 443 (default: on)",
	"  extender-udp4053    on|off        DNS carrier on UDP 4053 (default: on)",
	"  identity-self-heal  on|off        register a new identity for a rejected slot (default: on)",
	"  extender-udp53      on|off        DNS carrier on UDP 53 (default: on, requires bind permission)",
	"  node-name           <string>      dashboard node name (default: hostname). The miner has no node label: it persists this value but never sends it, so it has no effect there",
	"  fast-auth           on|off        bypass the auth rate limiter",
	"  self-heal           on|off        enable proxy load gate and dead-proxy cleanup",
	"  proxy-url-max       <int>         max proxies from URL feeds (default: 500)",
	"  proxy-url-refresh   <duration>    URL proxy refresh interval (default: 1h, min: 10s)",
	"  cleanup-scope       none|url|all  dead proxy cleanup scope (default: url)",
	"  cleanup-interval    <duration>    dead proxy cleanup interval (default: 6h, min: 1m)",
	"  hot-restart         on|off        preserve client JWTs across restarts",
	"  oom-cap             on|off|shadow OOM-aware start cap: shadow logs what it would do (default), on enforces, off disables and forgets the standing cap",
	"  mem-shed            on|off|shadow memory shed: lowers the running-proxy cap when the heap and the host are both short of memory (default: shadow, logs what it would do). on enforces, off disables",
	"  metrics-proxy-series <int>|all   per-proxy metric series for the top earners only (default: 200). all exports every proxy",
	"  metrics-cache-seconds <seconds>  reuse one rendered /metrics scrape for this long (default: 15, 0 turns the cache off, max: 3600)",
	"  smart-dialer        on|off        prefer faster transports when DPI bypass is unneeded. Applies live: one background scheduler runs the probes",
	"  h3-datagram         on|off        offer QUIC DATAGRAM on H3 connections and receive small frames as datagrams (default: off, re-dials H3 to apply). The miner has no toggle: DATAGRAM stays on at the pinned connect default and neither a set nor a restart changes it",
	"  h3-datagram-send    on|off        send small frames as QUIC datagrams where the server accepted the offer (default: off, applies per message). The miner has no toggle: the send lane stays on at the pinned connect default",
	"  platform-auth       default|on|off  post-quantum check of the platform's own servers, beside the normal certificate check (default: default). default: check, count and warn, never refuse. on: refuse a connection that fails the check, which takes the miner offline while the check fails. off: no check. Custom api or connect urls are never checked. Live, no restart. on closes the connections that did not pass the check and dials them again (restart claim daemons so they follow); other values apply to new connections. sn status and proxy doctor also refuse under on, but do not see a value set only in the miner service environment. Clearing returns to URNETWORK_PLATFORM_AUTH",
	"  tls-hello           go|chrome     TLS ClientHello for new connections (default: chrome). off means go and on means chrome. Applies live",
	"  dns-backup          on|off        ask the backup DoH servers (AliDNS, DNSPod, Yandex, DNS4EU, AdGuard) when none of the default DoH servers responds (default: on). Never asked while a default server works. AliDNS, DNSPod and Yandex are asked only for names the provider itself needs; names the extender looks up for others use only DNS4EU and AdGuard as backups. Each server asked learns the names. Applies live and persists. One-shot commands read it when they start; claim-daemon reads it only when it starts",
	"  h3                  off|direct|N|all  which identities run H3: none, direct identity only, the N best proxies, or all (default: all). N must be a positive integer (on == direct, 0 == off, auto == all). N caps the proxy set only: the direct identity stays eligible without consuming one of the N, so h3=N runs N proxies plus the direct identity",
	"  p2p-source-binding  off|count|drop  handle a P2P frame whose source differs from the bound peer (default: drop, the pinned connect default). count delivers and counts it (needed for multihop P2P transit hops). drop discards before decode and breaks multihop P2P legs. off counts nothing and never drops by this rule. Live and persisted",
	"  p2p-forged-source-drop on|off     drop direct P2P frames naming the platform id or this client's own id before decode (default: on). off is the kill switch and does not change p2p-source-binding. Live and persisted",
	"  gomemlimit          <bytes>       Go runtime memory limit (e.g. 256MiB, 1GiB)",
	"  gogc                <int>|off|disabled  GC target percent (default: 100). off clears. disabled turns GC off entirely (unbounded heap)",
	"  log-level           quiet|normal  quiet hides per-request and per-contract log lines and writes a backend health summary every 5m; a backend warning shows at both levels; errors stay (default: normal, env URNETWORK_LOG_LEVEL)",
	"  profile             <profile>     tuning profile: auto, eco, lowmem, turbo-v4, turbo-v8",
	"  ramlogs             on|off        log to an in-memory buffer (needs restart)",
	"  metrics             on|off        enable the Prometheus /metrics endpoint",
	"  metrics-listen      auto|<ip:port>  /metrics listen address (default: auto). auto binds loopback and every Tailscale IPv4 (0.0.0.0 in a container). An explicit address is used as-is. off clears back to auto. Live: rebinds a running listener",
	"  baseline            on|off        record behavior and the lifetime billable counter into baseline.jsonl every 15m for 'urnet-tools baseline show|compare' (default: on)",
	"  pprof               on|off|<ip:port>  loopback pprof server for goroutine, heap, and thread profiles (default: on at 127.0.0.1:6060)",
	"  proxy-audit         on|off        grade proxies and park failing ones (default: off). Observe mode by default (logs verdicts only). Parks failing proxies only when hot-restart is also on",
}

// treatsOffAsClear reports whether `set <key> off` is turned into a generic
// clear (drop the override, revert to the startup default) rather than being
// sent to the provider as the value "off".
//
// platform_auth is sent as a value too: its default checks, so off must be
// saved as off.
//
// For most keys the two are the same intent and the clear path is a fine
// shortcut. The exceptions send "off" as a real value, because their off state
// is not their default: hot_restart and ramlogs keep a concrete off behaviour,
// proxy_self_heal and metrics would otherwise revert to a default that is not
// off, oom_cap would revert to the "shadow" default, which decides and logs but
// enforces nothing, so the documented kill switch would never turn the feature
// off, h3's default is "all", so the clear path would turn H3 back on for
// every identity instead of disabling it, and the p2p source controls default
// to drop and on, so a clear would restore the guard the operator just turned
// off.
func treatsOffAsClear(canonicalKey string) bool {
	switch canonicalKey {
	case "extender", "extender_tcp443", "extender_udp443", "extender_udp4053", "extender_udp53", "hot_restart", "ramlogs", "proxy_self_heal", "metrics", "oom_cap", "mem_shed", "baseline", "h3", "tls_hello", "platform_auth", "dns_backup", "pprof", "p2p_source_binding", "p2p_forged_source_drop", "identity_self_heal":
		return false
	}
	return true
}

func printSetHelp() {
	fmt.Fprint(os.Stderr, `urnet-tools set: runtime tuning overrides

Usage: urnet-tools set <key> [<value>|off] [target]

Manage runtime overrides through the provider control socket
(~/.urnetwork/provider.sock). Most changes apply live without a restart.
The profile and ramlogs keys require a restart. When the provider is stopped,
changes queue in pending_overrides.json for next start.

Set a value:  urnet-tools set <key> <value>
Show current: urnet-tools set <key>
Clear it:     urnet-tools set <key> off (for keys that use off to clear)
              For carrier and feature toggles, off is saved as a value.
              Where off is a value (platform-auth, tls-hello, h3, baseline, oom-cap, mem-shed, dns-backup), go
              back to the startup default with: urnet-tools unset <key>
List all:     urnet-tools set

Available keys:
`)
	for _, l := range setKeyHelps {
		fmt.Fprintln(os.Stderr, l)
	}
	fmt.Fprint(os.Stderr, `
node-name and ip-version are provider keys the miner accepts for compatibility
only: it persists them, but it publishes no node label and has no
control-driven IP-version setting, so neither a live set nor a restart changes
anything there.

Duration format: Go-style, e.g. 30s, 5m, 1h, 24h.
Byte format: Go-style, e.g. 256MiB, 1GiB, 500MB.
`)
}

// Control reply effect values (controlResponse.Effect). They mirror the
// provider's classification so the CLI can say what a write actually did
// instead of always printing "applied live".
const (
	controlEffectRestart = "restart"
	controlEffectNone    = "none"
)

// controlEffectNote is the parenthetical printed after a successful set or
// clear when the target classified the effect. An empty effect means an older
// build that did not classify: return "", and the caller keeps the historical
// wording plus the needs_restart warning.
func controlEffectNote(effect string) string {
	switch effect {
	case controlEffectNone:
		return "persisted; this build has no consumer for this key, so nothing changed and no restart will change that"
	case controlEffectRestart:
		return "persisted; it is read at startup, so it takes effect on the next start"
	}
	return ""
}

// cmdSet restores `urnet-tools set <key> [<value>|off] [target]`: it manages the
// provider's runtime overrides via its control socket, falling back to
// pending_overrides.json if the provider is not running.
func cmdSet(args []string, force, dryRun bool) error {
	t, rest, err := parseTargetFlags(args)
	if err != nil {
		return err
	}
	if len(rest) > 0 && rest[0] == "help" {
		printSetHelp()
		return nil
	}
	p, err := selectTarget(Discover(), t)
	if err != nil {
		return err
	}
	if p.Unit == "" {
		if systemdDiscoveryCutShort {
			return fmt.Errorf("provider %s has no owning unit (unit discovery ran out of budget)", providerLabel(p))
		}
	}
	// Cross-user elevation: an unprivileged caller targeting another user's
	// provider must re-exec under sudo BEFORE trying to write its state dir,
	// or the mutation fails with a raw permission error. Mirror the
	// status/logs/report pattern. Read-only forms (no key / key only) don't
	// elevate because they cannot mutate.
	needsElevation := len(rest) >= 2
	if needsElevation && !dryRun {
		if elevated, err := maybeElevateForCrossUser("set", p, args, force, dryRun); elevated {
			return err
		}
	}
	if p.StateDir == "" {
		return fmt.Errorf("provider %s has no resolvable state dir", providerLabel(p))
	}

	// No key: list every active override.
	if len(rest) == 0 {
		return formatSets(p, "")
	}
	key := rest[0]
	// key only: show current value.
	if len(rest) == 1 {
		canonicalKey, ok := canonicalControlKey(key)
		if !ok {
			return fmt.Errorf("unknown key %q (see 'urnet-tools set help')", key)
		}
		return formatSets(p, canonicalKey)
	}
	if len(rest) > 2 {
		return fmt.Errorf("set takes <key> [<value>|off] (got %v)", rest[1:])
	}
	if ck, _ := canonicalControlKey(key); ck == "connection_recovery" && strings.EqualFold(strings.TrimSpace(rest[1]), "on") {
		fmt.Fprintln(os.Stderr, "Note: connection-recovery lets sign-in and API requests use an extender relay when direct connections fail. A relay learns this machine's public address and that it contacts the platform (TLS still ends at the platform).")
	} else if ck == "connection_region" && strings.EqualFold(strings.TrimSpace(rest[1]), "off") {
		fmt.Fprintln(os.Stderr, "Note: turning connection-region off allows plain DNS again, so your network may see platform names you look up.")
	} else if ck == "connection_region" && strings.EqualFold(strings.TrimSpace(rest[1]), "ir") {
		fmt.Fprintln(os.Stderr, "Warning: In tests from Iran in December 2026, the built-in encrypted DNS servers did not answer. With this region set, the provider may not find URnetwork. Leave the region off unless you have an encrypted DNS server that works from Iran. To add one, use its IP address, for example: urnet-tools set dns-servers https://192.0.2.10/dns-query (put your server's address in place of 192.0.2.10; its certificate must cover that address). With the region off, the provider can fall back to plain DNS, which your network can read.")
	}
	// Gate before mutating the state dir, like the other single-target write
	// commands (audit line to stderr even under -f; explicit yes otherwise).
	ok, err := confirmGate(fmt.Sprintf("set %s on %s", key, providerLabel(p)), p, force, dryRun)
	if err != nil {
		return err
	}
	if !ok {
		return nil // dry-run or declined: confirmGate printed the audit line
	}
	return applySetOverride(p, key, rest[1], dryRun)
}

// cmdUnset clears a runtime override: `urnet-tools unset <key> [target]`.
//
// It exists because `set <key> off` cannot mean "go back to the startup
// default" for the keys where off is a real value: `tls-hello off` selects Go's
// own TLS hello, `h3 off` is H1 only, and so are baseline and oom-cap. `unset`
// drops the key instead, so the box follows its unit and the code default
// again. The provider applies the clear live over the control socket, or the
// command queues a clear for the next start when no provider is listening.
func cmdUnset(args []string, force, dryRun bool) error {
	t, rest, err := parseTargetFlags(args)
	if err != nil {
		return err
	}
	if len(rest) == 0 {
		return fmt.Errorf("unset requires a key: `urnet-tools unset <key>` (run 'set help' for the list)")
	}
	if len(rest) > 1 {
		return fmt.Errorf("unset takes one key and no value (got %v)", rest)
	}
	key := rest[0]
	canonicalKey, ok := canonicalControlKey(key)
	if !ok {
		return fmt.Errorf("unknown key %q (see 'urnet-tools set help')", key)
	}
	p, err := selectTarget(Discover(), t)
	if err != nil {
		return err
	}
	if p.StateDir == "" {
		return fmt.Errorf("provider %s has no resolvable state dir", providerLabel(p))
	}
	if !dryRun {
		if elevated, err := maybeElevateForCrossUser("unset", p, args, force, dryRun); elevated {
			return err
		}
	}
	ok, err = confirmGate(fmt.Sprintf("unset %s on %s", key, providerLabel(p)), p, force, dryRun)
	if err != nil {
		return err
	}
	if !ok {
		return nil // dry-run or declined: confirmGate printed the audit line
	}
	return applyUnsetOverride(p, key, canonicalKey, dryRun)
}

// applyUnsetOverride clears one key on a resolved provider, live over the
// control socket or queued when the provider is stopped.
func applyUnsetOverride(p Provider, key, canonicalKey string, dryRun bool) error {
	if canonicalKey == "fast_auth" {
		return setFastAuthMarker(p, false, dryRun)
	}
	if dryRun {
		fmt.Printf("[dry-run] would clear %s for %s and revert to the startup default\n", key, providerLabel(p))
		return nil
	}
	appliedLive, needsRestart, effect, err := applyControlOverrideEffect(p, "clear", canonicalKey, "", false)
	if err != nil {
		return err
	}
	if appliedLive {
		switch {
		case needsRestart:
			fmt.Printf("%s cleared for %s (persisted; takes effect at the next start)\n", key, providerLabel(p))
			fmt.Printf("  ⚠ %s requires a restart to take effect\n", key)
		default:
			// The provider's classification is the only thing that can say a
			// clear changed nothing (a key this build has no consumer for).
			// Discarding it made `unset node-name` report a live change.
			if note := controlEffectNote(effect); note != "" {
				fmt.Printf("%s cleared for %s (%s)\n", key, providerLabel(p), note)
				return nil
			}
			fmt.Printf("%s cleared for %s (applied live via control socket)\n", key, providerLabel(p))
		}
	} else {
		fmt.Printf("%s cleared for %s (%s)\n", key, providerLabel(p), queuedWriteNote(effect))
	}
	return nil
}

// applySetOverride writes, clears, or shows the runtime override for one key
// on a resolved provider. It talks to the provider's control socket if reachable,
// or queues the change in pending_overrides.json if the provider is down.
func applySetOverride(p Provider, key, value string, dryRun bool) error {
	canonicalKey, ok := canonicalControlKey(key)
	if !ok {
		return fmt.Errorf("unknown key %q (see 'urnet-tools set help')", key)
	}
	if p.StateDir == "" {
		return fmt.Errorf("provider %s has no resolvable state dir", providerLabel(p))
	}

	// fast-auth is existence-based, not value-based — manage via fast_auth helper
	if canonicalKey == "fast_auth" {
		switch value {
		case "on":
			return setFastAuthMarker(p, true, dryRun)
		case "off":
			return setFastAuthMarker(p, false, dryRun)
		default:
			// A typo must not silently enable the bypass.
			return fmt.Errorf("set fast-auth accepts 'on' or 'off' only (got %q); 'fast-auth <on|off|status>' queries status", value)
		}
	}

	// EqualFold, matching validateControlValue: an exact match let "OFF"
	// pass validation and reach the provider as a set rather than a clear.
	if strings.EqualFold(value, "off") && treatsOffAsClear(canonicalKey) {
		if dryRun {
			fmt.Printf("[dry-run] would clear %s for %s and revert to startup default\n", key, providerLabel(p))
			return nil
		}
		appliedLive, needsRestart, effect, err := applyControlOverrideEffect(p, "clear", canonicalKey, "", false)
		if err != nil {
			return err
		}
		if appliedLive {
			switch {
			case needsRestart:
				// The socket accepted the clear; the running process keeps its
				// current value. Saying "applied live" here would claim an effect
				// on the process that does not happen.
				fmt.Printf("%s cleared for %s (persisted; takes effect at the next start)\n", key, providerLabel(p))
				fmt.Printf("  ⚠ %s requires a restart to take effect\n", key)
			default:
				if note := controlEffectNote(effect); note != "" {
					fmt.Printf("%s cleared for %s (%s)\n", key, providerLabel(p), note)
					return nil
				}
				fmt.Printf("%s cleared for %s (applied live via control socket)\n", key, providerLabel(p))
			}
		} else {
			fmt.Printf("%s cleared for %s (%s)\n", key, providerLabel(p), queuedWriteNote(effect))
		}
		return nil
	}

	if err := validateControlValue(canonicalKey, value); err != nil {
		return err
	}

	if dryRun {
		fmt.Printf("[dry-run] would set %s=%s for %s\n", key, value, providerLabel(p))
		return nil
	}

	appliedLive, needsRestart, effect, err := applyControlOverrideEffect(p, "set", canonicalKey, value, false)
	if err != nil {
		return err
	}
	if appliedLive {
		switch {
		case needsRestart:
			// The same distinction as the clear path: accepted by the socket,
			// adopted at the next start, not by the running process.
			fmt.Printf("%s set to %s for %s (persisted; takes effect at the next start)\n", key, value, providerLabel(p))
			fmt.Printf("  ⚠ %s requires a restart to take effect\n", key)
		default:
			if note := controlEffectNote(effect); note != "" {
				fmt.Printf("%s set to %s for %s (%s)\n", key, value, providerLabel(p), note)
				return nil
			}
			fmt.Printf("%s set to %s for %s (applied live via control socket)\n", key, value, providerLabel(p))
		}
	} else {
		fmt.Printf("%s set to %s for %s (%s)\n", key, value, providerLabel(p), queuedWriteNote(effect))
	}
	return nil
}

// queuedWriteNote is the parenthetical for a write that was queued because the
// provider is stopped. The effect decides what may be promised: for a
// no-effect key the queue changes nothing, so saying "takes effect on next
// start" is false there and the note says so. An empty effect (an older
// provider) and the live/restart keys keep the historical wording, which a
// start does honour.
func queuedWriteNote(effect string) string {
	if effect == controlEffectNone {
		return "provider not running; queued in pending_overrides.json, but this build has no consumer for this key, so nothing changed and no restart will change that"
	}
	return "provider not running; queued in pending_overrides.json, takes effect on next start"
}

// setFastAuthMarker sets or clears the auth-rate-limiter bypass marker in the
// provider's control state, honouring --dry-run.
func setFastAuthMarker(p Provider, on bool, dryRun bool) error {
	if p.StateDir == "" {
		return fmt.Errorf("provider %s has no resolvable state dir", providerLabel(p))
	}
	if !on {
		if dryRun {
			fmt.Printf("[dry-run] would disable fast-auth for %s\n", providerLabel(p))
			return nil
		}
		appliedLive, _, err := applyControlOverride(p, "clear", "fast_auth", "", false)
		if err != nil {
			return err
		}
		if appliedLive {
			fmt.Printf("fast-auth: off for %s — auth rate limiter active (applied live via control socket)\n", providerLabel(p))
		} else {
			fmt.Printf("fast-auth: off for %s — auth rate limiter active (queued in pending_overrides.json)\n", providerLabel(p))
		}
		return nil
	}
	if dryRun {
		fmt.Printf("[dry-run] would enable fast-auth for %s\n", providerLabel(p))
		return nil
	}
	appliedLive, _, err := applyControlOverride(p, "set", "fast_auth", "on", false)
	if err != nil {
		return err
	}
	if appliedLive {
		fmt.Printf("fast-auth: on for %s — auth rate limiter bypassed (effective immediately via control socket)\n", providerLabel(p))
	} else {
		fmt.Printf("fast-auth: on for %s — auth rate limiter bypassed (queued in pending_overrides.json, takes effect on next start)\n", providerLabel(p))
	}
	return nil
}

// fastAuthDisplayValue renders the answer for fast-auth. A live socket or a
// stored value carries the setting itself: only "on" bypasses the limiter, and
// a stored "off" must not read as on. The legacy marker has no value to read;
// its existence is the state, so it answers "on".
func fastAuthDisplayValue(val, source string) string {
	if source == "legacy" {
		return "on"
	}
	return val
}

// formatSets prints active runtime overrides from the provider's control state.
// When want is non-empty it prints only that one setting's status; otherwise it
// lists every override in canonical key order.
func formatSets(p Provider, want string) error {
	if want != "" {
		canonicalKey, ok := canonicalControlKey(want)
		if !ok {
			return fmt.Errorf("unknown key %q (see 'urnet-tools set help')", want)
		}
		val, source, found, err := queryControlOverride(p, canonicalKey)
		if err != nil {
			return err
		}
		if found {
			if canonicalKey == "fast_auth" {
				// The answer is the value the provider holds, with its source:
				// a value queued for a stopped provider used to print exactly
				// like a live one, and a stored "off" used to read as on.
				if label := overrideSourceLabel(source); label != "" {
					fmt.Printf("fast-auth: %s for %s (%s)\n", fastAuthDisplayValue(val, source), providerLabel(p), label)
				} else {
					fmt.Printf("fast-auth: %s for %s\n", fastAuthDisplayValue(val, source), providerLabel(p))
				}
			} else if label := overrideSourceLabel(source); label != "" {
				fmt.Printf("%s: %s (%s)\n", want, val, label)
			} else {
				fmt.Printf("%s: %s\n", want, val)
			}
		} else {
			if canonicalKey == "fast_auth" {
				fmt.Printf("fast-auth: off for %s (not set)\n", providerLabel(p))
			} else {
				fmt.Printf("%s: not set for %s (using startup default)\n", want, providerLabel(p))
			}
		}
		return nil
	}

	fmt.Printf("Runtime overrides (%s/):\n", p.StateDir)
	found := 0
	orderedKeys := []struct {
		cliName      string
		canonicalKey string
	}{
		{"node-name", "node_name"},
		{"fast-auth", "fast_auth"},
		{"self-heal", "proxy_self_heal"},
		{"proxy-url-max", "proxy_url_max"},
		{"metrics-proxy-series", "metrics_proxy_series"},
		{"metrics-cache-seconds", "metrics_cache_seconds"},
		{"mem-shed", "mem_shed"},
		{"proxy-url-refresh", "proxy_url_refresh"},
		{"cleanup-scope", "proxy_dead_cleanup_scope"},
		{"cleanup-interval", "proxy_dead_cleanup_interval"},
		{"hot-restart", "hot_restart"},
		{"gomemlimit", "gomemlimit"},
		{"gogc", "gogc"},
		{"profile", "profile"},
		{"ramlogs", "ramlogs"},
		{"metrics", "metrics"},
		{"metrics-listen", "metrics_listen"},
		{"oom-cap", "oom_cap"},
		{"smart-dialer", "smart_dialer"},
		{"h3", "h3"},
		{"tls-hello", "tls_hello"},
		{"platform-auth", "platform_auth"},
		{"dns-backup", "dns_backup"},
		{"connection-region", "connection_region"},
		{"connection-recovery", "connection_recovery"},
		{"p2p-source-binding", "p2p_source_binding"},
		{"p2p-forged-source-drop", "p2p_forged_source_drop"},
		{"h3-datagram", "h3_datagram"},
		{"h3-datagram-send", "h3_datagram_send"},
		{"baseline", "baseline"},
		{"proxy-audit", "proxy_audit"},
		{"pprof", "pprof"},
		{"log-level", "log_level"},
	}

	for _, item := range orderedKeys {
		val, source, isFound, err := queryControlOverride(p, item.canonicalKey)
		if err != nil {
			// Not "no overrides": a socket that refused or timed out has told
			// us nothing about the list.
			return err
		}
		if !isFound {
			continue
		}
		found++
		label := overrideSourceLabel(source)
		if item.canonicalKey == "fast_auth" {
			if label != "" {
				fmt.Printf("  %-32s %s (%s)\n", item.cliName, fastAuthDisplayValue(val, source), label)
			} else {
				fmt.Printf("  %-32s %s\n", item.cliName, fastAuthDisplayValue(val, source))
			}
		} else if label != "" {
			fmt.Printf("  %-32s %s (%s)\n", item.cliName, val, label)
		} else {
			fmt.Printf("  %-32s %s\n", item.cliName, val)
		}
	}
	if found == 0 {
		fmt.Println("No runtime overrides set (all using startup defaults).")
	}
	return nil
}
