# Fork Changes (full-bars/sn)

`full-bars/sn` is a fork of `urfoundation/sn`, the UR Subnet (Bittensor SN25) code. Its provider uses HTTP/3 (QUIC) and works with IPv4 and IPv6.

This document tracks all modifications made to the upstream `sn` (connect v2026) codebase in this fork. Use this as a reference when rebasing to newer upstream versions.

> [!NOTE]
> Entries are history: each records what shipped when it did. The `provider/` and `cmd/provider/` paths named in the Files lists are gone. The program is now `cli/miner` (library `miner/`). Check any path or command against the tree before you use it.

**Fork Based On**: urfoundation/sn (connect v2026: H3/QUIC transport + IPv6 dual-stack)
**Repository**: github.com/full-bars/sn
**Binary Versioning**: `v<YYYY.M.D>-<build>-sn` for current fork releases; earlier releases used `-meso`.
**Latest published release**: v2026.12.23-1132313400-sn (see [releases/v2026.12.23-1132313400-sn.md](releases/v2026.12.23-1132313400-sn.md))

---

## Platform post-quantum server check (2026-12-31)

- Connections to the platform's api and connect hosts under `bringyour.com` and `ur.network` ask for a proof signed by a server key that the pinned ML-DSA-87 roots certified, bound to the TLS exporter (the code is in the pinned connect library). It is added beside the WebPKI check.
- The provider setting `platform_auth` is `default` (log only), `on` (refuse) or `off` (`miner/platform_auth.go`). `default` stays log only even when a later release string enables refusal in the library.
- Keep the protocol format and the golden vectors compatible in a sync. The key-history and extender-directory signature checks are not in the pinned library.

---

## Connection region, relay recovery and request retries (2026-12-31)

- `connection_region` (`cn`, `ir`, `kz`, `ru`, off by default) looks up the platform's names over DoH only, with no plain DNS fallback (`miner/connection_region.go`). An unreadable value never reads as off.
- `connection_recovery` (off by default) lets sign-in and API requests use an extender relay when the direct connection fails (`miner/connection_recovery.go`). Platform transports, proxy slots and the extender activation never use it.
- Every retry of an API request reads its own copy of the body, and a DoH lookup leaves the cache lifetime when it ends.

---

## Root runs its own copy of urnet-tools (2026-12-31)

- `/usr/local/bin/urnet-tools`, `urtop` and `urlogs` are launchers. Root runs `/usr/local/libexec/urnetwork/urnet-tools`, and the account runs the copy in its install directory (`internal/urnettools/root_tool_unix.go`).
- A root update writes the account's files with the account's rights. See `docs/root-safety.md`.

---

## Every byte the extender moves is counted (2026-12-31)

- `extender/extender_byte_count.go` in the connect fork counts bytes per service and carrier while they move, on client connections and on the connections the extender opens itself (`outbound`), in `ProcessServiceByteCounts()` for the process. The relay and carrier counters keep their meaning. Keep the two apart in a sync.
- A tcp connection starts as `other` and moves to its service when the header is read. On the udp carriers the socket is counted, a stream gives its payload to its service, and the rest is `other`. The socket wrapper must keep the batch read and out-of-band methods, or quic-go bypasses the count.
- `ConnectSettings.ConnWrapper` (`net.go` in connect) wraps every connection the settings dial. sn does not yet set it on the gossip node, so gossip dials are not counted here; sdk would have to pass it through the node settings.
- `miner/extender_service_bytes.go` exports `urnet_extender_service_bytes_total` and `urnet_extender_all_bytes_total`, logs a summary every 15 minutes, and feeds the control reading. `extender_bytes_tally.json` keeps the lifetime figures in `services`.
- No billable figure is derived from these bytes. The network credits contracts, which the extender cannot see.

---

## Client IPv6 counts, Top 200 auto-signing and vitals (2026-12-30)

- The provider counts client IPv6 dials through proxies as `ok`, `failed` and `rescued`. `rescued` counts dials that connected where the older per-proxy rule would have refused them. The counts show in `/metrics` as `urnet_client_ipv6_*` and in the important log as `[ipv6][client]`.
- A chosen provider signs a Top 200 claim with its own client key, after it checks the fleet binding and the wallet pin. The fleet hotkey is never on the host. `--no-fleet-auto-sign` or `URNETWORK_FLEET_AUTO_SIGN=0` turns it off. `provider fleet leave` returns the device to the pool.
- The miner records memory, open files, load and goroutines every 10 seconds for 24 hours. They appear in the `urnet-tools diag` bundle and in `/metrics` as `urnet_vitals_*`.

## Proxy doctor held-proxy tests (2026-12-30)

- `urnet-tools proxy doctor` tests held proxies (held by a cap or by the client limit) through the proxy itself: TCP connect, SOCKS5 handshake and auth, DNS through the proxy, and three small HTTP GETs with timing, about 3 KB per tested proxy. 20 or fewer held proxies are all tested; more are sampled at random across sources (10 percent, at least 20 and at most 50), and `--test-all` tests every held proxy. The report says which step failed and how many were tested (new files `internal/urnettools/proxy_doctor_probe.go` and `proxy_doctor_probe_test.go`).

## `urnet-tools top` fixes (2026-12-29)

- The proxy grid draws only the proxies that status counts (`proxyRunMembers` in `miner/proxy_members.go`). Keep the grid and the counts on one rule.
- A shared heat map tile shows live proxies first. `dropped` wins when it is at least as common as `up`, and `dead` shows only when every member is dead (`proxyTileTally` in `internal/urnettools/top_heatmap_tile.go`). Keep this rule in a sync.
- Cut lines in the Extender box show in full on hover, the box scrolls, and the Bytes page shows the full extender status (`top_extender_view.go`).
- Status, `top` and metrics are ready for WebRTC extender traffic. The counters come from connect and need a pin that has them.

---

## Extender carrier switches, private extenders and encryption counts (2026-12-29)

**Purpose**: Let an operator turn each extender carrier on or off, keep an extender for clients with a shared secret, and see how peers are protected.

**Files changed**: `miner/extender_private.go`, `miner/extender_toggle.go`, `miner/provider_close_launch.go`, `internal/urnettools/extender_secrets.go`, `internal/urnettools/top_encryption.go`, and the connect and sdk pins.

**Behavior**:
- The WebRTC carrier is on by default. `URNETWORK_EXTENDER_WEBRTC=off` turns it off.
- The carrier switches apply in the running role.
- Secrets are enforced by the extender server. A private extender skips public activation, public discovery and gossip, the feed service and the WebRTC answerer; the miner passes the sdk `ProvideExtenderPrivate` setting. Restart the provider after changing `extender secrets` or `extender private`.

**How to Identify in New Upstream**: search for `extender_tcp443`, `SetProvidedExtenderSecrets`, `ProvideExtenderWebRtc`.

---

## Recovery of removed clients (2026-12-27)

- A running slot recovers a client removed on the platform without a restart (`miner/identity_recovery.go`). It renews the same ID first, asks twice before it replaces a saved login, and paces replacements across restarts.
- `identity-self-heal off` disables replacement. Keep any doubt on the side of the saved login in a sync.

---

## Quiet log level and backend health summary (2026-12-28)

**Purpose**: Cut the log volume of a large proxy pool without losing the facts that the per-request lines carried. The `[health][backend]` warnings and the summary cover the hidden lines.

**Files changed**: `miner/run.go`, `miner/provider_bringup.go`, `miner/proxy_manager.go`, `miner/control_socket.go`, `miner/control_state.go`, `internal/urnettools/control_client.go`, `internal/urnettools/restore_delegate.go`, `docs/Configuration.md`, `docs/Log-Message-Reference.md`, `docs/Troubleshooting.md`, `CHANGELOG.md`. **Files added**: `miner/log_level.go`, `miner/backend_slots.go`, `miner/log_level_test.go`.

**Behavior**:
- `urnet-tools set log-level quiet` or `URNETWORK_LOG_LEVEL=quiet` sets the connect quiet level live. The connect pin must carry that change.
- The backend health tracker records one outcome per API request by slot index. A slot is failing after 3 errors with no success between them over 5 minutes or more.
- A failing line and a recovery line show at both levels. At `normal` they coalesce to at most one of each every 5 minutes.
- The summary every 5 minutes is `quiet` only. Byte totals come from the bandwidth registry per slot, contract totals from connect.

**How to Identify in New Upstream**: search for `log_level`, `runBackendHealthLog`, `proxyBackendStates`.

## Retention telemetry log split (2026-12-28)

**Purpose**: Keep retention telemetry from filling `proxy_health.log` once the miner emits it.

**Files changed**: `miner/proxy_manager_health_log.go`, `CHANGELOG.md`. **Files added**: `miner/retention_log_split_test.go`.

**Behavior**:
- The retention writer appends `RETAIN` rows to `proxy_retention.log`, rotated at 20 MB to `.1`. `proxy_health.log` keeps only proxy health transitions.
- The pinned connect has no `SendBufferSettings.RetentionEventCallback`, so the miner emits no retention rows yet. `proxy_retention.log` is ready for that wiring.

**How to Identify in New Upstream**: search for `proxyRetentionLogPath` and `proxy_retention.log`.

## Secure DNS backup servers and the dns-backup switch (2026-12-25)

**Purpose**: Let an operator turn off the backup DoH servers the pinned connect asks when no default server responds.

**Files changed**: `miner/control_socket.go`, `miner/control_state.go`, `miner/run.go`, `miner/dns_settings.go` (new), `miner/dns_settings_control_test.go` (new), `internal/urnettools/control_client.go`, `internal/urnettools/restore_delegate.go`, `internal/urnettools/dns_backup_keys_test.go` (new), `docs/Configuration.md`, `docs/urnet-tools-go.md`, `docs/Log-Message-Reference.md`, `CHANGELOG.md`.

**Behavior**:
- The pinned connect asks backup DoH servers when the default servers do not respond. They are on by default.
- `urnet-tools set dns-backup off|on` applies live through the control socket and persists across restarts.
- The persisted value is replayed at provider startup before the first lookup, and one-shot commands read it when they start. The setting is per operator state directory under `--all-operators`. `off` is a stored value; `urnet-tools unset dns-backup` restores the on default.
- `claim-daemon` reads the setting only when it starts. A request already sent still finishes, and an answer already cached is used for up to a minute.
- `urnet-tools sn-status` and `urnet-tools proxy doctor` honor the saved or queued setting.
- A change made during a hot swap is reloaded and applied by the successor at takeover.

**How to Identify in New Upstream**: search for `dns_backup` in `miner/`.

---

## Linux system service (2026-12-15)

- The Linux installer can set up a system service that runs as the user and binds TCP 443 with `CAP_NET_BIND_SERVICE` (`scripts/Provider_Install_Linux.sh`, `--system`). Root path units let that user control and update it without `sudo`.

---

## Records of removed proxies are released (2026-12-23)

**Purpose**: Stop the growth of per-proxy records in pools that are fed from URL lists.

**Files changed**: `miner/health_heartbeat.go`, `miner/proxy_manager.go`. **Files added**: `miner/proxy_identity_prune.go`.

**Behavior**:
- The history prune drops the source tag and the H3 launch record of each proxy that left the pool and whose slot has exited.
- A cycle that cannot read the desired proxy set keeps these records.

**How to Identify in New Upstream**: search for `pruneProxyLaunchRecords`.

---

## Provider ports, cryptographic checks, runtime 601, pins, and installer preflight

**Purpose**: Integrate the December provider ports (urtop blend style, linked maps, probe coverage, staged IPv6 UDP probing, HotSwap takeover proof), upstream SN cryptographic and runtime 601 fixes, updated connect/sdk/server pins, and installer temporary-space preflight with selective extraction.

**Files changed**: `go.mod`, `go.sum`, `crv4/runtime_profile.go`, `crv4/runtime_transaction_version.go`, `crv4/tlock.go`, `crv4/runtime601_metadata_test.go`, `crv4/testdata/runtime601-metadata.scale.gz.base64`, `validator/production_runtime_successor601_test.go`, `protocol/binding.go`, `protocol/validator_*.go`, `demand/solana/tx.go`, `ss58/ss58.go`, `miner/sn_wallet.go`, `scripts/Provider_Install_*.sh`, `scripts/Provider_Install_Win32.ps1`.

**Behavior**:
- **Finney runtime 601.** `crv4` admits Finney runtime 601 beside 509 and 600 at `SubnetInfoRuntimeApi` version 5 and transaction version 3, backed by the runtime 601 metadata fixture and validator successor test.
- **Cryptographic validation and legacy wallet challenge.** `protocol` and `demand/solana` route Ed25519 verification through `protocol.VerifyEd25519` to reject small-order and non-canonical signer keys; `crv4.Decrypt` enforces a 48-byte round signature; `ss58` decode enforces canonical two-byte prefixes (lead bytes 64..127, prefix >= 64); legacy wallet set and challenge print attach the network JWT before requesting a connect-purpose challenge.
- **Dependency pins.** Connect (and its SCTP fork) moves from `535704e37ba2` to `a3a9e67fc72d`, sdk from `eb9a9b6d0088` to `04cbeb9bd4e3`, and server from `8f1159f8444f` to `df3784a56`. All pins sit on the fork mains. Connect adds control-sync ack retry/tests, negative encryption idle-timeout and retired-session handling, provider SMTP per-owner limits and alternate submission ports, CFAA exemption subtraction, nonblocking NAT send shard, send idle retirement by class, bounded close reports, low-memory tier caps, API per-host connection caps, cached DoH lists and reserved named-server slots, platform clock measurement, single Linux/Android interface dump, configurable security stats cap, dial-time carrier budget claims, a forward sequence count cap with idle reclaim, and the B5/vouch probe gate fixes. The server pin adds `ww.dev` h3dns decoding beside `ur.xyz`, and sizes server message pools with exported dropped-return metrics.
- **Installer preflight and selective extraction.** The Linux, macOS, FreeBSD, OpenBSD, and Windows installers check temporary space for only the host binaries before stopping the service and extract only the host's files from the release archive.
- **macOS CI.** Required macOS jobs in `portable-core.yml` and `unix-lifecycle.yml` run on `macos-15-intel`, with `macos-arm-optional.yml` providing non-gating arm64 coverage.

---

## `provider` command on PATH on Linux, macOS, and Windows

**Purpose**: Docs and release tarballs call the binary `provider`, while installer setups exposed only `urnetwork` on PATH.

**Files changed**: `scripts/Provider_Install_Linux.sh`, `scripts/Provider_Install_Mac.sh`, `scripts/Provider_Install_Win32.ps1`, `scripts/Provider_Uninstall_Win32.ps1`, `internal/urnettools/tool_path_unix.go`, `scripts/test_provider_link_mac.sh`, `scripts/test_provider_install.sh`, `scripts/test_uninstall_windows_guard.py`.

**Behavior**: The Linux, macOS, and Windows installers expose `provider` on PATH alongside `urnetwork` (a symlink on Linux and macOS, a `provider.cmd` shim on Windows) without replacing any existing real `provider` file, and uninstall removes only links or shims owned by the install. FreeBSD and OpenBSD remain pending in `sn`.

---

## Top pages, transport diagnostics and readable graphs

**Purpose**: An operator could not see which carrier carried the traffic or why it failed, and burst traffic flattened the overview graphs. `urnet-tools top` gains pages and a per-kind transport block from the miner, and the graphs draw a mirrored cube-root trace.

**Files changed**: `miner/live_transports.go`, `miner/control_report.go`, `miner/control_report_miner.go`, `internal/urnettools/top_pages.go`, `internal/urnettools/top_page_transports.go`, `internal/urnettools/top_transport_details.go`, `internal/urnettools/top_transport_history.go`, `internal/urnettools/transport_shares.go`, `internal/urnettools/top_page_bytes.go`, `internal/urnettools/top_page_remote.go`, `internal/urnettools/top_page_direction.go`, `internal/urnettools/top_page_family.go`, `internal/urnettools/top_remote_graph.go`, `internal/tui/graph_trace.go`, `internal/urnettools/logo.go`, `internal/urnettools/top_logo.go`, `internal/urnettools/top_clipboard.go`.

**Behavior**:
- **Pages.** The strip lists `[1 Overview] [2 Lanes] [3 Gauges] [4 Traffic] [5 Billable] [6 Total] [7 Transports] [8 IPv4 / IPv6] [9 Bytes] [0 Host]`. `]` and `[`, `PageDown` and `PageUp`, a number key by strip position, or a strip click switches pages. `p` hides the strip, `b` opens Bytes, `r` folds the Traffic chart into page 1 when the graph band has thirteen rows to spare, and `s` splits the family page. A page stays out of the strip until the provider reports its block. Lanes always shows. Remote is now Traffic and System is now Host; the page ids stay.
- **Lanes and Gauges pages and the `cpu_window` request.** `internal/urnettools/top_page_flow*.go` and `top_page_panel.go` draw the two pages. The provider answers the control request `cpu_window` from `miner/cpuwindow`, a Go profiler window of about five seconds reused for 15 seconds. The pages show `Unavailable on this provider` when the request is unknown.
- **Host page.** Page 0 shows Linux host CPU and memory (total, used, available, cached, free, buffers, swap) next to the miner's own CPU and RSS trends. The miner reads `/proc/stat` and `/proc/meminfo` through its one-second cache into the optional `resources.host` block.
- **Transport diagnostics.** The control `traffic` reply carries a per-kind block from `live_transports.go`: H1, H1+, H3, DNS and DNS pump byte and frame counters, live connection counts, upgrade attempts and failures, last error, oldest session, next retry, and H3 datagram drops, each as reported. H1 splits into `h1_websocket` and `h1_plus` and is always present. H1+ carries no `next_retry_ms`, because both H1 carriers share one dial retry loop. H1 connection counts and upgrade outcomes sum across slots, upgrade totals keep their value when a slot stops, oldest session and next retry take the earliest time across slots, and a retry already due is left out. A reply with no `transports` block clears the stored readings, so the page shows `no transport data yet` again.
- **Handshake block.** The snapshot `sessions.handshake` block carries process-wide handshake stages and TLS curves while a provider device runs. The sdk pin exposes the diagnostics accessor the miner reads, retires the post-quantum session manager after its client stops so late outcomes fold in once, and keeps first counts on re-registration.
- **Graphs.** Throughput graphs draw as a mirrored cube-root trace with a peak marker, and the axis holds while the peak stays high. `w` and `W` step fixed scales of 10s, 1m, 5m and 15m, saved as `graph.window`. A young window grows from the right with a collecting caption. The live zoom is `z` and `Z`.
- **Effective H3 mode.** The snapshot carries `h3_mode` with the setting in force, persisted key and environment defaults included. The Now title names it when it is not `direct`, and the Transports caption names it when reported.
- **Logo, copy, lingering, resets.** A splash, a watermark on empty pages, and an About window on `A` draw the logo. `--no-logo`, `URNET_NO_LOGO=1`, and `ui.logo = off` turn it off. `c` copies through a local tool, OSC 52, or the state-dir copy file. The lingering banner and its `L` fix are in the top guide. Menu reset rows send `reset_lifetime_traffic` and `reset_unique_clients` after an uppercase `R`.

---

## Memory shed, per-proxy series limit and scrape cache

**Purpose**: A host under memory pressure had no automatic cap source of its own, and a large proxy pool exported tens of thousands of per-proxy metric lines at every scrape.

**Files changed**: `miner/mem_shed.go`, `miner/metrics_proxy_series.go`, `miner/metrics_cache.go`, `miner/metrics_provider.go`, `miner/metrics_traffic.go`, `miner/control_live_value.go`, `miner/control_socket.go`, `miner/control_state.go`, `miner/pressure_monitor.go`, `internal/urnettools/control_client.go`, `internal/urnettools/restore_delegate.go`, `docs/Configuration.md`, `docs/Monitoring.md`.

**Behavior**:
- **Memory shed.** `mem_shed` watches live heap and host memory pressure and lowers a running-proxy cap in steps, never below 50 proxies and never more than 30 percent of the starting pool in a day. `shadow` is the default and only logs `[proxy][memshed]` lines. `on` binds through the same cap path as the OOM and thrash caps. `off` disables the shed as a stored value. Setting or clearing the key triggers a proxy reload. Entering `on` discards the shadow virtual cap. The shed pauses only during a recent thrash escalation, not for the whole thrash cap hold.
- **Series limit.** By default the top 200 proxies by decayed billable bytes get per-proxy series. Membership is sticky, so more proxies than the limit can have series, totals count every proxy, and zero client and session-age gauges are left out. `urnet-tools set metrics-proxy-series <count|all>` changes the limit, and 0 clears the members at once. The zero-earner gauge counts proxies with no billable bytes in the last 24 hours.
- **Scrape cache.** One rendered scrape is reused for 15 seconds and concurrent scrapes wait for it. `urnet-tools set metrics-cache-seconds <0-3600>` changes the time, and 0 turns the cache off and clears the stored body, so re-enabling does not serve the older render again.
- **Keys persist.** The three keys are accepted by the control socket, read the loaded control state before the in-process overrides, and appear in `set` help.

---

## Operator actions feed in top Events

**Purpose**: Events in `urnet-tools top` came from snapshot diffs, so a trim, a setting change, or a shutdown request the node logged never appeared in the panel.

**Files changed**: `miner/operator_feed.go`, `miner/control_socket.go`, `miner/control_state.go`, `miner/control_report.go`, `miner/control_report_miner.go`, `internal/urnettools/snapshot.go`, `internal/urnettools/top_model.go`.

**Behavior**:
- **Feed.** The miner keeps the newest 64 operator actions in memory, and a snapshot carries the newest 20. Top shows each entry once. A restarted provider starts its numbering again.
- **Secrets stay out.** A setting value appears only when it is a short plain token. A refused change whose value is not a short token stores the fixed reason `the value was refused` in the feed, while the caller still gets the full error.
- **Save before publish.** A control `set` saves a candidate envelope first and publishes the value to live readers only after the write succeeds, so a failed save never acts as live.
- **Provider switch.** Switching providers in top resets the action watermark, so switching back does not skip recent actions.

---

## Pins, toolchain and small fixes since the Dec 11 tag

**Purpose**: Track the final connect and sdk pins and the Go move for the next tag, plus the small fixes that landed with them.

**Files changed**: `go.mod`, `go.sum`, `scripts/mainnet-release-build/sources.go`, `evmrpc/runtime_read.go`, `evmrpc/runtime_transport.go`, `miner/run.go`, `miner/cli_front.go`, `miner/cli_owner_unix.go`, `miner/cli_owner_windows.go`, `miner/cli_owner_other.go`, `miner/proxy_udp_check.go`, `miner/proxy_manager_trim.go`, `miner/metrics_persist.go`.

**Behavior**:
- **Pins.** Connect moves from `81e5cf8b596c` at the Dec 11 tag to `deaf708a12a7`, and sdk from `ff97b1a1bd57` to `e55ae743a9bb`. Both pins sit on the fork mains. The connect pin drops a UDP or ICMP packet at once when the flow the send opened itself closes before handoff, retires a flow whose open fails, stops a send window at its floor where the other queues' floors take the whole pool, and returns a nil-pointer error and a not-sent marker from a keyed API call unchanged with the idempotency key kept.
- **Toolchain.** The build is Go 1.27.5 in `go.mod`, the Dockerfile builder, and the workflows.
- **State folder hint.** A startup refusal for a state folder another user owns, or other users can change, names the folder and prints the fix command on stderr. The command is a mode change for a folder the provider user owns and an ownership change for one another user owns. The miner command line prints the same ownership command in that case.
- **Runtime reads.** A chain websocket close under a runtime read now wakes the orphaned waiter, so the read ends with the close error and retries instead of waiting out the attempt time.
- **Trim capability score.** The UDP point needs a completed check fresh within the UDP TTL. The IPv6 point reads the v6 pin ledger verdict for the identity, not the display-only entry field.
- **Saved counters.** Unsaved bytes of a retired proxy stay in the exported totals until the next save, consumed pending entries are dropped, an older build does not overwrite a store a newer build wrote, a catch-up with no state directory returns without an error, and the final lock wait is bounded by elapsed time against the 250 ms wait.

---

## urtop heatmap dot motion and onset flashes

**Purpose**: Static heatmap cells made it hard to spot which proxies were actively carrying traffic or just woke up. Busy up cells now breathe with throughput and flash briefly on traffic onset, with a menu setting to tune or disable motion.

**Files changed**: `internal/urnettools/top_heatmap_motion.go` (new), `internal/urnettools/top_heatmap.go`, `internal/urnettools/top_heatmap_aurora.go`, `internal/urnettools/top_heatmap_locality.go`, `internal/urnettools/top_heatmap_blocks.go`, `internal/urnettools/top_heatmap_timeline.go`, `internal/urnettools/top_heatmap_sonar.go`, `internal/urnettools/top_menu.go`, `internal/urnettools/top_settings.go`, `internal/urnettools/top_model.go`, `internal/urnettools/top_view.go`, `internal/urnettools/top_run.go`.

**Tests changed**: `internal/urnettools/top_heatmap_motion_test.go` (new), `internal/urnettools/top_heatmap_sonar_test.go` (new), `internal/urnettools/top_glow_test.go`, `internal/urnettools/top_heatmap_test.go`, `internal/urnettools/top_scan_test.go`, `internal/urnettools/top_test.go`, and the menu, sonar, scan and motion goldens under `internal/urnettools/testdata/`.

**Behavior**:
- **Breathing pulse.** In `pulse` mode (default), busy up cells breathe in brightness. Higher buckets pulse faster and deeper, while each proxy keeps its own phase. Idle and non-up cells stay still. Grouped or packed cells use the group's highest bucket and its first member's phase.
- **Onset flash and strobe guard.** An up proxy flashes white for 350 ms when it goes from idle to active or jumps by at least three buckets, subject to a two-second per-proxy cooldown. If more than a quarter of visible up cells would flash in one frame, all flashes are skipped for that frame.
- **Settings and themes.** The `m` menu adds `Dot motion` (`proxy.motion` in `top.conf`: `off`, `flash`, `pulse`, default `pulse`). `off` produces byte-identical rendering. `mono` and `ASCII` use bold and dim for breathing and reverse video for flashes. `Sonar` draws a rotating radar sweep with afterglow. While a capability scan runs, the panel draws the Sonar scan view with `scanning <done>/<total>` progress in place of the chosen style, and the chosen style returns when the scan ends.
- **Shared redraw ticker.** One 150 ms ticker in `top_run.go` serves both Sonar and heatmap motion. It stops when neither Sonar nor active motion needs a redraw.

**How to Identify in New Upstream**: Search for `proxyMotionLevel`, `applyProxyMotionStyle`, `wantMotionTick` and `proxy.motion`.

---

## Control socket retries the bind and rebinds a dead socket

**Purpose**: A restart can start the new provider while the old process still holds the control socket. The new provider logged one failure and ran with no control socket until its next restart. A socket file with nothing listening on it also stayed in place. The provider now binds the socket again on its own.

**Files changed**: `miner/control_socket.go`, `miner/hotswap.go`.

**Tests changed**: `miner/control_socket_rebind_test.go` (new), `miner/control_socket_test.go`.

**Behavior**:
- **Startup wait.** At start, a live holder of the socket is retried every second. Any other bind error still stops the start.
- **Retry after start.** A running provider retries every bind error every second. It logs the first failure, then one line about every 60 attempts.
- **Check every 30 seconds.** A bound socket is dialed every 30 seconds. If it does not answer, or its file is gone, the provider binds again.
- **Queue merge on a later bind.** A bind after start merges the override queue before socket changes are accepted, the same order as the startup bind. Commands sent while no socket answered apply at that point.
- **Other sockets stay.** An unbound provider never removes the socket file of the holder. Closing a listener after a rebind does not unlink a socket that another process bound at the same path.
- **Stale files are still removed.** A file with nothing listening on it is removed at bind, as before.
- **Same serving path.** Each new listener runs under the same supervised accept loop as the first one.

---

## urtop Now panel with rate and bytes blocks

**Purpose**: The Now panel listed billable, total and moved figures as separate rows. An operator had to read several lines to compare a rate with a total. The panel now groups the rates under one block and the byte totals under another.

**Files changed**: `internal/urnettools/top_view.go`, `internal/urnettools/top_model.go`, `internal/urnettools/snapshot.go`.

**Tests changed**: `internal/urnettools/top_now_layout_test.go` (new), `internal/urnettools/top_now_family_test.go`, and the screen goldens under `internal/urnettools/testdata/`.

**Behavior**:
- **RATE block.** `billable` and `total` show the current rate under `now`. The one and five minute averages sit beside them under `1m` and `5m`. A narrow panel drops `5m` first, then `1m`. The `now` column always stays.
- **BYTES block.** `session` shows the billable and moved bytes of the current provider process. `lifetime` shows the saved totals. A missing figure shows `-`. The `lifetime` column appears whenever the provider reports traffic. `moved` counts every byte on the provider's sockets, including traffic forwarded for other peers and control traffic, so it is larger than billable. When the lifetime store recorded an exact start, the snapshot reply carries it as `traffic.lifetime_traffic_since` and `urnet-tools status` prints `lifetime totals since <date>` beside the lifetime figures on its `moved` row.
- **Family line.** When the provider reports the IPv4 and IPv6 split and the panel is tall enough, a `family` line shows each family's share of the billable rate. The line is the first row to go on a short panel.

---

## Clear message when the provider runs but its control socket does not answer

**Purpose**: When the control socket did not answer, `urnet-tools` printed the raw dial error, such as a missing socket file or a refused connection. A stopped provider and a running provider with a dead socket looked the same. The command now says which one it is.

**Files changed**: `internal/urnettools/control_client.go`, `internal/urnettools/snapshot.go`, `internal/urnettools/control_peer_verify.go`.

**Tests changed**: `internal/urnettools/control_socket_hint_test.go` (new).

**Behavior**:
- **Running, socket silent.** The message is "provider is running, but its control socket <path> does not answer. Restart the provider to rebind it". A same-user provider counts as running when its state directory is the socket's directory, or when it reports no state directory. The provider also binds the socket again within about 30 seconds, so a wait can be enough.
- **Not running.** The message is "provider is not running (control socket <path> unavailable)".
- **Where it shows.** `urnet-tools status` prints the running-case message under its normal output. Other commands return it as their error.
- **Windows network-down counts as unavailable.** A dial that answers Winsock 10050 (`WSAENETDOWN`) takes the same unavailable path as a missing socket, in the settings queue fallback and in `diag`, and a classified hint error stays unavailable on the second check.
- **Other errors keep their text.** A permission error or a timeout is returned unchanged.

---

## Chain runtime 499

**Purpose**: Admit subtensor runtime 499 (Finney from block 9,679,903 on 2026-12-08) and publish its reviewed mainnet fleet authority document, so fleet commands and the validator's production successor path cross the upgrade without a stop.

**Files changed**: `crv4/runtime_transaction_version.go` (new), `crv4/runtime_profile.go`, `crv4/runtime_succession.go`, `crv4/validator_producer_runtime.go`, `crv4/validator_stake_runtime.go`, `crv4/source_commitment.go`, `crv4/source_runtime_capability.go`, `mainnet/fleet-runtime-authority/runtime-499.json` (new), `mainnet/fleet-runtime-authority/README.md`, `miner/FLEET-MAINNET-RUNTIME.md`, `docs/Bittensor-Head-Tier.md`.

**Tests changed**: `crv4/runtime499_repro_test.go` (new, with `crv4/testdata/runtime499-metadata.scale.gz.base64`), `validator/production_runtime_successor499_test.go` (new), `miner/fleet_runtime_499_test.go` (new).

**Behavior**:
- **Admission**: `node-subtensor/499/2/1` is admitted at `SubnetInfoRuntimeApi` version 4, next to 498/2/1. Runtime 499 keeps every API at runtime 498's version and appends one call, one event, one error and one storage item, so the consumed interfaces and the 13 signed extensions are unchanged.
- **Transaction version 2**: a raised transaction version is admitted only as one of the reviewed identities 494, 495, 497, 498 and 499. The production successor policy accepts a successor at a raised version when its anchor is at version 1, and every other raised version stays refused.
- **Fleet authority**: `mainnet/fleet-runtime-authority/runtime-499.json` is the owner-approved document, SHA-256 `21ee32adcdbcd8a4ecca649cab9152183dd7ef184eeecae8ab0cca84d769cbb7`. The fleet mainnet path selects the chain's runtime from the document alone, so this one file is what makes fleet reads and writes work on runtime 499.

**Parity**: `urnetwork-3.23-fix`, `meso-miner` and `urf-meso-miner` need no admission change. They carry no `crv4` of their own: their fleet code calls the pinned `github.com/urfoundation/sn/crv4`, whose mainnet selection takes the runtime from the authority document, and none of them ships a `mainnet/fleet-runtime-authority/` directory. Each got the same document-path test against its own fixture and names the 499 document and digest in its docs.

---

## Queued control changes are applied once

**Purpose**: A change made while the provider is stopped must be applied one time, across a crash, a restart, a hot swap and a concurrent socket write.

**Files changed**: `miner/control_claim_plan.go` (new), `miner/control_state.go`, `miner/control_socket.go`, `miner/startup_env_seed.go`, `internal/urnettools/pending_overrides_rejected.go` (new), `internal/urnettools/provider_state_read.go` (new), `internal/urnettools/restore_delegate.go`.

**Behavior**:
- **Claim and receipt**: the queue file is renamed to `pending_overrides.claimed.<seq>.<id>` before anything is applied. The values and a receipt for that file are saved in one write.
- **Order**: a socket change drains the queue first. At most 8 claimed files can wait for an apply.
- **Refusals**: a refused op is kept in `pending_overrides.rejected.json`, and `urnet-tools status` shows it.
- **Tool**: `urnet-tools get` shows queued and stored values while the provider is stopped, and `urnet-tools unset <key>` clears a key.
- **Limit**: the guarantee covers a process crash and does not cover a power loss.

---

## TLS ClientHello setting

**Purpose**: Let an operator switch to Go's TLS hello when a network device mishandles Chrome's.

**Files changed**: `miner/tls_hello.go` (new), `miner/control_socket.go`, `miner/metrics_provider.go`, `internal/urnettools/cli.go`.

**Behavior**: `urnet-tools set tls-hello go|chrome` applies to new connect TCP dials. `URNETWORK_TLS_HELLO` is the default source. The Chrome profile and the trust anchors retry come with the connect pin.

---

## Head tier status, claim timing and wallet consent

**Purpose**: Answer "am I in the head tier", "when can I claim" and "which wallet is paid" in plain words, and make an offline signature verify.

**Files changed**: `miner/head_status.go` (new), `miner/head_status_defaults.go` (new), `miner/sn_wait.go` (new), `miner/sn.go`, `miner/sn_status.go`, `miner/sn_wallet.go`, `miner/hotkey_wallet_cmd.go`, `miner/cli_setup.go`, `miner/cli_front.go`, `walletsign/payee.go` (new), `internal/urnettools/sn_status.go`.

**Behavior**:
- **`provider head-status`** reads chain state and gives one next step. It reports newer bindings before it recommends publishing. It rejects an endpoint environment value that names no endpoint when the corresponding flag is absent.
- **Claim timing**: `provider claim` and `provider sn-status` estimate the date at 12 seconds a block.
- **Coldkey**: `sn-status` takes it from the wallet consent and names the source.
- **Consent signing**: the message is shown as it is signed, and `--message-file` reads it from the saved file.
- **Usage errors**: they name the missing flags.

---

## Registration, ledger reads and package-managed installs

**Purpose**: Stop a refused fleet from asking in a tight loop, and never replace a binary that a package manager owns.

**Files changed**: `miner/provider_registration.go`, `miner/provider_diagnostics.go`, `clientauth/registration.go`, `clientauth/fresh_registration.go`, `miner/onchain/v2_get.go` (new), `miner/onchain/v2.go`, `miner/onchain/v2_claim.go`, `miner/cli_package_manager.go` (new), `miner/cli_update.go`.

**Behavior**:
- **Backoff**: a retryable registration failure waits from half a second up to five minutes and honors a longer `Retry-After`. A client-limit refusal has no wait and tells the operator to remove a client and restart.
- **Client limit**: it is reported as `client_limit_refused`. A provider install falls back once to the provide-intent mint, and an unanswered fallback blocks a second client.
- **Ledger**: `snclaim v2` retries a refusal that asks for it and names a pool the ledger cannot read.
- **Packages**: `provider update` prints the package manager's command.

---

## Proxy slot UDP check runs from slot start, with an optimistic window

**Purpose**: A proxy slot's UDP verdict used to be produced by the flow that needed it, inside the NAT's UDP buffer mutex, and a relay that died after the verdict kept failing every flow for up to 30 minutes. The slot now checks from slot start, carries flows optimistically until the first answer, and opens the circuit the moment a check or an association fails.

**Files changed**: `miner/proxy_slot_udp.go` (new), `miner/socks5_udp.go`, `miner/proxy_udp_check.go`, `miner/proxy_udp_egress.go`, `miner/h3_packet_conn.go`, `miner/run.go`, `miner/provider_diagnostics.go`, `miner/provider_lifecycle.go`.

**Tests changed**: `miner/proxy_slot_udp_test.go` (new), `miner/proxy_slot_udp_demotion_test.go` (new), `miner/proxy_udp_egress_test.go`, `miner/proxy_udp_egress_wiring_test.go`, `miner/proxy_udp_exit_path_test.go`, `miner/h3_packet_conn_test.go`.

**Behavior** (owner decisions, 2026-12-09):
- **Quick first probe, jittered.** The first check starts at slot start, spread by up to five seconds, so a fleet of hundreds does not probe at one instant. The checks stay bounded by the store's own concurrency limit.
- **Optimistic window.** Until the first answer the slot carries flows, each association bounded at three seconds, up to four unproven flows per proxy. Past the cap a flow is refused at once. Each unproven flow holds a TCP connection on the proxy, which is what the cap bounds.
- **Circuit open and close.** A failed check, or an association that fails to set up or drops, makes the slot TCP only at once and closes every association of the slot. Nothing falls back to a socket on this host.
- The slot reports an association failure as it opens the circuit, probes the proxy again if a failure arrived while the first check waited, and starts TCP-only if a fresh rejection is still in effect during a recheck.
- **No permanent refusal.** Transient failures wait 10 seconds doubling to 30 minutes; a refusal that names the command or its address type (SOCKS5 reply 0x07 or 0x08) waits 30 minutes doubling to three hours. Both carry jitter. A restart, or a proxy settings change that relaunches the slot, starts the schedule again.
- **Seams.** The slot manager is both the PacketConnFactory the identity's QUIC and connect's packet endpoint use, and the PacketDial the exit nat's datagram dials take. The direct slot gets neither.
- **Reporting.** `[proxy][udp] slot=proxy:<host>:<port> udp goes through the proxy` and `... tcp only, no udp: <cause> (the proxy is checked again in <wait>)`, plus the `proxy_udp_enabled` and `proxy_udp_tcp_only` diagnostics records.

**Parity**: the same mechanism is ported to `urnetwork-3.23-fix`, `meso-miner` and `urfoundation/meso-miner`, adapted to their `provider/main.go` slot construction.

---

## urnet-docker exec target and help corrections

**Purpose**: Make `urnet-docker exec` honor a container name and correct help statements that the code did not match.

**Files changed**: `internal/urnettools/autopilot.go`, `internal/urnettools/baseline.go`, `internal/urnettools/cli_docker.go`, `internal/urnettools/cmd_direct.go`, `internal/urnettools/cobra.go`, `internal/urnettools/cobra_docker.go`, `internal/urnettools/config.go`, `internal/urnettools/enforcement.go`, `internal/urnettools/extender_cmd.go`, `internal/urnettools/proxy.go`, `internal/urnettools/restore_delegate.go`, `internal/urnettools/session_cmds.go`, `internal/urnettools/usage_cmd.go`, `internal/urnettools/wallet.go`.

**Tests changed**: `internal/urnettools/docker_top_test.go`, `internal/urnettools/help_menu_sync_test.go`, `internal/urnettools/help_menu_test.go`.

**Behavior**:
- **Exec target**: a bare container name selects that container. A name that matches no container is an error. A name combined with `--pid` is an error. Everything after `--` goes to the container unchanged.
- **Help corrections**: `auth` prompts for the code when it is omitted. `set <key> off` can also clear a key. `baseline compare` takes marks or timestamp prefixes and ignores them when there is no upgrade in the record. A saved `direct on` or `direct off` takes precedence over `DISABLE_DIRECT_IP`. `completion` is in the root menu. `get --help` shows its own help.
- **Miner commands in the help**: the proxy help and the root menu list `proxy summary`, `proxy activity` and `proxy exclude` as the miner implements them, and the root menu lists `install-service`.

---

## Lifetime counters in the provider store

**Purpose**: Keep all-time traffic and client counts across a restart, a reboot, an update and a hot swap, in the single bbolt store the provider already owns, without a second file that can fall out of step.

**Files added**: `miner/lifetime_clients.go`, `miner/lifetime_clients_test.go`, `miner/lifetime_journal.go`, `miner/lifetime_journal_test.go`, `miner/lifetime_drain_durability_test.go`.

**Files changed**: `miner/lifetime_metrics.go`, `miner/state_store.go`, `miner/hotswap.go`, `miner/metrics_persist.go`, `miner/control_socket.go`, `miner/control_report.go`, `miner/control_report_miner.go`, `miner/run.go`, `miner/slot_join.go`, `miner/provider_billing.go`, `miner/contract_metrics.go`, `CHANGELOG.md`, `docs/Configuration.md`, `docs/Monitoring.md`, `docs/Log-Message-Reference.md`, `docs/HotSwap.md`, `docs/urnet-tools-go.md`, `releases/next-2026-12.md`.

**Behavior**:
- **Store move**: Billed and moved totals live in the `state` bucket of `provider_state.db` under `lifetime_metrics`. A legacy `lifetime_metrics.json` is read once when bbolt holds no record, imported, and left on disk. A store written before the moved total existed starts that total at zero.
- **Unique clients**: Client IDs stay in memory and are dropped 24 hours after their last observation. The store keeps a count, its start date, a reset generation and bounded replay markers, and flushes at most every 10 seconds. A client counts again when it returns after 24 hours or after a restart, and the `1h` and `24h` figures start empty after a restart. A `lifetime_clients` bucket of an earlier build is counted once and deleted, with its client handoff files.
- **Handoff**: After the successor takes the store, the draining parent publishes `lifetime-delta-<id>.json` and `lifetime-clients-delta-<id>.json` files that the successor replays once and deletes. The parent is retained until its slots fold their final counters and the handoff is safe.
- **Reset**: `reset_lifetime_traffic` zeroes billed and moved totals and advances the traffic generation; operational counters stay. `reset_unique_clients` starts the client count again and advances the reset generation. Both require the value `RESET`.
- **Report**: The `snapshot` control reply carries `unique_clients` and `traffic.lifetime_total_bytes`. The `urnet_lifetime_*` metrics read the same store.

---

## Control connection family fallback

**Purpose**: Make an IPv4 or IPv6 demotion follow real path evidence, so a failed name lookup or a name only one family can serve does not keep a family demoted for hours.

**Files changed**: `go.mod`, `go.sum` (the `connect` and `sdk` pins).

**Behavior**: A DNS timeout no longer counts as a path failure, and Windows unreachable errors count as they do on POSIX. A demotion is not extended by dials that began before it. A name that only the demoted family resolves clears the demotion and redials without narrowing. The backoff starts at 5 minutes and doubles to 6 hours.

---

## Security hardening in the connect pin

**Purpose**: Bound per-peer resource usage, tighten DNS carrier parsing, reject forged legacy contract MACs after the cutover date, exclude eight additional reserved IPv6 ranges, enforce required post-quantum sessions, and guard provider-local destinations in the pinned `connect` library.

**Files changed**: `go.mod`, `go.sum`, `miner/provider_observed.go`, `miner/provider_observed_test.go`, `miner/run.go`, `scripts/mainnet-release-build/sources.go`, `scripts/mainnet-release-build/sources_test.go`, `scripts/source-graph/source_graph_test.go` (updating the `connect` and `sdk` pins and publishing `URNETWORK_PUBLIC_IP`).

**Behavior**:
- **Contract MAC cutover**: `VerifyStoredContract` rejects the legacy `HMAC(key, "")` tag form once `NetworkEventTimeChangeHmac` (`2026-09-01`) has passed. Current contract signatures are unaffected.
- **DNS carrier bounds**: Request and response sections are bounded (up to 2 questions and 16 answers for carrier traffic, a 16-question parse ceiling for ordinary DNS). Fragment sizes are capped, section counts are checked before parser allocation, ordinary multi-question queries still reach the other-DNS handler, malformed inputs return an error instead of stalling the worker, and the pump header label must decode to the full 18 bytes.
- **IPv6 range subtraction**: `security/main.go` subtracts eight more reserved IPv6 ranges (`100:0:0:1::/64`, `2001::/32`, `2001:2::/48`, `2001:10::/28`, `3ffe::/16`, `3fff::/20`, `5f00::/16`, `fec0::/10`) from the blocklist feed so feed entries that overlap them no longer cover them.
- **Peer caps with a memory rule**: Each peer handshake inbox is bounded at 512 KiB. `MaxSessionCount` and `MaxPeerSequenceCount` default to 1 slot per MiB of effective RAM (from cgroup v2, cgroup v1, or host total), with a floor of 4096 (also used when RAM is unreadable) and a ceiling of 32768. Control sources never count and bypass these limits, live peers that retry are not refused at the limit, retiring workers count until exit, and refused peers release their queue budget. Because the session layer defaults to `EncryptionModeOff`, `MaxSessionCount` applies only when it is enabled (refusing new peers in Opportunistic and Required mode with no plaintext fallback), while `MaxPeerSequenceCount` and the 512 KiB handshake bound apply in every mode.
- **Required post-quantum sessions**: A session in `EncryptionModeRequired` allows TLS 1.3 with a post-quantum key exchange only. The config it presents refuses a TLS 1.2 ceiling or a `GetConfigForClient` callback, and the completed handshake is checked again for version and group. A provider advertises post-quantum support only when its server config can deliver it, and a required client turns the companion reply off for its own session.
- **Provider-local destinations**: The provider role refuses destinations that are the host's own public IPv4 interface addresses (each address alone, plus its interface subnet when that subnet is `/28` or narrower), the `/56` around each public IPv6 interface address (never narrower than its `/64`, a wider interface prefix kept as reported down to `/48`), the platform-observed public addresses and `URNETWORK_PUBLIC_IP` (an IPv4 one as itself, an IPv6 one as its `/56`), or the service anycast addresses. A refusal is a drop and is not reported as abuse. Before the first interface read succeeds the guard allows every other public destination, logs one warning and then one recovery line. The packet check runs first and the NAT rechecks the numeric destination at the socket. The extender role judges its forward dials with the same rule. `miner/provider_observed.go` publishes `URNETWORK_PUBLIC_IP` at startup. These widths are narrower than upstream's rule and are a temporary choice while the long term design is undecided; an upstream sync must not take the wider rule back.
- **Blocklist data set**: The CFAA and blocker tables move to the upstream 2026-12-01 data set. The blocker's signed-update reader is present but has no compiled key, so nothing is fetched or read in this build.

---

## Proxy capability scan

**Purpose**: Let an operator refresh UDP relay and IPv6 capability across the full proxy pool in one bounded command instead of waiting for the slow background path.

**Files added**: `miner/proxy_capability_scan.go`, `miner/proxy_capability_scan_test.go`, `miner/proxy_udp_sweep.go`, `miner/proxy_udp_persist.go`, `internal/urnettools/proxy_scan_test.go`, `internal/urnettools/top_scan_test.go`.

**Files changed**: `miner/proxy_udp_check.go`, `miner/proxy_v6_pin_controller.go`, `miner/control_socket.go`, `miner/control_report.go`, `miner/control_report_miner.go`, `internal/urnettools/proxy.go`, `internal/urnettools/cobra.go`, `internal/urnettools/snapshot.go`, `internal/urnettools/snapshot_render.go`, `internal/urnettools/top_model.go`, `internal/urnettools/top_menu.go`, `internal/urnettools/top_view.go`, four top goldens, `docs/Configuration.md`, `docs/Monitoring.md` and `CHANGELOG.md`.

**Behavior**: A non-persisted `proxy_scan` control command starts a forced-due UDP pass with an isolated sixteen-slot pool, pressure pause, adaptive deadline and six-hour ceiling. IPv6 runs through `v6PinController.forceProbe`, which uses the existing ledger, verdict, apply and signal path. A partial UDP scan resumes from its persisted start stamp. Top shows a scan view during the scan and restores the chosen heatmap afterward. Sonar uses a rotating radar with afterglow.

---

## Gossip stream memory refusals

`third_party/go-yamux` contains a patched yamux v5.1.0 module. A refused incoming stream memory reservation resets that stream while the session stays open.

## Current extender setup

The host setup command lives in `internal/urnettools/`; the provider is built from `cli/miner/` and `miner/`. Setup previews platform and firewall actions before confirmation, checks for plan drift and preserves existing file capabilities when adding Linux bind privilege. On Linux, setup also offers a sysctl route (`net.ipv4.ip_unprivileged_port_start=443` in a drop-in) as an alternative to the file capability. It keeps a prior drop-in as `.pre-urnetwork`, reads persistence in systemd order and binds a sudo re-run to the provider it inspected. Status reports the active route, and the updater skips the capability check while the route is active. Notes: [releases/v2026.11.9-1094091330-sn.md](releases/v2026.11.9-1094091330-sn.md). FreeBSD setup is untested this release and prints manual commands only. UDP 53 is optional and user-managed. See [Extender](docs/Extender.md).

## Release v2026.11.20-1103642930-sn

Proxy credential redaction in output, metrics and the control socket. UDP port 53 and live carrier settings for the extender, with per-carrier relayed traffic. The `top` dashboard gains proxy cells, a proxy address popup, themes, event filtering and longer history windows. The hotswap releases the provider key lock for the new process. A refused gossip stream no longer closes its yamux session. Notes: [releases/v2026.11.20-1103642930-sn.md](releases/v2026.11.20-1103642930-sn.md).

## Porting Status

This fork is a fresh repo forked from `urfoundation/sn`, with the fork feature set carried over from the mature `full-bars/urnetwork-3.23-fix` fork. All ported modules were adapted to the v2026 connect API (H3/QUIC, IPv6-first, `go mod` manifest system).

**Notable v2026 API differences handled during porting**:
- `golang.org/x/net/context` is a deprecated alias; use `context` from the stdlib
- `syscall.Umask` split into platform-specific files (`umask_unix.go` / `umask_windows.go`) for Windows cross-compile
- `NewPlatformTransport` (with custom settings) replaces `NewPlatformTransportWithDefaults` so UDP bandwidth federation can be injected
- Connect v2026 ships no `internal/` directory; `internal/urnettools` (urnet-tools CLI) is fork-owned

---

## 1. Proxy Health Tracking & Management

**Files**: `provider/proxy_health.go`, `provider/proxy_health_log.go`, `provider/proxy_warmth.go`, `provider/proxy_slow_retry.go`

**Changes**:
- `RegisterProxy` / `UnregisterProxy` implemented locally (not in connect library) with generation guards
- Generation-guarded `UnregisterProxySafe` in all production goroutines; a stale deferred unregister can no longer nuke a freshly registered entry with the same address
- `RecordProxyAuthFailure` (local `proxy_health.go`) tracks per-proxy auth failure counters
- `classifyProxyHealth` helper ensures consistent dead/degraded/up thresholds across `ProxyHealthSnapshot`, `ProxyHealthByAddress`, and heartbeat paths
- `globalProxySlowRetryState` uses `atomic.Pointer` for thread safety

**Status**: ✅ Shipped

---

## 2. Proxy Hot-Reload, URL Sources & Probing

**Files**: `provider/proxy_reload.go`, `provider/proxy_url.go`, `provider/proxy_url_source.go`, `provider/proxy_probe.go`, `provider/proxy_table_probe.go`, `provider/probe_targets.go`

**Changes**:
- Hot-reload engine via `.reload` trigger files; stable monotonic `proxy[N]` slot IDs (`proxy_id.go`)
- URL proxy sources: `--proxy_url` / `PROXY_URL`, interval refresh, `--proxy_url_max` cap, `--proxy_dead_cleanup_scope=url|all|none`
- `urnet-tools proxy add-source` / `remove-source` runtime source management (atomic add + immediate fetch)
- Dual-stage SOCKS5 probe (greeting + CONNECT to the API endpoint), background URL reaper, persistent blacklist with 24h prune
- Slow-retry give-up backoff (15m→24h escalating, +jitter) and permanent eviction after 4 give-up cycles
- `SampleProbeTargets` + `ProbeHostCount` exported as wrappers for test seams

**Status**: ✅ Shipped

---

## 3. Bandwidth Tracking: TCP + UDP/QUIC Federation

**Files**: `provider/bandwidth/tracker.go`, `provider/bandwidth/wrap.go`, `provider/provide.go`

**Changes**:
- Both TCP and UDP/QUIC data-plane paths feed the same `ProxyBandwidth` counters
- TCP: `WrapConnectSettings` wraps `ConnectSettings` so the provider's own dials still route through the proxy (the v2026 `DialContextSettings` path bypasses the proxy buffer settings, so it is wrapped explicitly)
- UDP/QUIC: the platform transport is built with `NewPlatformTransport` + a custom `H3PacketConnFactory` closure that captures the per-proxy `ProxyBandwidth` and counts every H3 QUIC datagram
- `InitialContractTransferByteCount` defaults to 1 MiB (contract cap parity, user-approved)

**Status**: ✅ Shipped

---

## 4. Control Socket & Hotswap

**Files**: `provider/control_socket.go`, `provider/control_state.go`, `provider/hotswap*.go`, `internal/urnettools/hotswap.go`

**Changes**:
- Control socket created with `syscall.Umask(0o177)` before `net.Listen` for 0600 permissions from the start (`umask_unix.go` / `umask_windows.go`)
- Hotswap (zero-downtime restart) trigger get/set implemented; v2026 release versions accepted by the version check
- Hotswap socketpair platform split (`hotswap_socketpair_linux.go` / `_other.go`) for cross-platform builds

**Status**: ✅ Shipped

---

## 5. Metrics, Observability & Telemetry

**Files**: `provider/metrics_listen.go`, `provider/metrics_provider.go`, `provider/metrics_collectors.go`, `provider/lifetime_metrics.go`, `provider/contract_metrics.go`, `provider/health_heartbeat.go`, `provider/startup_banner.go`, `provider/earn_tracker.go`

**Changes**:
- Prometheus exposition endpoint (`metrics_provider.go`)
- Metrics listener with Tailscale auto-discovery (`metrics_listen.go`)
- Lifetime + contract metrics collectors
- Health heartbeat with uptime/heap/sys/connections
- Startup banner with phased startup + clean "Ready" summary line
- Per-minute earning windows (`earn_tracker.go`)

**Status**: ✅ Shipped

---

## 6. Security Hardening

**Files**: `provider/ssrf_guard.go`, `provider/proxy_url_source.go`, `provider/client_jwt_store.go`, `provider/renewal_watcher.go`

**Changes**:
- SSRF guards extended: 100.64.0.0/10 (Tailscale CGNAT), 198.18.0.0/15 (benchmarking), 64:ff9b::/96 (NAT64) added to blocked ranges
- `sanitizeURLForDisplay` masks query params (API keys) in proxy source URLs before logging; paid proxy services authenticate via URL query params, so raw URLs must never reach logs
- `globalClientJWTStore` race fixed with `sync.RWMutex` + accessor functions (`loadGlobalClientJWTStore` / `storeGlobalClientJWTStore`)
- `atomicWriteJSON` uses `os.CreateTemp` with random suffix (matches `atomicWriteFile` pattern)

**Status**: ✅ Shipped

---

## 7. JWT, Auth & Renewal

**Files**: `provider/provider_auth.go`, `provider/jwt_refresher.go`, `provider/jwt_utils.go`, `provider/client_jwt_store.go`, `provider/renewal_watcher.go`

**Changes**:
- Proactive JWT refresh (7-day primary, 48h-expiry fallback, startup jitter)
- Renewal watcher with testable deadlines; `setRenewalTestHome` sets `HOME` env for CI determinism
- Exit code 78 on invalid/expired JWT (startup scripts intercept to re-authenticate)

**Status**: ✅ Shipped

---

## 8. Resource Pressure & Memory Management

**Files**: `provider/resource_pressure.go`, `provider/pool_health.go`, `provider/degraded_reaper.go`

**Changes**:
- FD-pressure + memory-pressure monitoring built into the provider (matches 3.23-fix behavior, single-file layout for the v2026 tree)
- Message pool resizing, degraded-state reaper

**Status**: ✅ Shipped

---

## 9. DoH Cache & DNS

**Files**: `provider/doh_cache.go` (removed), `provider/net_http_doh.go`

**Changes**:
- The persistent DNS-over-HTTPS cache with server-score persistence was ported, then REMOVED (commit `01b8e5f5`): a live-fleet probe (ATL/ATL2/honk) showed the cache did nothing even on the 3.23 line: no `.doh_scores` written, zero to one log lines, because the v2026 connect lookup path no longer calls into it. The DoH resolver itself (`net_http_doh.go`) remains.
- Uses system cert pool (not LE-only pinning) so all four DoH providers work

**Status**: ⚠️ Partially shipped: resolver active, server-score cache intentionally removed; do not re-add without new evidence the connect layer reads it.

---

## 10. Docker & Deployment

**Files**: `Dockerfile`, `.dockerignore`, `docker/scripts/*`, `pelican/egg-urnetwork-h3.json`, `.github/workflows/build.yml`, `.github/workflows/release.yml`

**Changes**:
- Alpine base, multi-stage build, single build produces all three binaries: provider, urnet-tools, urnet-docker
- `third_party/` copied before `go mod download` (npipe local-replace target must exist at manifest download time)
- `.dockerignore` excludes real output names (`provider_bin`, `urnet_tools_bin`, `urnet_docker_bin`); a previous `/provider` pattern silently excluded the `provider/` source dir from the build context
- Multi-arch build (amd64/arm64 via QEMU+buildx) pushes to **both** `ghcr.io/full-bars/sn` and `3cape/sn` (DockerHub) on tag and main pushes
- `:latest` tag gated to non-prerelease tags; a CI assertion fails if a `-rc`/`-alpha`/`-beta` release ever points `:latest`
- Pelican egg (`pelican/egg-urnetwork-h3.json`) for panel deployments: `BUILD=stable|nightly|jwt` modes, admin-only credentials, `PELICAN=yes` disables runtime self-update (image is single source of truth)
- Velero-style lint: shellcheck, pelican JSON/var-contract validation, docker update-source guard (update fetches must target `full-bars/*` only), pelican smoke + gate tests, protocol version assertions

**Status**: ✅ Shipped

---

## 11. Test Determinism

**Files**: `provider/test_helpers_test.go`, `provider/control_state_test.go`, `provider/control_socket_test.go`, `provider/proxy_admission_gate_test.go`, `provider/proxy_health_test.go`, `provider/bandwidth/wrap_test.go`

**Changes**:
- All tests deterministic (`-count=1` verified, 3/3 deterministic runs)
- `withTempHome` resets all process-global caches: `lastReloadTriggerTime`, `probeConfigCache`, `admissionStateCache`, `globalPerProxyEarnTracker`, `controlState`, `USERPROFILE` env
- `writeReloadTriggerDebounce = 0` in `TestMain` prevents flaky debounce behavior
- `wrap_test.go` binds a local listener instead of dialing an unroutable destination (never stalls)

**Status**: ✅ Shipped

---

## 12. CI Pipeline & Installers

**Purpose**: Restore the full CI surface and installer set that the fresh fork was missing. Seven workflows were disabled stubs claiming their scripts did not exist; the scripts had simply not been ported yet.

**Files**: `scripts/Provider_Install_Mac.sh`, `scripts/Provider_Install_Win32.ps1`, `scripts/Provider_Install_Deps.sh`, `scripts/Provider_Uninstall_Linux.sh`, `scripts/Provider_Uninstall_Win32.ps1`, `scripts/install-urnet-docker.sh`, `.github/scripts/*` (shakedown.sh, docker-shakedown.sh, cfaa_sync.sh, stage-wdsi.py, compact_commit_diff.py, create_pr.sh, write_sync_info.sh), `.github/workflows/{dash-compat,unix-lifecycle,windows-lifecycle,cfaa-blocklist-sync,tool-functional-smoke,functional-soak,docker-multi-container,shakedown,docker-shakedown}.yml`, `cmd/fake-provider/`

**Changes**:
- All six installers download release assets exclusively from the official `github.com/full-bars/sn` release. No custom mirror is used anywhere in download paths (help-text contact info unchanged).
- Release pipeline: universal tarball bundles `Provider_Install_Linux.sh` as `urnet-tools`; per-platform tarballs carry their own installer; `urnetwork-monitoring-<ver>.tar.gz` ships the Prometheus/Grafana stack; release body reads `releases/<tag>.md` with auto-generated fallback; VirusTotal + ClamAV run in a parallel non-blocking scan job that posts the verdict and stages Defender submissions.
- Shakedown workflows trigger on `v2026.*` tags (this repo's scheme), not `v3.23.0-fix.*`.
- `cmd/fake-provider/`: a 123-line CI test double that listens on the control socket; lets the Windows lifecycle workflow exercise start/stop/restart/logs without a real provider binary.
- Tool smoke CI built `./cmd/provider/` (the repo layout at the time). History only: `cmd/provider/` no longer exists, and the program is `cli/miner`.

**Status**: ✅ Shipped

---

## 13. Docker Container Discovery for Renamed Image

**Purpose**: The Go tooling identifies provider containers by image/name substrings (`urnetwork`, `urnet`, `meso`, `miner`). The old image `ghcr.io/full-bars/urnetwork-3.23-fix` matched via `urnetwork`; the new `ghcr.io/full-bars/sn` matched none, so `urnet-tools` could not discover its own containers, breaking daemonized features (status, logs, hotswap, proxy commands) inside Docker.

**Files**: `internal/urnettools/docker.go`

**Change**: `isDockerCandidate` now also matches `full-bars/sn` in the image or container name.

**Status**: ✅ Shipped

---

## Porting Checklist for Future Upstream Versions

- Verify `syscall.Umask` call sites survive platform splits (`umask_unix.go` / `umask_windows.go`)
- Re-check `H3PacketConnFactory` / `WrapConnectSettings` against connect API changes (bandwidth wiring)
- Check how the miner records proxy auth outcomes in `miner/proxy_manager_auth_limiter.go`.
- Check `InitialContractTransferByteCount` (fork default 1 MiB)
- Verify Docker build context: `.dockerignore` must never exclude `miner/` or `cli/miner/`, only real binary output names (`/provider_bin` and the like)
- Run `go test -short -race -timeout 600s ./miner/... ./cli/miner/...` and confirm zero ignored tests (this replaces `./provider/...`, which no longer exists)

---

**Maintained By**: @full-bars

---

## 14. Audit Ring Survives HotSwap, Lifecycle Audit Trail, Sliding Status (PR #21)

- **Audit ring persists across hotswap (PR #21)**: the old process flushes its audit ring at the handoff commit point, before the takeover message, on every handover path (systemd, Windows, Docker). The successor merges `audit.json` into its live ring after takeover with timezone-safe deduplication (timestamps compared semantically, not by `time.Time` pointer equality). The parent quiesces its control socket at the commit point, so a command accepted after the flush falls back to the pending-overrides queue instead of vanishing in the parent's memory. The merge persist is serialized with the periodic persist gate, and this fork's pre-existing persist mutex covers the same contract.
- **Lifecycle events audited (PR #21)**: `urnet-tools history` now records process start (version + boot/hotswap source), the hotswap handoff, and control-socket shutdown, in addition to `set`/`clear`. The shutdown record is written after this fork's `shutdownFn` guard.
- **Sliding severity scale for provider status (PR #21)**: `active` >= 90%, `partial` 70-89%, `degraded` 50-69%, `critical` < 50% (including zero), exact percentage always rendered and clamped at 100.
- **Start entries persist immediately on normal boots (PR #21)**: only a spawned hotswap successor defers its start entry until the takeover merge; the Docker execve successor (whose ring loads after the parent's pre-exec flush) and normal boots write to disk at once.

## 15. Cross-Platform Compile Gate on every PR (PR #28)

- **PR CI now cross-compiles all shippable binaries** (PR #28): the provider, `urnet-tools`, and `urnet-docker` build for Linux, macOS, and Windows across the amd64 and arm64 architectures as a merge requirement. A change that breaks a non-Linux platform is caught at PR time instead of surfacing only at release time.

## 16. Proxy Identity by Account (PR #30)

- **Identity primitives from the engine**: `ProxySettings.Key()` and `SplitProxyKey()` are consumed from the pinned `connect` module rather than reimplemented here. A key is the address, plus the user when the proxy is authenticated, and deliberately excludes the password so a credential rotation keeps the same identity.
- **What is keyed by identity**: the proxy state file (with legacy adoption for state written before this change), the client-JWT store, the health registry, the reload engine's desired/running sets, the slow-retry state, the earnings store, the paid-grader lookups, and the audit/trust decisions. Add, rotation and removal paths all key the same way, so removing one account at a shared gateway does not touch its siblings.
- **Consumers were converted too, not just the stores**: the earn tracker, the launch generation, the degraded-proxy reaper and the grade report previously read a bare address out of an identity-keyed map. The failure mode was silent rather than a crash: a credentialed proxy was invisible to the reaper, could be reported to the hub as ungraded, and could be left stuck in the cancel map after a failure.
- **The earn tracker reads the identity-keyed bandwidth snapshot**: the display snapshot is keyed `proxy[N] (address)`, which collapses sibling accounts and cannot answer a per-identity lookup, which left the earn-skip optimization dead for every credentialed proxy.
- **Raw identity keys are never printed**: an identity key embeds the account, so operator-facing listings (`proxy remove-dead`, `proxy trim`) go through `proxyKeyDisplay`, which obfuscates the user.
- **A removed proxy's login is pruned**: the client-JWT store migrated legacy keys but never pruned, so a removed proxy's login survived for the store's whole retention window and a re-add at the same address inherited a JWT minted for the old account. A rotation keeps its login on purpose: that is what lets a restart reuse the client identity.
- **Coverage**: `provider/proxy_shared_gateway_test.go` uses two accounts on one address throughout, because a suite with only unique addresses cannot tell the two keying schemes apart and would pass either way.

## 17. Live Status, Runtime Internals, Reworked `top` (PR #31)

- **Light control-socket commands**: `traffic`, `internals`, and `goroutines` answer without building a snapshot, so the 100ms poll stays cheap. They are additive: an older provider replies "unknown command" and `top` falls back to the snapshot's own rates.
- **Billable versus total traffic**: the snapshot carries both, plus a session total and a persisted lifetime figure, so bytes that were not billable (a direct socket) are visible. The billable and total histories are anchored on the same sample via an absolute history index, so a graph cannot draw one series ahead of the other.
- **`bandwidthShare`**: one process-wide cached read feeds both the per-second samplers and the traffic command, so the 100ms poll does not add a second walk of the proxy pool. This is the sn-side stand-in for the engine's `ProxyBandwidthTotals()`, which exists in the source fork but was never published to the `connect` module. The cache refreshes on a backward clock step, and a `reset()` seam exists so a test that changes the counters is not served another's.
- **A stated reason for `starting` and `degraded`** (`StateReason`): still resolving proxies, a source that could not be read, a source that returned nothing, or how many proxies are dead against how many are configured. `proxyStartupPhase()` and `systemdStatusLine()` read the same two atomics, so the systemd STATUS line and `urnet-tools status` cannot contradict each other.
- **The idle hint blames auth only when it explains the idleness**: a steady retry trickle on a large healthy pool is not an auth outage. Auth is blamed for a failure wave, or when most of the pool is unconnected while failures are happening; otherwise the hint states what is true and shows the numbers behind it.
- **Four-way zero-proxy resolution**: a configured-but-empty source, an unreadable `proxy_url.json`, direct-off-with-no-source, and a settled direct-only node are told apart. A direct-only node now reads `active` instead of `degraded`.
- **An empty source touches nothing else**: when a configured source reads empty, only the resolution status is recorded. Running proxies keep running and `proxy.state` history is kept, because an empty read can be transient (a non-atomic writer truncating the file). This matches 3.23-fix and meso; an operator who really emptied the source restarts the provider.
- **Source URLs are redacted everywhere**: `urlSourceLabels` strips the query, the userinfo, and credential-bearing path segments, so a source like `.../token/SECRET/list` never reaches the important log or the operator warning. `sanitizeURLForDisplay` alone was not enough: it keeps the path.
- **The `top` menu persists**: `applySavedTopSettings` sets the settings path and applies the saved file on a real run (not the demo), so a chosen theme or graph style survives a restart. A theme forced by the environment is omitted from the save rather than written as the operator's choice, and because the save renames a whole new file over the old one, unset fields carry their current value forward. A config directory created by a first run under `sudo` is handed to the invoking user's home owner.

## 18. H3/QUIC Carried Through the Proxy (PR #34)

- **QUIC goes through the identity's proxy**: the platform transport's H3 modes opened a UDP socket on the host, so an identity that won the H3 race reached the platform from the host's address instead of its proxy's. The fork relays QUIC through the identity's SOCKS5 proxy with a UDP ASSOCIATE, using the `H3PacketConnFactory` hook. The proxy's own address plus the reported port is the relay; the reported address is never trusted. Only datagrams from the relay are accepted, and the association ends with its control connection.
- **A proxy that will not relay UDP is an error, not a fallback**: the transport falls back to a TCP mode through the proxy rather than silently using a host socket.
- **The UDP path is checked before H3 uses it**: the grade and MITM probes only see the TCP path, so the fork checks a proxy's UDP relay once per identity. The relay must answer, and the address a STUN server sees through it must equal the address an address service sees over TCP through the same proxy. A dead relay or a different exit disables H3 for that identity; an unverifiable TCP exit allows H3 and is re-checked sooner. Results are keyed by proxy identity, remembered for 30 minutes, deduplicated while running, limited to 8 concurrent checks, and forgotten after two lifetimes.
- **The relay packet conn uses pooled buffers**: `WriteTo` allocates nothing and `ReadFrom` allocates only the address it returns.

**Files**: `provider/h3_packet_conn.go`, `provider/proxy_table_probe.go`, `provider/socks5_udp.go`, `provider/proxy_udp_check.go`

**Status**: ✅ Shipped

## 19. Smart Dialer Background Transport Probes (PR #35, PR #61)

- **Every transport is measured in the background**: the smart dialer measures each transport with background probes rather than a single dial, so the transport choice reacts to measured cost.
- **The probe runs only after auth**: it sits behind a global limiter that yields to auth, so probing never competes with authentication for dial capacity. The log carries the numbers behind the choice.

**Files**: `provider/smart_dialer_probe.go`, `provider/provide.go`

**Status**: ✅ Shipped

## 20. Self-Management Stack Ported from the Mature Fork (PR #38)

- **`urnet-tools` gains the autopilot, oom-cap and smart-dialer controls**, adapted to the current engine.
- **An action ledger records what the provider did to itself**: trim, shed and actuator actions are recorded, and the critical log keeps the important lines.

**Files**: `internal/urnettools/autopilot.go`, `provider/action_ledger.go`, `provider/critlog.go`, `internal/connectx/net.go`

**Status**: ✅ Shipped

## 21. Baseline Recorder Ported from the Mature Fork (PR #42)

- **Every provider keeps a local behaviour record** in `~/.urnetwork/baseline.jsonl`, on by default with no setup. Counts and totals only, never proxy addresses, usernames or passwords, and an unmeasured field is omitted rather than written as zero.
- **`urnet-tools baseline show|mark|compare`** reads it. The comparison derives its rate from the lifetime counter's delta, excludes the ramp after every start from both sides, and warns when capacity changed.
- **`set baseline off` stops recording without a restart** and keeps the file. The command must be sent as a value; a separate fix made a form the recorder ignored arrive correctly.

**Files**: `provider/baseline.go`, `internal/urnettools/baseline.go`, `internal/urnettools/restore_delegate.go`

**Status**: ✅ Shipped

## 22. Audit Ring Re-Merge After a HotSwap Drain (PR #43)

- **The successor re-merges the ring after the parent drains**: the ring is reconciled as a timestamp-ordered union, so the commands issued just before an update are neither lost nor duplicated. This complements the shipped hotswap flush-and-merge from the audit-ring entry above.

**Files**: `provider/audit_ring.go`, `provider/provide.go`

**Status**: ✅ Shipped

## 23. Metrics Families for the Dashboards and Alerts (PR #41)

- **The provider exports the families the Grafana dashboards and alert rules read**, so the panels no longer depend on a producer that was removed. The second metrics producer and the uncalled ported code were dropped.

**Files**: `provider/metrics_dashboard.go`, `provider/metrics_provider.go`

**Status**: ✅ Shipped

## 24. Pressure Control and Host Observability (PR #46, PR #47, PR #48, PR #49)

- **The pressure control no longer chases its own tail**: the memory controller used to sawtooth against the GC governor.
- **The pressure, pool and reaper loops are supervised**: a failed loop is restarted and a failure stays neutral, so one failed loop cannot take the node down.
- **Host signals are recorded**: GC state, conntrack fill and TCP socket states join the pressure picture.
- **Host memory is read on Windows and macOS too**, not only Linux.

**Files**: `provider/resource_pressure.go`, `provider/loop_supervisor.go`, `provider/resource_signals.go`, `internal/connectx/sysmem_darwin.go`, `internal/connectx/sysmem_windows.go`

**Status**: ✅ Shipped

## 25. Billable and Total Bandwidth Accounting (PR #62)

- **Billable now comes from the engine's relay accounting**: billable used to be the bytes on the relay-egress socket, so it always equaled total. It now reads the engine's relay counters for each proxy, the same IP-packet bytes the mature fork counts. Benchmark, probe and H3 tunnel bytes no longer count, so billable steps DOWN at deploy.
- **Total counts every byte on the proxied sockets**: relay egress, the provider's own API, auth and H1 tunnel connections, and the H3 tunnel socket when H3 wins, so total steps UP at deploy. The platform's own payout is unaffected.

**Files**: `provider/bandwidth/tracker.go`, `provider/bandwidth/wrap.go`, `provider/metrics_dashboard.go`

**Status**: ✅ Shipped

## 26. Identity-Keyed Login Lookup and Parity Fixes (PR #53, PR #57, PR #58, PR #59)

- **The saved client login is looked up by proxy identity**: the lookup used a bare address, so two accounts at one gateway could share the wrong login.
- **Session and health signals follow the real connection**: live relay-egress connections count as client sessions, and a proxy's health follows its real transport connection.
- **The small parity gaps are closed**: identity-key, audit and bandwidth differences against the mature fork. A slow auth dial is a tolerance, not a failure, and the slow-retry semaphore survives a real give-up.

**Files**: `provider/client_jwt_store.go`, `provider/proxy_audit_run.go`, `provider/health_heartbeat.go`, `provider/provide.go`, `provider/proxy_transport_health.go`

**Status**: ✅ Shipped

## 27. Build Switches to Upstream Modules and the 5 October connect Pin (PR #36, PR #37, PR #54, PR #55, PR #56, PR #60, PR #64)

- **The stale forks are dropped**: `sdk`, `glog`, `goidenticons`, `server`, `warp`, `operator-proxy`, `proxy` and `userwireguard` resolve to the upstream `urnetwork` modules.
- **The `connect` pin advances** from the 16 September build to the 5 October build, several hundred engine commits. It carries the retrying out-of-band contract send, the contract verification reason log, the unconditional successor pre-buy, and the canceled-dial classification.
- **The upstream sn sync rolls the subnet, validator and miner trees onto current upstream**, the nativefee era. It does not touch `provider/`.

**Files**: `go.mod`, `go.sum`

**Status**: ✅ Shipped

## 28. H3 Identity Set and Gated QUIC DATAGRAM (PR #66)

- **The `h3` control key chooses which identities run H3**: values are `off`, `direct`, a proxy count, or `all`. `on` is an alias for `direct`, and `0` aliases `off`. The default is `all`, matching sn before the key existed. The key applies live, with no restart.
- **A change reconnects only the identities that join or leave the set**: the mode reuses the proxy cancel-and-reload path, so every other identity keeps its connection.
- **A count caps the proxy set only**: a bare integer takes the N best proxies, ranked by grade then earnings, best first. The direct identity is always additionally eligible and never consumes one of the N. So `h3=10` runs ten H3 proxies plus the direct identity.
- **`h3-datagram` gates the QUIC DATAGRAM offer**: it defaults off. An H3 connection reads the offer when it dials, so a change re-dials that connection.
- **`h3-datagram-send` gates the send lane**: it defaults off. The send threshold is read per message, so a change is immediate. It sends only where the server accepted the offer.
- **One predicate decides eligibility**: `snH3Eligible` in `provider/h3_mode.go` calls the core `h3EligibleForKey`. The transport wiring in `provider/provide.go` calls only that predicate. A future narrowing of the set is one change in one place.
- **Operator visibility**: the `[health]` line carries `h3=<mode>`, `h3_set=<n>` and `h3_proxies=<m>`, plus the datagram counters. `/metrics` carries `urnet_h3_mode_info`, `urnet_h3_set_size`, `urnet_h3_proxy_set_size` and the `urnet_h3_datagram_*` families.
- **Known limitation**: the offered, accepted and blackhole counters are not exported. The pinned connect revision exposes the DATAGRAM data plane but not those counters. A connection that offered DATAGRAM and was not accepted is not visible here.

**Files**: `provider/h3_mode.go`, `provider/h3_datagram.go`, the wiring in `provider/provide.go`, `provider/control_socket.go`, `provider/control_state.go`, `provider/health_heartbeat.go`, `provider/metrics_provider.go`, `internal/urnettools/control_client.go`, `internal/urnettools/restore_delegate.go` and `internal/urnettools/cobra.go`. `docs/Configuration.md` and `docs/Monitoring.md` carry the H3 documentation.

**Status**: ✅ Shipped

## 29. Proxy Health Labels: Down, Dropped and Never Up (PR #67)

- **The proxy health report names each state plainly**: the report headline shows `down` as one total with its two parts named beside it, `dropped` for a proxy that was up and then went down, and `never up` for one that never connected, in place of the old `Dead` and `Degraded` pair that double-counted the dropped bucket inside `Down`.
- **The surfaces agree on one word**: the report `STATUS` column and the `proxy_health.log` rows say `DROPPED` and `NEVER UP`, and the `top` view, the live status block and the snapshot state reason say `down`.
- **The behaviour and the pruning are unchanged**: this is display strings, comments, docs and tests only, and `degraded` stays for the systemd status band that measures how much of the pool is live. The reaper predicate and every internal identifier (`IsDegraded`, `DegradedProxies`, the `Degraded` struct field, the cleanup threshold) are unchanged.

**Files**: `provider/proxy_health_log.go`, `provider/node_snapshot.go`, `internal/urnettools/snapshot_render.go`, `internal/urnettools/top_view.go`, the golden files under `internal/urnettools/testdata/` and `testdata/livestatus/`, and `LOG_REFERENCE.md`. `docs/Configuration.md`, `docs/Proxy-Management.md`, `docs/Docker-Deployment.md`, `docs/Troubleshooting.md`, `docs/design/live-status-snapshot.md`, `docs/urnet-tools-Go.md` and `docs/urnet-tools-go.md` carry the updated wording.

**Status**: ✅ Shipped

---

## 30. A Failed Renewal Keeps the Client Identity (PR #82)

**Purpose**: A stored client token whose renewal failed for a transient reason was replaced by a brand new client, abandoning the old client id and its history.

**Files Modified**: `provider/renewal_watcher.go`, `provider/client_jwt_hotrestart_test.go`

**Change**:
- `renewClientJWT` marks a renewal that failed without a platform verdict as a `renewalTransientError`: a transport error, a 5xx, a 408, a 429 or a cancelled context. `provideAuth` keeps the identity at both fall-through sites and returns the error for the caller's backoff. A definite answer (`Client does not exist.`, a mismatched client id, a permanent 4xx) still mints a fresh client. The status is read from the `<code> <text>: <body>` prefix that the HTTP error carries on every non-200 answer.

**How to Identify in New Upstream**: `renewalTransientError`, `isRenewalTransient` and `renewalHTTPRefusal` in `provider/renewal_watcher.go`.

**Status**: ported from 3.23-fix PR #802 (renewal half only). The claim credential and the wallet gate of that line do not apply here: this line's claim still authenticates with the network token, and the signed wallet flow is a separate change.

---

## 31. A Container Can Opt In to the Exit 75 Restart (PR #84)

**Purpose**: The thrash watchdog's self-restart exits with status 75 and was allowed only under systemd, so in a container it always declined. A container may now opt in, safely.

**Files Modified**: `provider/thrash_watchdog.go`, `docker/scripts/start_stable.sh`, `docker/scripts/start_nightly.sh`, `docker/scripts/start_jwt.sh`, `docker/scripts/pelican_panel.sh`, `docker/scripts/test_update_verify.sh`, `.github/workflows/build.yml`, `docs/Configuration.md`

**Files Added**: `docker/scripts/test_exit75_restart.sh`

**Change**:
- `thrashSupervisorKind` is the one decision used by both the exit gate and the critical-state log line. systemd (`INVOCATION_ID` or `NOTIFY_SOCKET`) restarts on 75. A container (`/.dockerenv` or `URNETWORK_CONTAINER=1`) also restarts on 75, with no opt-in: its start script treats 75 as a planned restart.
- Before exiting in a container the watchdog proves the state directory holding `thrash_cap.json` can be written and read back, otherwise the escalation is refused as `persist-failed`. The probe runs in a goroutine bounded by `thrashPersistTimeout`.
- The start scripts treat exit 75 as a planned restart (5 second sleep, failure counter and JWT untouched). `start_update.sh` and the JWT-mode function of `pelican_panel.sh` have no restart loop and are untouched.

**How to Identify in New Upstream**: `thrashSupervisorKind` and `thrashCapDirWritableBounded` in `provider/thrash_watchdog.go`; the `-eq 75` block in each start script.

**Status**: ported from 3.23-fix PR #803. The container opt-in (`URNETWORK_EXIT75_OK`) was removed again: a container counts as a supervisor on its own, and self-heal is the one switch.

---

## 32. urnet-tools Runs Natively on Windows and Follows Rotated Logs (PR #79)

**Purpose**: `urnet-tools` shelled out to Unix tools on Windows (`tail`, `sudo`) and a clean Windows profile could not start the provider.

**Files Modified**: `internal/urnettools/legacy_cmds.go`, `internal/urnettools/lifecycle_start_windows.go`, `internal/urnettools/proxy.go`, `internal/urnettools/restart_escalation.go`, `internal/urnettools/select_multi.go`

**Files Added**: `internal/urnettools/log_stream.go`, `internal/urnettools/log_follow_open_unix.go`, `internal/urnettools/log_follow_open_windows.go`, and tests for each

**Change**:
- `streamLogFile` prints the last lines and then follows. It is the log view on Windows and the fallback wherever `tail` is missing. It reads from exactly where the tail stopped, so no line is skipped, and each line appears once.
- On Windows the log is opened with `FILE_SHARE_DELETE` through `syscall.CreateFile`, so a rotation, a clear or an update is not blocked. Paths longer than `MAX_PATH` get the `\\?\` prefix, which `CreateFile` does not add the way `os.Open` does.
- If the path starts naming a different file, the follower drains the old one and follows the new one from its start. A truncated log restarts from its start. A tail window that starts exactly on a line boundary keeps its first line.
- `homeForUser` resolves the account home from the account database (`os/user`, then `getent`) before `$HOME`, which is only the last resort for the invoking user. The state directory is created before the provider is launched on Windows, and the sudo checks are skipped there.

**How to Identify in New Upstream**: `internal/urnettools/log_stream.go` and `openFollowFile`.

**Status**: ported from 3.23-fix PR #795. The two follow-up fixes (tail window, long paths) are on the `port/windows-log-follow-leftovers` branch. A live `urnet-tools proxy health` run against a Windows provider has not been done.

---

## 33. The 2026.10.24 Window: Log Verbosity, Auth Backoff and Sync Corrections

**Purpose**: one identity's problem printed once per identity, a node whose credentials were rejected kept retrying with no exit status that said so, and a status report could describe two operators as one identity.

**Files Modified**: `miner/run.go`, `miner/provider_bringup.go`, `miner/health_heartbeat.go`, `miner/auth_backoff.go`, `miner/cli_start.go`, `miner/cli_state.go`, `miner/cli_status.go`, `miner/system_audit.go`, `internal/urnettools/legacy_cmds.go`, `tools/evidence-consent-recovery/main.go`, `api/competition.yml`, `.github/workflows/tool-functional-smoke.yml`

**Change**:
- **One control-plane tally per wave, not per slot.** A start whose identities authenticate and never reach the control plane printed one warning per slot; 465 in the LA7 trace that motivated this. The line is now one per tick with the count, the oldest wait measured from that slot's own authentication time, and a sample of addresses, repeated at most every five minutes while the count is unchanged.
- **Refusals name their fix.** A recoverable legacy-key refusal ends with `action: run with --adopt-legacy-provider-key or clear this slot's identity`; a UDP relay refusal names the slot and says H3 is off for it. A `[startup]` line after the first heartbeat splits the pool into auth ok, pending, failed, reused and new, and control-connected.
- **Trace lines leave default verbosity.** `reason=ack_lifetime` sequence exits are V(1) with every field intact, because an expiry is the ordinary outcome for a destination with no route; every other exit reason stays at info. `[api-token]` lines carry `client=<id>` parsed from the bearer, and an extender's gossip node logs one startup line with its peer, network, role and listener count.
- **Auth backoff and exit 79.** A start whose every slot ends in a credential rejection or a 429 records the streak in `<state>/auth_backoff.json`, waits 60 seconds from 10 failures and 300 from 20, and stops with exit 79 once 30 failures span two hours. The shipped units set `RestartPreventExitStatus=79`; the container supervisor keeps the container up but parked. A run with no authenticated slot and every slot ended also exits 1 now, so a supervisor restarts it instead of reading a normal return.
- **Status identity comes from one operator directory.** With `provide --all-operators` the report read the jwt and the device independently, so it could take sign-in from one operator and the device from another; `registered` feeds `needs_setup`, so a signed-in operator could read as registered. Both now come from the same directory, the first in name order that has either.
- **The consent-recovery export removes itself on a failed write**, so a retry is not blocked by `EEXIST` and a stub cannot be read as an export.
- **The competition schema pins the reviewer model to its reasoning** (`gpt-5.4-mini` to `xhigh`, `gpt-6.1-sol` to `max`) in the request and in the public projection, so the mismatched pairs the frozen policy names are rejected.
- **The docker smoke starts on its direct path.** The job mounted two dead localhost proxies at startup; with the no-slot exit the provider ended 16 seconds in and every later step found nothing to act on.

**How to Identify in New Upstream**: `providerBringUpTracker.emit` and `emitStartupSummary` in `miner/provider_bringup.go`, `recordSendSequenceExit` in `full-bars/connect` (`transfer_sequence_exit.go`), the `[api-token]` logger in `full-bars/sdk` (`device_token_manager.go`), `readMinerOperatorIdentity` in `miner/cli_state.go`, and the `allOf` block on `CompetitionIntegrityReviewRequest` in `api/competition.yml`.

**Status**: shipping in this release. The last five are corrections to files the upstream sync brought in, so they are candidates to send upstream rather than carry as fork divergence.

---

## 34. The Thrash Cap Expires on Health and Relaxes in Stages (PR #352)

**Purpose**: The automatic proxy cap written during swap thrash expired on a 24-hour timer and checked nothing else. On ATL1 the timer ran out while the box was still thrashing, the next reload read the operator's own trim of 1500, and 1500 slots were launched onto a 2 GB box; twelve minutes later the process was cancelled and the resulting half-dead provider earned nothing for 9.5 hours. A brake that releases on a clock is not a brake.

Expiry now requires demonstrated health: no watchdog escalation in force, and memory headroom with a 25% margin above the low-headroom threshold, taken as the tighter of host `MemAvailable` and the cgroup headroom. A recovered box does not jump to full capacity either. It relaxes in stages, +20% per sustained clean window, towards the target capacity it held before the cut, and the cap stops applying only once relaxation reaches that target. If the box turns marginal at any stage, the same signals halt further relaxation.

A read of the cap no longer relaxes, clears or persists it: `standingThrashCap` reports the stored value for the stall and escalation paths, and only the mutating checks relax or clear.

**Files Modified**: `miner/thrash_cap.go`, `miner/thrash_escalation_test.go`

**How to Identify in New Upstream**: `thrashBoxRecovered`, `standingThrashCap`, `thrashCapRelaxNumerator`/`thrashCapRelaxDenom` and the `TargetCap` field of `thrashCapState`.

**Status**: shipping in this release.

---

## 35. Shutdown Is Bounded and Keeps the Quarantine Exit Code (PR #350)

**Purpose**: A cancelled provider drained forever. One worker that ignored cancellation blocked the join with no deadline, so `cancel()` became a zombie: 317 threads, `clients=0`, no exit, and systemd's stop turned into a SIGKILL of a process already trying to leave. The same run leaked its slot accounting, because a slot cancelled before it reached the control plane was never marked stopped, which is why the not-connected count only ever grew.

Three changes. Both slot spawn sites go through `runReloadedSlot`, which defers `slotStopped` so every exit path including a panic is accounted. The join has a grace (35-40 s, inside systemd's 90 s stop timeout) and a five-second watchdog that ends the process without waiting on the remaining defers or the persistent-error flush. The watchdog is armed before the dump and incident capture, so either operation can no longer block the exit bound. A drain timeout on a quarantined run exits 75, not 1: the supervisor reads only 75 as a deliberate quarantine, and exiting 1 turned one into a restart on the wrong policy.

**Files Modified**: `miner/run.go`, `miner/slot_join.go`, `miner/incident_capture.go`, `miner/provider_bringup.go`, plus their tests.

**How to Identify in New Upstream**: `providerShutdownGrace`, `providerShutdownExitBound`, `providerShutdownExitCode`, `exitProviderRunImmediate` and `runReloadedSlot`.

**Status**: shipping in this release.

---

## 36. One Per-Slot Sampler Instead of Two Tickers (PR #353)

**Purpose**: Every proxied slot ran two independent five-second tickers, one folding billing counters and one reading platform transport health. On a box holding 900 slots that is 1,800 goroutines doing two small jobs on the same cadence, against a measured 45.5 goroutines per slot.

Both jobs now run from one per-slot sampler loop with a single five-second ticker, cancelling and joining before the device closes. A pool-wide shared loop was rejected: serialising slot calls would let one slow slot delay every other slot across a 900-slot pool, and dispatching async workers to avoid that reintroduces unbounded goroutines during a stall. Both samples are local reads, so one cannot starve the other on the shared loop; that invariant is written at the loop, and any future sample that could block must get its own goroutine.

**Files Modified**: `miner/proxy_slot_sampler.go`, `miner/provider_billing.go`, `miner/proxy_transport_health.go`, `miner/run.go`, plus tests.

**How to Identify in New Upstream**: `proxySlotSamplerLoop`, `proxyTransportTracker`, `proxyBillingSampler`.

**Status**: shipping in this release.

---

## 37. Identity Gate and Durable State (PR #357, #374, #376, #378)

**Purpose**: Prevent an empty or incompatible state directory from silently replacing provider identity, and preserve settings and recovery evidence across starts.

**Files Modified**: `miner/run.go`, `miner/state_schema.go`, `miner/state_startup.go`, `miner/state_settings.go`, `miner/state_migration.go`, `miner/state_reconcile.go`, `clientauth/provider_key.go` and related tests.

**How to Identify in New Upstream**: `providerClientRegistrationAllowed`, `providerStoreNewerError`, migration family records and settings reconciliation. The S1 machinery is inert and exposes no state migration CLI.

**Status**: shipping in this release.

---

## 38. Import Proof Custody and Reproof (PR #351)

**Purpose**: Retain proven legacy identities through restarts, revocation and transient fallback without losing custody.

**Files Modified**: `miner/legacy_import.go`, `miner/legacy_import_proofstore.go`, `miner/provider_callbacks.go`, `miner/run.go` and related tests.

**How to Identify in New Upstream**: persisted import proof records, rejection ordinals and reproof on use.

**Status**: shipping in this release.

---

## 39. Extender Control and Capability Restore (PR #358, #365, #366)

**Purpose**: Let operators inspect and prepare extender hosts, restore bind capability after binary swaps, and release carrier ports safely at handover.

**Files Modified**: `internal/urnettools/extender_cmd.go`, `internal/urnettools/extender_setup.go`, `internal/urnettools/extender_platform.go`, `internal/urnettools/update_extender.go`, `miner/extender_observation.go`, `miner/extender_handover.go`, `miner/extender_head_start.go`, `miner/hotswap.go`, `scripts/Provider_Install_Linux.sh`, container update wrappers and related tests.

**How to Identify in New Upstream**: extender control-socket observation, setup bind verification, `ensure_extender_cap`, the carrier releaser and head-start handling.

**Status**: shipping in this release.

---

## 40. Live Diagnostics and Proxy Refresh Preview (PR #360, #379)

**Purpose**: Capture evidence from a running provider and preview the same proxy set the manager will read.

**Files Modified**: `miner/diag_bundle.go`, `internal/urnettools/diag.go`, `miner/proxy_manager_commands.go`, `miner/proxy_manager_url_source.go` and related tests.

**How to Identify in New Upstream**: `cmdDiag`, the diagnostic control request and `desiredForPreview`.

**Status**: shipping in this release.

---

## 41. Proxied Client UDP Relay (PR #387, #388)

**Purpose**: Carry client UDP for a proxied identity through its verified SOCKS5 relay without falling back to the host address, and close idle proxied flows sooner.

**Files Modified**: `miner/proxy_udp_egress.go`, `miner/proxy_udp_check.go`, `miner/h3_packet_conn.go` and related tests; the idle timeout also depends on the pinned SDK.

**How to Identify in New Upstream**: per-flow SOCKS5 UDP associations wired through `providerSlotDialSettings`, relay verification and the proxied-flow idle timeout.

**Status**: shipping in this release.

## 42. Tool-First Update, RAM-Log Reopen, OpenBSD Support, URL Source Shutdown and Go 1.27.4 (v2026.11.9 to v2026.11.14)

**Purpose**: Run newer `urnet-tools` first during updates, reopen replaced RAM log files, add OpenBSD provider and `urnet-tools` support, stop URL proxy source probes cleanly on shutdown, pin the `sdk` to a commit on the fork `main`, and move the toolchain to Go 1.27.4.

**Files Modified**: `go.mod`, `go.sum`, `Dockerfile`, `.github/workflows/*.yml`, `scripts/source-graph/source_graph_test.go`, `miner/proxy_manager_url_source.go`, `miner/shmlog_linux.go`, `miner/shmlog_trim.go`, `miner/diag_disk_openbsd.go`, `internal/connectx/sysmem_openbsd.go`, `internal/urnettools/cobra.go`, `internal/urnettools/update.go`, `internal/urnettools/update_tool_first.go`, `internal/urnettools/update_extender.go`, `internal/urnettools/control_peer_linux.go`, `internal/urnettools/hotswap.go`, `internal/urnettools/discover_openbsd.go`, `internal/urnettools/discover_openbsd_parse.go`, `internal/urnettools/lifecycle_openbsd.go`, `internal/urnettools/lifecycle_openbsd_rc.go`, `internal/urnettools/openbsd_managed.go`, `internal/urnettools/jwt_read_openbsd.go`, `internal/urnettools/lifecycle_bsd_cron.go`, `scripts/Provider_Install_Linux.sh`, `scripts/Provider_Install_OpenBSD.sh` and the docs that name the Go version.

**Changes**:
- **Tool-first self-update, OpenRC read-only verify and sysctl-aware capability checks** (`internal/urnettools/update_tool_first.go`, `internal/urnettools/update.go`, `internal/urnettools/update_extender.go`, `internal/urnettools/control_peer_linux.go`, `internal/urnettools/hotswap.go`): `urnet-tools update` installs a newer `urnet-tools` and re-execs it with the provider target set pinned; OpenRC restart verification reads build information and the release stamp without executing the binary as root; unreadable running images are verified over the peer-checked control socket; updates skip file capability checks when `net.ipv4.ip_unprivileged_port_start` is 443 or lower; rollback demotes `Type=notify-reload` units when needed; and the `Type=simple` decline message names older `Provider_Install_Linux.sh` versions.
- **RAM log reopen and Linux installer hardening** (`miner/shmlog_linux.go`, `miner/shmlog_trim.go`, `scripts/Provider_Install_Linux.sh`): the provider reopens a replaced or removed important log after checking path ownership and permissions, and the Linux installer reads terminal confirmation through a pipe, preserves `-y` across `sudo`, fails closed on OpenRC tree preparation, backs up and restores the systemd unit alongside the binary on failed restarts, and tracks completed/skipped/failed optimizer steps.
- **OpenBSD provider and `urnet-tools` support** (`internal/connectx/sysmem_openbsd.go`, `miner/diag_disk_openbsd.go`, `internal/urnettools/*_openbsd*.go`, `scripts/Provider_Install_OpenBSD.sh`, `.github/workflows/release.yml`): cross-builds and release assets cover OpenBSD amd64 and arm64 with an `rcctl` installer, service identity guards (distinguishing an absent service from an ambiguous process match before running `rcctl`, keeping manually started providers on the direct stop path, and removing the cron entry of a bare provider), physical memory and disk diagnostics, and symlink-safe JWT reads.
- **URL source shutdown handling** (`miner/proxy_manager_url_source.go`): `fetchAndMergeProxyURLs` checks for a live context before treating an all-dead probe result as a failing source, so a shutdown mid-cycle does not log false source failure warnings.
- **The `sdk` pin on fork `main`, Go 1.27.4 and CLI polish** (`go.mod`, `Dockerfile`, `.github/workflows/*.yml`, `internal/urnettools/cobra.go`, `internal/urnettools/lifecycle_bsd_cron.go`): moves the `sdk` pin to `5c905e84` on `full-bars/sdk` `main` (retaining the extender activation pacing hook), moves the build to Go 1.27.4, lists `extender about` in root help, and builds the BSD cron log path with `path.Join`.

**How to Identify in New Upstream**: the two `replace` lines for `github.com/urnetwork/connect` and `github.com/urnetwork/sdk` point at `github.com/full-bars/connect` and `github.com/full-bars/sdk`. Upstream sn has no such lines. Check `internal/urnettools/update_tool_first.go`, `internal/urnettools/*_openbsd*.go`, `miner/shmlog_linux.go` and the context check in `miner/proxy_manager_url_source.go`.

**Status**: Shipped in `v2026.11.9-1094091330-sn` and `v2026.11.14-1098572730-sn`.

---

## 43. Managed Loopback pprof Diagnostics Listener On by Default

**Purpose**: Keep a loopback-only pprof listener available by default so a stuck or heavy miner can be inspected without a restart, while letting operators turn it off or move its loopback address live over the control socket.

**Files Modified**: `miner/profile_listen.go`, `miner/control_socket.go`, `miner/control_state.go`, `miner/run.go`, `internal/urnettools/cli.go`, `internal/urnettools/restore_delegate.go` and their tests.

**Changes**:
- **Default loopback listener** (`miner/profile_listen.go`, `miner/run.go`): the miner starts a loopback-only pprof listener at `127.0.0.1:6060` by default. If the preferred port stays in use, the listener binds a free loopback port.
- **Live control key** (`miner/profile_listen.go`, `miner/control_socket.go`, `internal/urnettools/cli.go`): `urnet-tools set pprof off` stops the listener and `urnet-tools set pprof <ip:port>` moves it to another loopback address live and persists the setting across restarts. An explicit `URNETWORK_PPROF` environment variable still takes precedence when set.

**How to Identify in New Upstream**: Check `miner/profile_listen.go` and the `pprof` control key in `miner/control_socket.go`.

**Status**: Shipped in v2026.11.15-1099306820-sn.

---

## 44. HotSwap RAM-Log Stderr Handoff and SIGPIPE Restart Protection

**Purpose**: Prevent a hot-swapped successor from dying with `SIGPIPE` when the draining parent exits and closes its internal RAM-log pipe, and ensure systemd restarts the service if `SIGPIPE` ever terminates it.

**Files Modified**: `miner/hotswap_unix.go`, `miner/shmlog_linux.go`, `miner/shmlog_fallback.go`, `miner/cli_service.go`, `internal/urnettools/update.go`, `scripts/Provider_Install_Linux.sh`.

**Files Added**: `miner/sigpipe_unix.go`, `miner/sigpipe_other.go`, `internal/urnettools/sigpipe_restart.go`, `internal/urnettools/sigpipe_status.go` and their tests.

**Changes**:
- **Original stdio passed across HotSwap** (`miner/shmlog_linux.go`, `miner/shmlog_fallback.go`, `miner/hotswap_unix.go`): when `enableRamLogs` redirects stdout and stderr into its internal trimming pipe, it saves duplicates of the original descriptors (`SavedLogStdout`, `SavedLogStderr`) and `spawnCandidate` passes those saved descriptors to the new process instead of the parent's pipe write-end. A new process that inherits an orphaned pipe or `/dev/null` stderr from an older binary drops it at startup when RAM logs are active and redirects stderr to the RAM log file.
- **Ignore `SIGPIPE` in `provide` and restart on `SIGPIPE` in systemd** (`miner/sigpipe_unix.go`, `miner/cli_service.go`, `scripts/Provider_Install_Linux.sh`, `internal/urnettools/sigpipe_restart.go`, `internal/urnettools/sigpipe_status.go`, `internal/urnettools/update.go`): `provide` calls `signal.Ignore(syscall.SIGPIPE)`. The Linux installer writes `RestartForceExitStatus=SIGPIPE` in generated systemd units and warns when a restart override defeats it. During `urnet-tools update`, existing systemd units are checked and reconciled with a `sigpipe-restart.conf` drop-in when needed, without restarting the miner for the drop-in alone.

**How to Identify in New Upstream**: Check `SavedLogStdout` and `SavedLogStderr` in `miner/shmlog_linux.go` and `miner/hotswap_unix.go`, `ignoreSigpipe` in `miner/sigpipe_unix.go`, and `internal/urnettools/sigpipe_restart.go`.

**Status**: Shipped in v2026.11.15-1099306820-sn.

---

## 45. Non-Blocking Go Netpoller Wait for UDP Readiness Shards via `connect` Pin

**Purpose**: Stop UDP socket readiness shards from holding one OS thread per shard in blocking `epoll_wait` calls (~2,100 threads on a thousand-proxy node).

**Files Modified**: `go.mod`, `go.sum` (bumping `github.com/full-bars/connect` to `v0.0.0-20261114203125-9713bcbf8b6d`).

**Changes**:
- In `full-bars/connect` (`ip_udp_socket_poller_epoll.go`), `udpSocketReadPoller` wraps its epoll descriptor in an `*os.File` registered with Go's runtime netpoller and waits via `syscall.RawConn.Read` with a non-blocking `unix.EpollWait(..., 0)` inside the callback. Idle shards park as goroutines rather than pinning OS threads.

**How to Identify in New Upstream**: Check the `github.com/full-bars/connect` replace pin in `go.mod` (`9713bcbf8b6d` or later carrying `epollFile` / `epollRawConn.Read` in `ip_udp_socket_poller_epoll.go`).

**Status**: Shipped in v2026.11.15-1099306820-sn.

---

## 46. Trim-Parked Snapshot Accounting, Updater/Service Discovery Hardening and GOGC Source Check

**Purpose**: Stop a trimmed node from reading `degraded` because of proxies intentionally held back by the trim cap, verify restarts when file capabilities make `/proc/<pid>/exe` unreadable, discover `urnetwork@*.service` template instances, preserve `doas` on OpenBSD when its config is unreadable, and flag a `GOGC` environment value that differs from the live runtime setting.

**Files Modified**: `miner/control_report.go`, `miner/control_report_miner.go`, `miner/resource_config_warn.go`, `internal/urnettools/snapshot.go`, `internal/urnettools/update.go`, `internal/urnettools/discover.go`, `internal/urnettools/lifecycle_openbsd.go`, `internal/urnettools/lifecycle_openbsd_rc.go`.

**Files Added**: `miner/gogc_startup.go`, `internal/urnettools/process_start_linux.go`, `internal/urnettools/process_start_other.go` and their tests.

**Changes**:
- **Trim-parked proxies excluded from status down counts** (`miner/control_report.go`, `miner/control_report_miner.go`, `internal/urnettools/snapshot.go`): status and `top` counts cover the running pool and report trim-held proxies as `parked` in the snapshot, so a node whose running pool is healthy stays `flowing` or `idle` instead of `degraded`.
- **Restart verification for non-dumpable binaries** (`internal/urnettools/update.go`, `internal/urnettools/process_start_linux.go`): when file capabilities make `/proc/<pid>/exe` unreadable, `verifyRestartLanded` also accepts the Linux process start time after the binary swap, the installed binary's version stamp, and the PID change as proof that the restart landed.
- **Template service discovery** (`internal/urnettools/discover.go`): systemd unit discovery recognizes `urnetwork@*.service` template instances alongside `urnetwork.service`.
- **OpenBSD `doas` fallback and startup `GOGC` mismatch check** (`internal/urnettools/lifecycle_openbsd.go`, `miner/gogc_startup.go`, `miner/resource_config_warn.go`): `openbsdPrivilegePrefix` falls back to `sudo` only when `/etc/doas.conf` does not exist (`os.IsNotExist`), and the startup `GOGC` log line flags when `GOGC` in the environment differs from the live runtime setting, reporting the live value with an unknown source.

**How to Identify in New Upstream**: Check `miner/control_report_miner.go` (`parked` snapshot accounting), `internal/urnettools/process_start_linux.go`, `urnetwork@*.service` matching in `internal/urnettools/discover.go`, `openbsdPrivilegePrefix` in `internal/urnettools/lifecycle_openbsd.go`, and `miner/gogc_startup.go`.

**Status**: Shipped in v2026.11.15-1099306820-sn.

---

## 47. Mainnet Fleet Storage Preparation

**Purpose**: Let an operator prepare the two journals and the durable declaration that a mainnet fleet write needs, on the machine that will sign the writes. The release does not ship `sn-mainnet`, whose `storage-owner-prepare` makes one declaration per root, and a fleet write takes one declaration, so no prepared declaration could admit `register`.

**Files Added**: `miner/fleet_storage_unix.go`, `miner/fleet_storage_other.go`, `miner/fleet_storage_test.go`, `miner/fleet_storage_usage_test.go`.

**Files Modified**: `miner/fleet.go`, `miner/run.go`, `miner/cli_front.go`, `miner/FLEET-MAINNET-RUNTIME.md`, `mainnet/OWNER-CUSTODY-PREPARATION.md`.

**Changes**:
- `provider fleet storage request`, `plan` and `apply` prepare `fleet-mainnet-recovery` and `fleet-native` below the state directory and publish one `urnetwork-owner-local-volumes-v2` declaration that names both. They read no key and send nothing.
- `request` writes a former-writer fence per journal from what the operator states. `plan` checks the request against the filesystem and prints the apply command. `apply` prepares both journals through their control journals and publishes the declaration only once both are complete.
- The floors are 128 MiB free and 16,384 free inodes per journal. A zero reserve, a reserve below a floor, a directory that is not private, a directory that holds anything the plan did not record, a former-writer fence over 64 KiB, a retained name that is not a regular file and a request that names the combined declaration are all refused.
- Plan runs every read-only input check apply runs, for both journals, before either is enrolled, so a refused input leaves nothing prepared. A physical failure inside the shared apply can leave partial progress, and an interrupted or failed apply continues when the same command is run again.
- Platforms other than Linux and macOS refuse the path, as the mainnet writes do.

**How to Identify in New Upstream**: Check for `fleetStorage` in `miner/fleet_storage_unix.go` and the `provider fleet storage` usage block in `miner/run.go`.

**Status**: On main after v2026.11.20-1103642930-sn. No release carries it yet.

---

## 48. Fleet Command Output and Refusals

**Purpose**: Make the `provider fleet` commands usable from a script, and make a refusal a message an operator can act on.

The change touched `miner/run.go`, `miner/fleet.go`, `miner/fleet_init.go`, `miner/fleet_sign.go`, `miner/fleet_late_binding_epoch8.go` and `miner/cli_front.go`. It removed `miner/fleet_proxy_slot.go` and updated `miner/fleet_proxy_slot_test.go`.

**Changes**:
- `provider fleet init` writes only the manifest to stdout. The commitment sha256 and the member count go to stderr, so `provider fleet init ... > fleet.json` saves a file that every `--manifest` command accepts. The usage text says to redirect stdout.
- A fleet refusal prints its message on stderr and exits 1 whatever stderr is. Before, the run path turned every fleet error into a panic, and the panic path re-panicked when stderr was not a terminal, which is the case under a script or a remote shell.
- The runtime authority loader names the input to fix, one refusal at a time, and every refusal links `mainnet/fleet-runtime-authority/README.md`.
- `bind` and `sign` no longer warn when the client is one of this host's proxy slots. A proxy slot counts like any other device since the network withdrew its 2026-11-19 notice. The validator test that a zero head hash scores nothing stays.
- `fleet status` compares the record with the manifest before it reads the binding's `FleetBound` block, so a foreign binding costs no read.

**How to Identify in New Upstream**: Check `fleetCommand` and the `recoverCliPanic` path in `miner/run.go`, and the stdout and stderr split in `miner/fleet_init.go`.

**Status**: On main after v2026.11.20-1103642930-sn. No release carries it yet.

---

## 49. Proxied UDP Accounting and Exit-Path Gate

**Purpose**: Count the UDP bytes a proxied slot carries, and run the proxied UDP refusals on the slot's real exit path.

**Files Modified**: `miner/bandwidth/wrap.go`, `miner/proxy_udp_egress.go`, `miner/h3_packet_conn.go`.

**Changes**:
- The bandwidth wrap counts a datagram dial's connection the way it counts stream dials. Connect's `PacketDial` now carries a proxied slot's UDP flows, so their bytes reach the total counters. Billable stays with the relay's own accounting.
- `providerSlotDialSettings` supplies `PacketDial`, which is `dialProxiedUdp` for a proxied slot. A newer connect sends a datagram dial of a proxied space to the owner's packet endpoint, so the gate's refusals (`no-relay`, `exit-mismatch`, `ipv6 destination`, the relay dial bound and the refusal counts) run on the exit path again.
- The tests build the nat settings the way the sdk does and dial through connect's `DialContext`.

**How to Identify in New Upstream**: Check `PacketDial` in `miner/bandwidth/wrap.go` and `dialProxiedUdp` in `miner/proxy_udp_egress.go`.

**Status**: On main after v2026.11.20-1103642930-sn. No release carries it yet.

---

## 50. IPv6 Pin of a Proxied Slot Without Host IPv6

**Purpose**: A proxied slot whose proxy has IPv6 egress runs an IPv6-pinned transport, so the platform records it dual-stack. The pin dials through the proxy, so the host needs no IPv6 path of its own.

**Files Modified**: `miner/proxy_v6_pin_controller.go`.

**Changes**:
- The controller no longer asks whether the host has an IPv6 path before it probes or pins a slot. The host recheck constant is gone.
- The sdk pin marks the pinned transport as dialing through a proxy, and connect then does not hold it for lack of a local IPv6 path.

**How to Identify in New Upstream**: Check `wantedWithLock` in `miner/proxy_v6_pin_controller.go` for the ledger verdict alone, with no host family check.

**Status**: On main after v2026.11.20-1103642930-sn. No release carries it yet.

---

## 51. IPv4 / IPv6 Traffic Split

**Purpose**: Report how much of the traffic a miner carries is IPv6, in the totals, the extender relay and `urnet-tools`.

**Files Added**: `miner/bandwidth/family_test.go`, `miner/family_split_test.go`, `miner/extender_traffic_test.go`, `miner/metrics_v6_retired_test.go`, `internal/urnettools/top_now_family_test.go`.

**Files Modified**: `miner/bandwidth/tracker.go`, `miner/control_report.go`, `miner/control_report_miner.go`, `miner/control_runtime.go`, `miner/extender_detail.go`, `miner/metrics_provider.go`, `miner/metrics_traffic.go`, `miner/metrics_persist.go`, `miner/provider_billing.go`, `internal/urnettools/`.

**Changes**:
- A socket wrapper credits an IPv6 peer to a v6 lane beside its base counter. The sdk packet readings fold the billable v6 share, and a per-direction sampler derives IPv4 from the base counter, so the split never goes negative.
- The node snapshot and the traffic reply carry the split, and `/metrics` adds `urnet_traffic_v6_bytes_total{kind,direction}`.
- `urnet_extender_carrier_bytes_total` and `urnet_extender_carrier_connections` gain a `family` label. A series without it stops, so a graph or alert needs `sum by (carrier, direction)` or `sum by (carrier)`.
- `urnet-tools top` shows `ipv4` and `ipv6` rows with shares on the main view and in the Extender box, and `urnet-tools extender status` prints the split.
- The IPv6 totals survive a proxy that leaves the pool, and a retired record keeps its IPv6 bytes at one index.

**How to Identify in New Upstream**: Check `urnet_traffic_v6_bytes_total` in `miner/metrics_traffic.go` and the `family` label in `miner/extender_detail.go`.

**Status**: On main after v2026.11.20-1103642930-sn. No release carries it yet.

---

## 52. Peer-to-Peer Source Control Keys

**Purpose**: Let an operator set, live, what happens to a frame on a direct peer-to-peer lane that names a source it should not, and export what happened.

**Files Added**: `miner/p2p_source_policy.go`, `miner/p2p_source_control_test.go`, `internal/urnettools/p2p_source_keys_test.go`.

**Files Modified**: `miner/control_socket.go`, `miner/control_state.go`, `miner/metrics_provider.go`, `miner/run.go`, `internal/urnettools/control_client.go`, `internal/urnettools/restore_delegate.go`, `go.mod`, `go.sum`.

**Changes**:
- `urnet-tools set p2p-forged-source-drop on|off` drops a frame that names the platform id or this client's own id before decode. It is on by default.
- `urnet-tools set p2p-source-binding off|count|drop` decides what happens to a frame on a lane bound to one peer that names a different source. `drop` is the default, `count` delivers the frame and counts it, and `off` stops both the count and the drop.
- Both keys apply live with no restart, survive a restart, and queue while the provider is stopped. The binding default is read from connect, so the miner cannot drift from the pin.
- `/metrics` carries `urnet_p2p_forged_source_drops_total{kind}` and `urnet_p2p_source_mismatch_total{mode,outcome}`. Both are in-process counters and are not persisted across restarts.

**How to Identify in New Upstream**: Check `p2p-source-binding` in `miner/control_state.go` and `urnet_p2p_source_mismatch_total` in `miner/metrics_provider.go`.

**Status**: On main after v2026.11.20-1103642930-sn. No release carries it yet.

---

## 53. OpenBSD Verification in CI

**Purpose**: Run the miner, `urnet-tools` and the OpenBSD-only tests on a real OpenBSD kernel.

**Files Added**: `.github/workflows/openbsd.yml`.

**Files Modified**: `.github/workflows/portable-core.yml`, `.github/workflows/freebsd.yml`, `internal/connectx/sysmem_test.go`, `internal/urnettools/lifecycle_cleanup_openbsd_test.go`.

**Changes**:
- The job cross-compiles the miner, `urnet-tools` and two test binaries on the runner, then runs them in a VM on OpenBSD 7.9 and 8.0. It installs the generated rc.d script, drives it through `rcctl`, checks that the runfile fields and the managed process match, and tests process discovery in both directions.
- `portable-core.yml` builds and vets `openbsd/amd64` and `openbsd/arm64`.
- The host memory test can require a readable total, which confirmed that `hw.physmem` reads as a 64-bit value on OpenBSD.
- The job stops on a failed installer syntax check, compares whole pids, and keys its concurrency group on the pull request ref. The cron cleanup test no longer depends on an external `printf`.

**How to Identify in New Upstream**: Check for `.github/workflows/openbsd.yml` and the `openbsd` entries in the `portable-core.yml` matrix.

**Status**: On main after v2026.11.20-1103642930-sn. No release carries it yet.

---

## 54. Proxies Heatmap Palette A, Styles and IPv6 Layer on Key h

**Purpose**: Make live proxies stand out from dead proxies by lightness as well as hue across every heatmap style, let the panel draw the pool in six styles, and add a session-only IPv6 capability layer on key `h`.

**Files Modified**: `internal/tui/theme.go`, `internal/urnettools/top_cmd.go`, `internal/urnettools/top_model.go`, `internal/urnettools/top_run.go`, `internal/urnettools/top_view.go`, `internal/urnettools/top_menu.go`, `internal/urnettools/top_settings.go`, `internal/urnettools/top_heatmap.go`, `miner/proxy_cells.go`, `miner/proxy_udp_check.go`, `miner/proxy_v6_pin_controller.go`, `docs/urnet-tools-go.md`, `CHANGELOG.md`.

**Files Added**: `internal/urnettools/top_heatmap_neon.go`, `internal/urnettools/top_heatmap_style.go`, `internal/urnettools/top_heatmap_dispatch.go`, `internal/urnettools/top_heatmap_aurora.go`, `internal/urnettools/top_heatmap_sonar.go`, `internal/urnettools/top_heatmap_locality.go`, `internal/urnettools/top_heatmap_blocks.go`, `internal/urnettools/top_heatmap_timeline.go`, `internal/tui/theme_heatmap_test.go`, `internal/tui/theme_neon_test.go`, `internal/urnettools/top_heatmap_ipv6_layer_test.go` (which also covers the palette A layer), `internal/urnettools/top_heatmap_style_test.go`, `internal/urnettools/top_heatmap_dispatch_test.go`, `internal/urnettools/top_heatmap_settings_test.go`, `miner/proxy_cells_ipv6_test.go`.

**Changes**:
- Added `tui.HeatmapPaletteDepth`, `tui.HeatmapPaletteFromEnv`, `tui.Depth`, `tui.DepthFromEnv` and the `neon` theme with its `Series*FG` curve colors. Palette A health layer: up UDP ok `#87FB67` (256 `119`, 16 `10`), up unchecked `#4C9A3A` (`71`, `2`), up no UDP `#EFF7BB` (`229`, `11`), connecting `#0099FF` (`33`, `12`), dropped `#007ACC` (`32`, `6`), parked `#4B5563` (`240`, dim on 16) and dead `#1C232B` (`235`, `8`). Mono, ASCII, colorblind and `NO_COLOR` keep their existing rendering.
- Bound key `h` to switch the Proxies heatmap between the health layer and an IPv6 layer. The layer is session-only, names itself in the panel title, and replaces the legend with IPv6 `yes`/`no`/`unknown`/`not probed` counts plus the UDP split. IPv6 colors: yes UDP ok `#0099FF` (`33`, `12`), yes unchecked `#2F6F9F` (`25`, `4`), yes no UDP `#EFF7BB` (`229`, `11`), no `#5B6674` (`242`, `7`), unknown `#16324D` (`17`, `6`), dead `#1C232B` (`235`, `8`).
- Added six selectable heatmap styles behind `drawProxyHeatmap`, chosen in the `m` menu and saved as `proxy.heatmap_style`: Glow (unchanged default grid), Aurora, Sonar, Locality, Blocks and Timeline.
- Aurora retains the worst non-Dead survivor state when suppressing a minority Dead count. Blocks partitions dense groups across tiles and keeps every represented proxy available for details.
- `proxy_cell_detail` now carries `udp`, `tcp_exit`, `udp_exit` and `ipv6` per proxy, read from the existing UDP check store and the IPv6 pin ledger. The reporting path starts no check and no probe, and no slot or extender behavior changed. The IPv6 exit address is absent because the pin ledger records a verdict, not an exit.

**How to Identify in New Upstream**: Look for `HeatmapPaletteDepth` and `NeonThemeDepth` in `internal/tui/theme.go`, `heatmapStyles` and `drawProxyHeatmap` in `internal/urnettools`, `proxyHeatmapIPv6` in the top model, and `proxyCellCheckDetail` in `miner/proxy_cells.go`.

**Status**: Shipped, pending next tagged release.

## Proxy heatmap popup refresh and stale-hit cleanup

- Popups request new proxy details when the proxy group under the pointer changes.
- Clear rendered-cell hit mappings when proxy data is cleared or the selected provider changes.

## 55. Client-Limit Refusal, Provide-Intent Fallback and the Unresolved Allocation Marker

**Purpose**: Report a registration refused for the network's client allowance as what it is instead of a custody fault, let a refused provider install still create one client, and stop a lost reply from producing a second client.

**Files Modified**: `clientauth/registration.go`, `clientauth/fresh_registration.go`, `clientauth/provider_key.go`, `clientauth/fresh_registration_test.go`, `miner/provider_registration.go`, `miner/provider_diagnostics.go`, `miner/metrics_errors.go`, `miner/network_token_renewal_test.go`, `miner/PROVIDER-REGISTRATION.md`, `CHANGELOG.md`, `releases/next-2026-12.md`.

**Files Added**: `clientauth/provider_registration_client_limit_test.go`, `miner/provider_allocation_unresolved_test.go`.

**Changes**:
- `RegistrationRefusedError` carries the server's own sentence beside the closed code, and `IsClientLimitRefused` and `RegistrationRefusalMessage` expose it. `Error()` still prints only the closed code.
- A refusal for the network's client allowance reports `client_limit_refused` with the limit named, instead of `startup_recovery_required` with custody guidance.
- A provider slot with creation authority and no retained identity whose durable versioned registration is refused with `client_limit` falls back once to the legacy provide-intent mint. The versioned request cannot declare provide intent, so the server judged the install as an ordinary device; the fallback is exempt. A refusal binds nothing, so one slot still ends with one client.
- The guarded fallback writes `<credential>.registration.allocation` before its request. A completed refusal, a completed mint and a rejected network sign-in remove it; every other outcome leaves it, and later starts refuse to create with `client_allocation_unresolved` instead of minting again. A start with hot restart off neither reads nor writes the marker. A completed mint reports its identity outcome to the observer.
- `client_limit_refused` and `client_allocation_unresolved` are required diagnostic records: they are written to stderr when the diagnostic destination is refused.

**Impact**: An operator is not sent after an intact key, a provider install is not blocked by the allowance, and a lost allocation reply cannot produce two clients for one slot.

**How to Identify in New Upstream**: Search for `IsClientLimitRefused`, `IsClientAllocationUnresolved`, `unresolvedAllocationName`, `providerClientAllocationUnresolved` and `client_limit_refused`.

**Status**: Shipped, pending next tagged release.

## 56. Proxy Subcommand Exit Codes, Fleet Runtime Refusals and the Troubleshooting Guide

**Purpose**: Keep the supervisor exit contract to the provider runtime, name both runtimes when a mainnet fleet command refuses an authority document for the wrong one, and rebuild the operator documentation around symptoms.

**Files Modified**: `miner/proxy_manager_commands.go`, `miner/fleet_mainnet_runtime.go`, `miner/fleet_runtime_catalog.go`, `miner/fleet_cli_refusal_test.go`, `miner/fleet_mainnet_admission_test.go`, `miner/fleet_runtime_catalog_test.go`, `docs/Troubleshooting.md`, `mainnet/fleet-runtime-authority/README.md`, `miner/FLEET-MAINNET-RUNTIME.md`, `docs/Bittensor-Fleet.md`, `docs/Bittensor-Head-Tier.md`, `docs/Bittensor-Operations.md`, `docs/Bittensor-Quick-Start.md`, `docs/Bittensor-Hotkey-Delegation.md`, `docs/Bittensor-Claim-Daemons.md`, `docs/Bittensor-Glossary.md`, `docs/Log-Message-Reference.md`, `CHANGELOG.md`, `releases/next-2026-12.md`.

**Files Added**: `miner/exit_codes_test.go`.

**Changes**:
- `proxy remove-source` exits 83, not 75, when it cannot take the proxy lock. 75 and 78 stay the supervisor contract (a planned restart or a rejected sign-in, and an expired or invalid token), and only the provider runtime produces them. A test fails if any other exit path uses 3, 75, 78 or 79.
- A mainnet fleet command that refuses a runtime authority document for a runtime the document does not name reports the document's runtimes and the chain's runtime, then asks for the document for the chain's runtime with the path and SHA-256 flags. A document that matches the chain but that this build cannot consume asks for a newer build. A document whose bytes, digest or fields are wrong keeps its file error, and a testnet manifest keeps its own words.
- `docs/Troubleshooting.md` is rebuilt around a symptom index, with the exit code table corrected per command. The Bittensor pages are corrected against the code and the live chain.

**Impact**: An operator script can no longer read a proxy lock failure as a restart request, a mainnet fleet refusal says which runtime to fetch or that a newer build is needed, and troubleshooting starts from the symptom.

**How to Identify in New Upstream**: Search for the `83` in `proxyRemoveSource`, `fleetRuntimeDocumentMismatchError` and `fleetRuntimeBuildUnsupportedError`.

**Status**: Shipped, pending next tagged release.

---

## 57. Extender Lifetime Byte Tally and the Bytes Page Extender Block

**Purpose**: The extender counted relayed bytes in memory, so every restart started at zero. The miner now saves what each carrier relayed, split by IPv4 and IPv6, so an operator who runs the extender role can read lifetime totals.

**Files Added**: `miner/extender_bytes_tally.go`, `miner/extender_tally_corrupt.go`, `internal/urnettools/top_page_bytes_extender.go`, `internal/urnettools/top_sample_clock.go`.

**Files Modified**: `miner/extender_detail.go`, `internal/urnettools/top_model.go`, `internal/urnettools/top_view.go`.

**Changes**:
- The miner writes `extender_bytes_tally.json` in its state directory with in and out bytes per carrier and the IPv4 and IPv6 split. A counter that restarts counts from zero on its own. A save holds its lock from the snapshot to the write, so an older save cannot overwrite a newer one.
- A tally file that cannot be parsed is moved to `extender_bytes_tally.json.corrupt` and logged, and a new tally starts.
- The Bytes page shows the total relayed, the rate now, one stacked IPv4 and IPv6 bar, and one row per port. Key `e` switches between the lifetime count and the count since the miner started.
- `top` dates each graph sample by the provider's own sample count and uses a monotonic clock for rates, so a wall clock step no longer bends them.

**Impact**: Lifetime relayed bytes survive restarts and updates.

**How to Identify in New Upstream**: Search for `extenderBytesTallyFileName` in `miner/extender_bytes_tally.go`.

**Status**: Shipped, pending next tagged release.
