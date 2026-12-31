# Next release (December 2026)

**Status:** Not tagged. The tag and build number are set when the owner cuts the release.

**Previous release:** [v2026.12.23-1132313400-sn](https://github.com/full-bars/sn/releases/tag/v2026.12.23-1132313400-sn).

This release adds a private extender mode, WebRTC and extender carrier switches, and a `proxy doctor` command that explains missing proxies. It adds an opt-in quiet log level and a backup DNS switch. It makes the miner recover from rejected client identities without a restart. It also hardens the installers, the updater and diagnostics.

**Legend:** `[redeploy]` needs the new provider, tool, or image. `[installer]` needs the updated installer script. `[no redeploy]` is CI, tests, or documentation only.

## Operator actions (needs-fleet-deploy)

- **All providers:** `[redeploy]` Update to get the fixes in this release.
- **Extender operators:** `[redeploy]` The WebRTC carrier is on by default. Set `URNETWORK_EXTENDER_WEBRTC=off` to turn it off. Restart the provider after a change.
- **Private extender operators:** `[redeploy]` Run `urnet-tools extender secrets set` to admit only clients with a shared secret. Restart the provider after a change.
- **Top 200 operators:** `[redeploy]` A chosen provider now signs a Top 200 claim with its own client key. It is on by default. Use `--no-fleet-auto-sign` or `URNETWORK_FLEET_AUTO_SIGN=0` to turn it off. The fleet hotkey is never on the host.
- **No settings or config migrations are required.**

## What changed

### Extender

- **WebRTC extender carrier, on by default.** `[redeploy]` The extender can be reached by hole punching, so a host with no public inbound address can serve. `/metrics` exports `urnet_extender_carrier_listening{carrier}`.
- **Carrier switches.** `[redeploy]` `urnet-tools set extender-tcp443` is new. `URNETWORK_EXTENDER_TCP443`, `_UDP443`, `_UDP4053` and `_UDP53` set the startup values. A saved setting beats the variable. `extender-udp443`, `extender-udp4053` and `extender-udp53` now change what the extender binds.
- **Private extenders.** `[redeploy]` A private extender admits only clients that hold a shared secret. It skips public activation, public discovery, gossip, the feed service and the WebRTC answerer. Nothing is posted and the host is not listed. An invalid or unreadable secret source stops the start.
- **Direct slot points at a private extender.** `urnet-tools extender private set <IP>` sets the address and the shared secret. Restart the provider to apply it.
- **Carrier loss and recovery in the log.** At most one `[extender]` line each 5 minutes counts the losses and recoveries of each carrier. A window with no change writes nothing.
- **Failed attestation probes are summarized.** At most one line each 5 minutes counts them by cause.
- **`extender status` shows each port from its own bind result,** with the reason for a failure, or `requested, unverified`.
- **A lost DNS port is reported on its own.**

### Proxies

- **`urnet-tools proxy doctor` is new.** It reads the state files and says why proxies are missing. It gives one verdict line and one action line. It tells a problem on the host from a reason the platform gives, a proxy still being measured, and a proxy with nothing wrong. `--dry-run` asks the platform nothing. `--json` adds a `warnings` list and the held-proxy results. Exit code 0 means no warnings, 2 means warnings and 1 means the state could not be read.
- **`proxy doctor` tests held proxies.** It tests a held proxy through the proxy itself. It checks the TCP connect, the SOCKS5 handshake and auth, DNS, and three small HTTP GETs. Up to 20 held proxies are all tested. More are sampled. `--test-all` tests every one. `--dry-run` skips the tests.
- **`proxy doctor` asks the platform only in a terminal.** It asks about proxies with zero billable bytes, at most 100 requests in 5 minutes. It saves the answers for 6 hours in `proxy_doctor_platform.json`, with no tokens and no client ids.
- **Held clients show their cause.** `urnet-tools status`, `top` and the health log count the causes: network checks, reliability and unknown.
- **Proxy counts come from the running provider.** `proxy summary`, `proxy activity` and the `status` panels show its counts. Without a running provider, they say so.
- **Proxy state says why a proxy is not running.** `proxy.state` carries `last_launch_error` and `last_launch_at`.
- **Proxy health has clearer states.** A logged in proxy with no connection for 65 minutes shows as dead, or offline if it had been up. "recovered" and "lost" count changes of connection, not first connections.
- **A refused proxy entry is logged once.**
- **A damaged proxy list is kept.** The provider warns while the file stays damaged.
- **IPv6 traffic per proxy is saved.** `proxy_traffic.state` keeps the `IPV6 BILLABLE` and `IPV6 TOTAL` columns across restarts. Older traffic counts as IPv4.
- **Client IPv6 dials are counted.** `[ipv6][client]` and `urnet_client_ipv6_*` count dials that worked, failed or connected where the old rule refused them.
- **A removed proxy drains first.** It keeps serving its clients until they leave, then stops.
- **A changed identity at an address replaces the old proxy** in the same reload.

### Client identity and login

- **A rejected client identity ends only its slot.** The slot heals on its own. Replacements are spaced about 5 seconds apart per account. After a platform refusal, the hold starts at 5 minutes and grows to 1 hour.
- **Replacement progress.** The log says how many identities were rejected, replaced and remain.
- **A saved client login survives doubt.** A removed login only goes when the platform confirms the client is gone.
- **A create that gets no answer keeps a guard file.** Before a create request, the miner writes `<credential>.registration.allocation`. The next start does not create a second client while the file exists, and logs `client_allocation_unresolved`. Check the network's client list. Then delete the file if no client was created. A clear refusal removes the file.
- **Top 200 auto-signing.** The chosen provider checks the fleet binding and the wallet check before it signs. `provider fleet leave` returns the device to the pool.
- **Sign-in outcomes are counted.** `urnet_auth_outcomes_total` reports successes, rejections, rate limits and other errors.

### Logs and status

- **Quiet log level (opt-in).** `urnet-tools set log-level quiet`, or `URNETWORK_LOG_LEVEL=quiet`, hides the successful per-request and per-contract lines. A `[health][backend]` summary replaces them every 5 minutes. Errors and state changes stay. The default is `normal`.
- **Plain notes on known log lines.** The first time a known error appears, its line ends with a short note in parentheses. A `[notes]` line counts them every 10 minutes.
- **Encryption counts.** `urnet-tools status` and the `N` popup of `top` show post-quantum, classical and TLS-only peers, now and all time. `/metrics` adds `urnet_peers_tls_only`. The `[lifetime]` line adds `tls-only=<n>`.
- **The `[profit]` line adds `billable_today`, `peak_rx` and `peak_tx`.** A `[traffic] velocity` line shows a rate change of more than three times.
- **Retention telemetry has its own log.** `proxy_retention.log` holds it, so `proxy_health.log` stays short.
- **Vitals and diagnostics.** The miner records memory, open files, load and goroutines every 10 seconds for 24 hours. `/metrics` exports `urnet_vitals_*`. `urnet-tools diag` is light by default. `--profile` adds the heap and CPU capture. `--share` writes a redacted archive. A provider that does not answer still yields logs and host facts.
- **Diagnostic text is redacted more.** Quoted secrets, authorization headers in any scheme, long proxy passwords and the server's public address are removed from share archives.
- **Log lines are plainer.** The `events.log` entries have one newline each. Client-limit closes are counted in `events.log`.

### Settings and commands

- **Backup DNS switch.** `urnet-tools set dns-backup on|off` turns the backup DNS servers on or off. The default is on. It applies live and is kept across restarts. One-shot commands read it when they start. `claim-daemon` reads it only at its start, so restart it after a change.
- **Held state in `top`.** The heat map draws only the proxies that status counts. A large pool shows live proxies first.
- **`top` menus.** Click a row to step it forward. The left arrow steps it back. A click outside closes the menu.
- **Blend dashboard style.** `top` keeps `split` as the default. Use `--style blend`, `style = blend` in `top.conf`, or `V` to switch.
- **Capability scan view.** The scan fills the terminal. `Esc` returns early without stopping the scan.
- **`urnet-tools unset h3` on a direct-only node** gives `on`, the same as a restart.

### Installers, updates and hot swap

- **Updates never go back a version.** `urnet-tools update` and `self-update` leave an older latest release in place. `--tag` still goes back.
- **Signed releases.** `urnet-tools` checks the release signature with the built-in public keys. The release check compares SHA256SUMS with the release assets.
- **Failed updates roll back.** A failed update on Linux, FreeBSD, OpenBSD or Windows puts the previous file back. A macOS update replaces the provider with a rename.
- **`provider` on the path.** The OpenBSD installer links `provider` in `/usr/local/bin`. The FreeBSD installer links `provider` to `urnetwork` inside its install path. Each leaves a real `provider` file alone.
- **The port 443 question sets up the system service on Linux.** A failed setup keeps the provider running.
- **Hot swap checks the handoff.** `urnet-tools` confirms the takeover from the control socket reply before it reports success. A hot swap exits non-zero when systemd is not told the new main process.
- **Windows autostart.** The task has no time limit, does not stop on battery and restarts after a failure.
- **macOS and FreeBSD updates restart the service.** They no longer use a zero downtime hot swap.

## Known limits

- The macOS, FreeBSD, OpenBSD and Windows installer changes were tested on Linux only.
- The memory and speed figures in this release come from local tests, not from a live miner.
