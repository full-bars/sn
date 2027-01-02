# urnet-tools (Go): Provider-Aware Operations

> Applies to v2026 releases. The legacy shell tool (POSIX `Provider_Install_Linux.sh` plus Windows `urnet-tools.ps1`) is replaced by a single provider-aware Go binary. Subcommand names and usage are preserved and expanded. What changed is **how the tool decides which provider it operates on**.

## Why this exists

The legacy `urnet-tools` resolved its target from a hardcoded path (`$HOME/.local/share/urnetwork-provider`) with zero awareness that other providers exist on the box. On a multi-provider machine it could act on the **wrong provider entirely**. The Go rewrite makes the tool's single most important guarantee structural: **it never guesses which provider you mean.**

## The two binaries

| Binary | What it manages |
|---|---|
| `urnet-tools` | Process/systemd providers (`--proxy_file`, internal config, systemd units) |
| `urnet-docker` | Docker-deployed providers (discovers containers, delegates via `docker exec`) |

Both are cross-compiled from one Go source. The shell/PowerShell drift is gone.

---

## Command Reference

### Core and Lifecycle Commands

| Command | What it does |
|---|---|
| `providers` (`list`, `ps`) | List providers. Your own OS user's by default, or all providers on the box with `--all` (JWT identities, systemd units, state dirs). |
| `status [target]` | Show detailed status. On Linux it shows a live `systemctl status` view; on Windows/macOS it renders a styled panel. The live block's pressure row prints the provider's one-sentence pressure summary (the `summary` from `~/.urnetwork/pressure_status`) when the provider writes it; older providers show the bare score. When the auth backoff streak is non-zero it also prints an `Auth` line with the failure count and the next attempt. |
| `start [target]` | Start provider service/process. |
| `stop [target]` | Stop provider service/process. |
| `restart [target]` | Restart provider service/process. |
| `reinstall [target]` | Cleanly reinstall the provider binary (delegates to the latest updater). |
| `uninstall [target]` | Uninstall provider, unit files, and optional state. Confirm-gated. |
| `update [target]` | Update provider to the latest release (or `--tag <version>`). Digest-verified. When the release has a signature, it is checked too, and a release with no signature only gives a warning. It never goes back to an older version; use `--tag` to choose one. See [RELEASE_SIGNATURES.md](https://github.com/full-bars/sn/blob/main/docs/RELEASE_SIGNATURES.md). |
| `auto-update daily\|weekly\|monthly\|off [target]` | Schedule `update` to run unattended. Under systemd it writes `<unit>-update.timer` (weekly is `Sun *-*-* 00:00:00 UTC`, with `Persistent=true`) whose `Unit=` is `<unit>-update.service`, a oneshot that runs `urnet-tools update -y --unit <unit>`; the service is written when it is missing or does not run an update, and a timer that still names the provider unit is rewritten to name the updater. For a provider in another user's systemd manager the service runs as that user, so the command fails naming the user and the path when no copy of the tool is executable through every directory on its path. On Windows it creates the `urnetwork-update` scheduled task running `urnet-tools.exe update -f`, and `off` deletes it: a task that does not exist is a no-op, any other `schtasks` failure is returned. OpenRC and FreeBSD use cron instead, described on their own pages. |
| `hotswap` (`hot-swap`) | Zero-downtime in-process binary reload: hands the live service to a verified candidate with no restart. |
| `self-update` (`selfupdate`) | Update the tool binary itself without touching running providers. |
| `logs [target] [N]` (also `urlogs`) | Stream provider logs (N lines). RAMLOGS-aware. The ramlog and file views use a native follower, so they work on Windows (no `tail` needed) and wherever `tail` is missing. It prints the last N lines and then follows. If the log is rotated or replaced it finishes the old file and follows the new one from its start, and a truncated log is followed from its start. |
| `diag [--profile] [--share]` | Capture a running provider's diagnostic bundle over the owner-only control socket. The default is light: goroutines, heap profile, verdict and text evidence. It forces no garbage collection and takes no CPU profile. `--profile` also forces a garbage collection and takes a 30 second CPU profile. `--share` also writes one redacted archive, `<timestamp>-share.tar.gz`, that is safe to send. Bundles go to `<state dir>/diag/`. See [Capture diagnostics](https://github.com/full-bars/sn/wiki/Capture-Diagnostics). |
| `extender [status\|setup\|on\|off\|secrets\|private]` | Show or toggle the extender role, which relays censored clients over TCP 443 (required), UDP 443 and UDP 4053. It is on by default and earns no payout. `status` shows the extender state. `setup` checks port 443, bind rights and the firewall, and asks before it changes anything. `on` or `enable` and `off` or `disable` apply the setting and save it for later starts. In Docker, read the extender lines with `docker logs <container> \| grep 🌉` and set `URNETWORK_EXTENDER=off` to disable it. |
| `top [target] [--interval D] [--no-mouse] [--copy] [--plain] [--style split\|blend]` (also `urtop`) | Live full-screen view of one provider: throughput graphs, clients, proxy pool, memory and recent events. Read-only. Press `?` for keys, `q` to quit. Needs an interactive terminal; use `status` in scripts. `--style` picks the dashboard layout for this run: `split` (default) or `blend`. An unknown name is an error. Press `V` to cycle the layouts. The `V` choice is saved. `--copy` writes the screen to `~/.local/state/urnet-tools/top-<time>.txt` and prints it to stdout on exit; `--plain` turns the box characters into `+ - \|` for pasting. Press `c` to copy the current screen instead: top tries a local clipboard tool (`pbcopy`, `clip.exe` under WSL, `wl-copy`, `xclip` or `xsel`) and then an OSC 52 terminal sequence, and falls back to the same state-dir file when neither takes it. The footer says which method took the text or where the file went; a terminal copy is reported as sent, not confirmed, because OSC 52 has no reply. The Events panel shows relative times (`12m ago`), severity icons and collapsed repeats (`x12`). It also lists what an operator changed on the provider, such as a `set` or `clear`, a `proxy trim`, a hot swap or a shutdown request, and a failed change shows as a warning. A setting value appears only when it is short and plain (`on`, `off`, a number), so a proxy URL never shows; the graphs cover the provider's ten minutes or top's own binned `1h` and `24h` windows; press `t` to cycle graph history, `o` for the provider overview, and `a`, `i`, or `v` for alerts, resource gauges, or carriers. Press `]` or `[` (or `PageDown`, `PageUp`, or a digit) to move between pages, and `p` to hide or show the page tabs. Drag panel dividers to resize them; `M` toggles mouse reporting. The Now box groups the rates under `RATE`, with `now`, `1m` and `5m` columns, and the byte totals under `BYTES`, with `session` and `lifetime` columns. When the panel has three rows to spare, a `peak/s` block lists the highest billable and total rates since top started, each as a live peak and as one and five minute peak from the provider's own averages. An average peak counts only after its window has been watched in full, so a fresh start shows `-` until then. The peaks live in memory and reset with the process. When the provider reports the IPv4 / IPv6 split, a `family` line shows each family's share of the billable rate. The Now title names the effective H3 mode when the provider reports one. The lifetime column shows the saved totals from the provider store, and a missing figure shows `-`. The family line drops out first on a short terminal. |
| `version` (`--version`, `-v`) | Print stamped binary version and build metadata. |

### Provider and Session Commands

| Command | What it does |
|---|---|
| `auth <code> [target] [-f]` | Authenticate provider with an auth code. `-f` forces overwrite of an existing JWT. Drops privileges to run as target user when called by root. |
| `direct [on\|off\|status] [target]` | Toggle or report direct/local IP providing state. Takes effect immediately via reload. Available across `provider`, `urnet-tools`, and `urnet-docker`. |
| `show-ip [on\|off\|status] [target]` | Writes or removes the `~/.urnetwork/disable_ip_autodetect` marker. Renamed from `ip-detect`, which is kept as an alias. The miner does not read the marker, so in this line it changes no label and no address the miner reports. See [Node-Identity](https://github.com/full-bars/sn/wiki/Node-Identity). |
| `sn-status [--json] [target]` | Query and display mining and node telemetry: global rank, tier eligibility, net bandwidth provided, paying coldkey with its source (`Coldkey source`, from the wallet consent when one exists), current epoch blocks, and finalized epoch pool payout share. `provider sn-status` also prints `Claimable From`, the estimated date of the current epoch's payout, only when the epoch route has an rpc url, the block read works and the estimated date is still ahead. Available across `urnet-tools`, `urnet-docker`, and `provider`. |
| `usage [graphs\|graph <view>] [target]` | Display traffic and billing accounting: billable relay bytes vs control-plane protocol overhead, with rolling time-series summaries. |
| `usage direct [graphs\|graph <view>] [target]` | Show the same usage cards or graphs for the direct transport. Direct tracking begins with the first snapshot written by a provider version that supports it. Windows that begin earlier show the tracked start time. |
| `choose-network <api> <connect> [target]` | Point provider to custom API and WebSocket signaling endpoints. Use `--reset` to restore the default endpoints. |
| `fast-auth [on\|off\|status] [target]` | Toggle or check `~/.urnetwork/fast_auth` marker to bypass the auth rate limiter. Confirm-gated. |
| `set [help \| <key> <val> \| <key> off \| <key>] [target]` | Get, set, or clear runtime provider state overrides (`extender`, `extender-tcp443`, `extender-udp443`, `extender-udp4053`, `identity-self-heal`, `extender-udp53`, `node-name`, `fast-auth`, `self-heal`, `proxy-url-max`, `proxy-url-refresh`, `cleanup-scope`, `cleanup-interval`, `hot-restart`, `oom-cap`, `mem-shed`, `metrics-proxy-series`, `metrics-cache-seconds`, `smart-dialer`, `h3-datagram`, `h3-datagram-send`, `tls-hello`, `platform-auth`, `dns-backup`, `h3`, `platform-auth`, `p2p-source-binding`, `p2p-forged-source-drop`, `gomemlimit`, `gogc`, `log-level`, `profile`, `ramlogs`, `metrics`, `metrics-listen`, `baseline`, `pprof`, `proxy-audit`). Sent live over the provider control socket, or queued to `pending_overrides.json` if the provider is stopped. Confirm-gated. |
| `set pprof [on\|off\|<ip:port>]` | Turn the loopback pprof diagnostics on or off, or move them to another loopback address. The default is on at `127.0.0.1:6060`. Applies live, no restart. See Troubleshooting, "Inspecting a stuck or heavy miner". |
| `set p2p-source-binding [off\|count\|drop]` | Show or set what to do with a frame that arrives on a peer-to-peer lane bound to one peer while naming a different source. `drop` is the default in this build, because the lane carries only its adjacent peer's frames. `count` delivers the frame and counts it, for a node that wants to measure before it enforces, and `off` counts nothing and never drops by this rule. The mode alone does not guarantee delivery: a plaintext frame can still be rejected where encryption is required, and a frame that names the platform or this client is still dropped by `p2p-forged-source-drop`. Live and persisted. Counted in `urnet_p2p_source_mismatch_total{mode,outcome}`, see [Monitoring](https://github.com/full-bars/sn/wiki/Monitoring#metrics-for-peer-to-peer-source-checks). |
| `set p2p-forged-source-drop [on\|off]` | Show or set whether a frame on a direct peer-to-peer lane that names the platform id or this client's own id is dropped before decode. On by default, and `off` is the kill switch. It does not change `p2p-source-binding`, so with `drop` set a frame that is not the bound peer is still dropped. Live and persisted. Counted in `urnet_p2p_forged_source_drops_total{kind}`. |
| `extender secrets [status\|set\|clear]` | Make this extender private with one or more shared secrets, read from stdin or `--from-file` (never argv), and save them in the provider state directory (mode 0600). A private extender refuses requests without a matching signature and skips public activation, discovery and gossip, the feed service and the WebRTC answerer. `clear` returns the extender to open mode. Restart the provider to apply a change. Status prints counts and sources only. |
| `extender private [status\|set <address>\|clear]` | Point the provider at a private extender by IP address and shared secret (secret read from stdin or `--from-file`); the address is an IP, not a host name. `clear` returns to normal discovery. Restart the provider to apply a change. Status prints addresses and sources only. |
| `set platform-auth [default\|on\|off]` | Post-quantum check of the platform's own servers. `default`: check, count and warn, never refuse. `on`: refuse a connection that fails the check, so the provider can go offline when the check cannot pass. `off`: check nothing. Applies live. See `platform_auth` in Configuration.md. |
| `set dns-backup [on\|off]` | Ask the backup DoH servers when the default servers do not answer. Default: `on`. `off` turns them off without a restart. Each server asked learns the names. See `dns_backup` in Configuration.md. |
| `set log-level [quiet\|normal]` | Show or set the log level. `quiet` hides the per-request and per-contract lines and writes a `[health][backend]` summary. Errors and state changes stay. Live and saved. Starts at `URNETWORK_LOG_LEVEL` (default `normal`) until set. We do not recommend `quiet` while you are troubleshooting. It hides lines that can help find the problem. Run `set log-level normal` first. See [Configuration](https://github.com/full-bars/sn/blob/main/docs/Configuration.md#log-level). |
| `set identity-self-heal [on\|off]` | Show or set whether a client identity that the platform removed is replaced automatically. On by default. Applies to running slots. Same-ID renewal continues when it is off. Set `URNETWORK_IDENTITY_SELF_HEAL=0` to keep it off at startup. |
| `fleet wallet set\|check\|status\|clear` | Manage the optional payout wallet check for Top 200 auto-signing. `set` asks for the wallet address and saves only a salted hash, mode 0600. `check` tests an address against the check or the pin. `clear` removes the check. A device that does not match the check stops signing. See [TOP200-ONE-TAP.md](https://github.com/full-bars/sn/blob/main/docs/TOP200-ONE-TAP.md). |
| `unset <key> [target]` | Clear a runtime setting so the unit and code default apply again. Use it where `off` is a value (`platform-auth`, `tls-hello`, `h3`, `baseline`, `oom-cap`, `mem-shed`, `dns-backup`). Live over the control socket (the restart-only keys `profile` and `ramlogs` take effect after a restart), or a queued clear when the provider is stopped. Confirm-gated. |
| `rename <name> [target]` | Alias for `set node-name <name>`. The miner persists the value but never reports it, so this changes nothing in this line. Use `off` to clear. See [Node-Identity](https://github.com/full-bars/sn/wiki/Node-Identity). |
| `session save <file> [target]` | Export an encrypted identity bundle (AES-256-GCM) of provider JWT identity and state. Prompts for passphrase. |
| `session load <file> [target] [--allow-different-account]` | Decrypt and load an identity bundle into the provider. Automatically backs up current state first. Verifies account identity unless bypassed. |
| `self-heal [on\|off\|status] [target]` | Toggle or query the resource-pressure self-healing monitor (`~/.urnetwork/proxy_self_heal`). |
| `default [set <target> \| show \| clear]` | Persist, inspect, or clear the default provider target for the current user. |

#### OpenRC (Alpine) command parity

On a host where OpenRC is the running init system, the lifecycle commands (`start`, `stop`, `restart`, `auto-start`, `auto-update`, `logs`, `status`, `uninstall`) act on the installer's `urnetwork` service. The command table, the multi-provider selector rules and the root requirement are on the [Alpine Linux (OpenRC)](https://github.com/full-bars/sn/wiki/OpenRC#command-parity-with-urnet-tools) page.

### Proxy Management Commands

| Command | What it does |
|---|---|
| `proxy add <file\|url> [target]` | Merge proxies from text file (`host:port[:user:pass]`) or live URL. Supports paths with `~`, URLs (auto-routed to `add-source`), and flags (`--file=`, `--proxy_file=`, `--url=`). |
| `proxy paste [target]` | Stream raw proxies from stdin or a pipe without creating host files. Auto-detects formats and URLs. |
| `proxy clear [target]` | Remove all proxies and URL sources. Confirm-gated (`-f` bypasses the prompt). |
| `proxy remove [addresses...] [target]` | Remove specific proxies or patterns. Use `--match=<pattern>` for host substring matches, or `--all` for a complete wipe. |
| `proxy trim [<N>] [target] [--preview]` | With `<N>`, set a persistent hard cap of `<N>` running proxies, shedding the worst A-F reachability graded proxies first. `proxy trim off` clears the cap. With no argument it reports the current cap, the configured pool size and how many proxies the cap is holding back. |
| `proxy refresh [target] [--force]` | Reload the proxy list into the running provider without restarting. `--force` bypasses the warmup lockout. |
| `proxy add-source <url> [target]` | Add a live URL proxy source. Fetched and probed immediately. |
| `proxy remove-source <url> [target]` | Remove a URL proxy source. |
| `proxy ids [target]` | Show the `client_id` the platform assigned to each proxy, including the `direct` transport. Read from the provider's local client-JWT store. The bearer tokens themselves are never printed. |
| `proxy health [target]` | Display live health state (Up, Down, Dropped, Never up). |
| `proxy doctor [target] [--json] [--dry-run] [--test-all]` | Says in plain words why proxies are missing or earn nothing, and what to do next. The first line is the verdict. Below it are the warnings, the billable traffic of the up proxies, what the platform says about the idle ones, the held-proxy tests, and the local details (caps, proxies not running, proxies not up). It changes no setting and stops no proxy. It tests held proxies through the proxy itself: TCP connect, SOCKS5 handshake and auth, DNS through the proxy, and three small HTTP GETs with timing. 20 or fewer held proxies are all tested; more than 20 are sampled at random across sources (10 percent, at least 20 and at most 50), and `--test-all` tests every held proxy. In a terminal it may ask the platform about idle proxies and save the answers for 6 hours. It does not ask again for 5 minutes. `--dry-run` asks the platform nothing, tests no held proxy and saves nothing. Exit code 0 means no warnings, 2 means warnings (the running pool is below the target, an enforced memory cap is standing, proxies are held or shed, or a cap file is corrupt), and 1 means the state could not be read. `--json` lists every proxy, includes the held-proxy test results and asks the platform nothing. |
| `proxy traffic [target]` | Display bandwidth, billable traffic, and active NAT sessions per proxy. |
| `proxy remove-dead [target]` | Interactively prune never-up, inactive (including proxies down for 7 days or more), and degraded proxies. Accepts `--degraded=<duration>` (default `24h` when bare `--degraded` is passed) and honors `--preview` / `--dry-run`. Removed proxies leave `proxy.state` at once, while load-shed proxies keep their entry. |
| `summary [target]` | Fleet-style summary of proxy counts by source (url, file, internal). Top-level command, not a `proxy` subcommand. |

Exclusion uses `proxy remove --match=<pattern>`. Matching removes proxies and persists the pattern so future URL refreshes skip them. There is no `proxy exclude` subcommand.

### System and Performance Tuning

| Command | What it does |
|---|---|
| `auto [on\|off]` | Enable or disable the Smart Auto hardware profile. |
| `optimize [-f]` | Tune kernel parameters (conntrack, socket buffers, port ranges, BBR). Platform-aware. Self-elevates to root when needed, applies live and persists atomically, or rolls back. |
| `eco [on\|off]` | Enable or disable the Eco profile (RAM-constrained hosts). |
| `turbo [v4\|v8\|off]` | Enable Turbo V4 or Turbo V8 high-throughput modes. |
| `ramlogs [on\|off]` | Enable or disable RAM-disk logging (`/dev/shm`). |
| `profile [name]` | Show or set the memory and GC tuning profile (`auto`, `turbo-v4`, `turbo-v8`, `eco`, `lowmem`; `v4` and `v8` are accepted aliases). With no argument, prints the current profile and what each one is for. |
| `metrics [status\|on\|off\|listen <ip:port\|auto>]` | Show where the Prometheus `/metrics` endpoint listens and the address to scrape, turn it on or off, or choose its listen address. Live, no restart, persisted. See [Monitoring](https://github.com/full-bars/sn/wiki/Monitoring). |

### Configuration and Introspection

| Command | What it does |
|---|---|
| `config [--json]` | Show every provider setting with the source it came from (`socket`, `env`, `pending`, `legacy`, `default`). This is what the provider actually believes. |
| `set <key> <value>` | Set a runtime setting over the control socket. Queued to `pending_overrides.json` when the provider is down. |
| `set <key>` | Show one setting's current value. Reads are not logged at the provider, because `status` polls them on every invocation. |
| `set <key> off` | Turn a setting off. Same queueing behavior. For switches such as `tls-hello`, `h3`, `baseline`, `oom-cap`, `mem-shed` and `dns-backup`, `off` is a value, not a clear. Use `unset` to clear it. |
| `unset <key>` | Clear a runtime setting so the provider follows its unit and code default again, including the keys where `off` is a value. Applies live over the socket (the restart-only keys `profile` and `ramlogs` take effect after a restart), or queues a clear for the next start when the provider is stopped. Confirm-gated. |
| `get <key>` | Show one setting with where the answer came from: the live socket, `(queued)` in `pending_overrides.json`, `(stored)` in `provider_state.json`, or the startup default. |
| `history [limit]` | Show the provider's command audit trail from its 1000-entry circular ring, now including lifecycle events (start, hotswap, shutdown) alongside `set`/`clear` changes. |
| `dashboard` | Rich terminal status panel: state indicators, active settings, proxy sources, restart warnings. Aliases `dash`, `panel`. |

---

## When the service fails

On Linux with systemd, `start`, `restart` and `status` add two lines when systemd reports that the provider service is failing. `update` adds them only when the update fails, under the line `the provider service is also failing:`, because the update may have failed for another reason. `top` puts the same two lines in its events panel when the provider does not answer. `status --json` does not add them.

```
why: The provider file can't run on this machine (203/EXEC).
next: run the installer again to download a fresh copy.
```

Each command checks the service once and does not wait. A provider that dies after the command returns is not reported by that command. Run `urnet-tools status` later to check. It also checks once, so it shows no failure if the provider happens to be running at that moment.

The reason comes from what `systemctl show` reports and from the exit code of `systemctl`. The provider log is not read. A result with no plain wording is shown as systemd reports it, with the command that reads the log. OpenRC, FreeBSD, OpenBSD, macOS and Windows show the same output as before.

## Docker top

`urnet-docker top [container]` opens the dashboard in the selected running container. It needs an interactive terminal and an image that includes the Go dashboard. The image keeps the existing shell tool for other Docker commands. Update and recreate an older image if the dashboard executable is missing.

The dashboard uses the writable `/root/.urnetwork` mount for its settings when that mount is present. Use a named volume or a bind mount and reuse it when recreating the container. An anonymous volume is not automatically reused. Without a writable state mount, settings remain in the container and can be lost on recreation. Terminal colors follow `TERM` and `COLORTERM` when they are set on the host. Container network interfaces describe the container namespace, not necessarily the host network.

## Pages and the Transports page

`urnet-tools top` groups its screens into pages. The strip under the header lists them and marks the one on screen:

```
[1 Overview] [2 Lanes] [3 Gauges] [4 Traffic] [5 Billable] [6 Total] [7 Transports] [8 IPv4 / IPv6] [9 Bytes] [0 Host]
```

Press `]` or `[`, or `PageDown` and `PageUp`, to move between pages. Number keys `1` through `9` and `0` go straight to their pages. The number is the position of the page among the pages on offer, so a page that is left out of the strip shifts the numbers after it, and the tenth page is `0`. A click on a strip tab does the same, and `b` opens the Bytes page directly. Press `h` to toggle the Proxies heatmap between the health layer and the IPv6 layer, and `x` to toggle the three linked maps view (health, IPv6 capability and UDP side by side). The `m` menu's `Heatmap view` row picks health, IPv6 layer, linked maps or probe coverage and saves that choice. The strip is on by default and `p` hides it or shows it again. A hidden strip gives its row back to the page. Page 1 keeps the dashboard that earlier versions drew. The Remote page is now called Traffic and the System page is now called Host. Their page ids and settings keep the old names.

The Lanes page and the Gauges page are described in their own sections below.

The Traffic page is the mirrored transfer chart on a screen of its own. `r` puts the same chart under the throughput graphs on page 1, in a thirteen row panel that only appears when the graph band can hold it next to both throughput graphs. Billable traffic draws above the center line and total traffic below it, as a smoothed curve with a stippled fill and the peak of each half labelled where it happened. The corner figures show the mean of the newest samples for each direction, and the chart follows the same `w` / `W` time scale as the throughput graphs, capped at the ten minutes the provider's ring holds. Sn has no separate upload and download counters or packet counters, so the chart draws the two byte curves it has; the renderer takes more series per half for the line that reports them. The page is left out of the strip until the provider has answered with history.

The Billable and Total pages draw billable and total traffic by direction, with upload above the center line and download below it. They reuse the Traffic renderer, so the legends, corner averages and peak labels are the same. Upload is tx, the bytes the provider sent away from the client, and download is rx, the bytes it received toward the client. Sn reports no packet counters, so both pages draw byte curves only. Each page is left out of the strip until the provider sends the per-direction block.

Page 1's throughput graphs draw as a mirrored cube-root trace, so a short burst does not flatten the rest of the window. The legend in the box border names the cube-root scale and marks the peak. The axis stays steady while the peak holds, and it comes back down only after the peak has stayed low for a while.

Press `w` and `W` to step the graph time scale through `10s`, `1m`, `5m` and `15m`. The scale starts at `1m`, and every level fills the plot from edge to edge whatever the terminal width and the refresh rate. A young window grows in from the right and its title says how much it covers, such as `Billable, 15m (collecting 37s)`, so the graph never claims a span it does not have. The footer names the level (`w zoom 1m`), a click on a graph title steps it on, and the choice is saved as `graph.window` in `top.conf`. The older live zoom, the last 15 seconds at the poll rate, moved to `z` and `Z`.

The Transports page (page 7) draws the share of the window's traffic that each transport carried, in the shape of the client app's transport bar:

```
last 60s
▌████████████████████████████████████████████████████████████████████████████▐

● H3 60%   ● H1 30%   ● H1+ 9%   ● whodis 1%

unused ○ whodis pump

transport      share                                               rate  conns
H3               60%                                          1.0 MiB/s
H1               30%                                        512.0 KiB/s     20
H1+               9%                                        153.6 KiB/s      5
whodis            1%                                         17.1 KiB/s
whodis pump   unused                                              0 B/s
H1 connections: 25, of them 5 on the H1+ carrier (20%)
```

The window is 60 seconds. The page differences the newest transport counters against the newest reading a window back; a session shorter than a window uses the oldest reading it has, so the bar is live from the second poll and the caption names the span it covers.

The bar is one row across the content width. Each kind takes a run of cells in proportion to the bytes it carried, by the largest remainder, so the runs add up to exactly the bar width and every kind that carried traffic keeps at least one cell. H1 and H1+ are separate carriers and separate segments. The colors are green for H3, light blue for H1, the URnetwork blue for H1+, pink for WhoDis and yellow for its pump. The mono and ASCII themes draw the bar in `#` cells and use `*` and `o` for the markers.

The legend gives the whole percent of each kind that carried traffic, and a kind under one percent is shown as `<1%` rather than rounded to zero. The footer lists every kind the provider runs that carried nothing, with a hollow marker, so a kind that sat out is not read as a zero share. A window with no traffic at all says `idle` and lists every kind in the footer. The caption also names the effective H3 mode when the provider reports it.

Above 78 columns, the table adds up to six detail columns, with one value per kind that the provider reports, when the width has room for them. They are `attempts` and `failures` per minute over the window, `last error`, `next retry`, `oldest session` (the age of the kind's oldest open session) and `datagram RX drops` per minute. A column with no value is left out. As the width shrinks, the rightmost columns go first. A counter shows its total with `since start` when the window has no earlier reading or the counter went down. `last error` shows the class, with the stage in front when the provider sends one. `next retry` reads `<1s` for a retry due in under a second. The miner reports these details for H1, H1+, H3, DNS and the DNS pump when available. H1 connection counts and upgrade outcomes sum across the direct slot and proxy slots, and the upgrade outcomes keep their totals when a slot stops. The oldest session and next retry use the earliest time across slots, and a retry that is already due is left out. H1 and H1+ share one dial retry loop, so the retry time belongs to H1.

Below the table, the page lists the end-to-end handshake counts the provider has kept since start, under `E2E handshake since start`. The block has attempts, TLS ok and TLS failed, identity verified and identity failed, PQE and no-PQE sessions, and up to eight TLS curves, most frequent first. Until the first full window, the page draws the detail table and this block without the bar. The miner emits process-wide handshake counts while a provider device is running. A provider that sends no handshake counts leaves the block out.

The page reads the `transports` block of the control socket's `traffic` reply. Each kind carries `bytes_tx`, `bytes_rx`, `frames_tx`, `frames_rx` and `up`, plus whichever of `attempts`, `failures`, `last_error_class`, `oldest_session_ms`, `next_retry_ms` and `datagram_drops` the provider reports. The reader also accepts `last_error_stage` for an H3 setup error. H1 is split into `h1_websocket` and `h1_plus`, both are always present, and a kind the provider never ran is left out. `h1_plus` carries no `next_retry_ms`, because both H1 carriers share one dial retry loop and the retry belongs to `h1_websocket`. The snapshot's `sessions.handshake` block carries the handshake counts and curves.

A provider that predates the transport block sends none. The page says `no transport data yet` and names what brings the data in; it fills in when the provider reports its per-transport block.

## IPv4 and IPv6 traffic

The IPv4 / IPv6 page (page 8) splits billable traffic by IP version. It uses the same mirrored layout as the direction pages, with two curves in each half:

- IPv4 is drawn in the green the other pages use.
- IPv6 is drawn in the URnetwork blue. The colorblind theme uses its own pair, and a theme without colour tells the two apart by the `#` and `+` glyphs. A `*` marks a cell where the IPv4 and IPv6 curves overlap.

Each half carries two series, so the legend, the corner averages and the peak label all name both figures, in the same order as the legend. The line under the box title is the window share, for example `IPv4 78%  IPv6 22%`. The two percentages are whole numbers and always add to 100, IPv6 taking the remainder. A window with no traffic reads `IPv4 0%  IPv6 0%  idle`.

Press `s` on the IPv4 / IPv6 page to switch between the combined view and a split view with one chart per family. Elsewhere `s` still starts a capability scan; `S` always does. In split view, IPv4 and IPv6 each get a title row and their own scale, so a small IPv6 flow fills its own chart height. The two charts stack vertically when the box is tall enough, move side by side on shorter wide screens, and fall back to the combined chart when the screen has too little room. The choice lasts for the current session only.

The provider counts IPv6 traffic and derives IPv4 by subtraction, so both curves are real figures from the same second. The IPv6 counters start at zero on every provider start and are not persisted, so a provider that just restarted reads as IPv4 until new IPv6 traffic arrives.

The page appears only when the provider reports the split. A provider that predates it keeps its pages and offers no IP family page.

## The logo, splash and About window

`urnet-tools top` draws the URnetwork artwork in three places: as a splash for the first 1.5 seconds (any key or click skips it), as a dim watermark behind a graph or page that has no data yet, and in the About window on `A`. The About window names the tool version, the commit the binary was built from when the build recorded one, the repository and the switches that turn the logo off. The artwork is chosen for the terminal size: the wide wordmark on a wide screen, the icon on a standard one, and nothing when the terminal cannot show it. `--no-logo`, `URNET_NO_LOGO=1` or `ui.logo = off` in `top.conf` turns all three off, and `--copy`, `--plain`, a non-terminal stdout and the ASCII theme keep the art out as well.

## Dashboard style

`urnet-tools top` keeps the classic `split` layout as the default and adds an extensible style selector for page 1 (Overview) and pages 4, 5 and 6 (Traffic, Billable and Total). Pages 2, 3, 7, 8, 9 and 0 stay unchanged in every style.

Press `V` to cycle the style, pass `--style <name>` on the command line, or set `style = <name>` in `~/.config/urnet-tools/top.conf`. The active style name is shown in the legend bar and footer.

```bash
urnet-tools top --style blend
```

The available styles are:

- `split` (default): classic side-by-side dashboard layout.
- `blend` (alias `scoreboard`): Scoreboard layout with Stacks-style two-colour graphs.

In `blend` mode:

- Page 1 draws four Scoreboard cards (`↑ TOTAL`, `↓ TOTAL`, `↑ BILLABLE`, `↓ BILLABLE`) in four columns on wide terminals (120+ columns) or a 2x2 grid on narrow terminals (80 columns), with a two-line Extender ribbon at the bottom showing role state, clients, served counts, DOWN port warnings and a compact IPv4/IPv6 carrier split.
- Pages 4, 5 and 6 draw three-minute stacked horizontal bands with rate summaries.
- Stacked graphs draw IPv4 in `#508CEE` below IPv6 in `#C1F28C` (leaf). Whenever IPv6 traffic is non-zero, IPv6 always occupies at least one visible cell on top of IPv4, accompanied by a separate one-row IPv6 strip on its own scale and the live `v4 / v6` figures beside the headline rate.
- When a provider snapshot has nil IPv6 counters, the graphs fall back to single-colour combined bars with no IPv6 columns and display `no IPv6 counters / combined rates only`.
- Side panels open as toggleable popups: `N` (Now), `X` (Extender), `I` (Internals), `E` (Events) and `S` (Resources). Press the same key or `Esc` to close; use Up/Down arrows to scroll long popups. `R` remains the Traffic chart toggle.

## Lingering for systemd user units

A provider that runs as a systemd user unit stops when the account logs out unless lingering is on for that user. On Linux, `urnet-tools top` reads `loginctl show-user <user> -p Linger --value` for every applicable provider at most every 30 seconds. When it is off, a red banner under the header says `LINGERING IS OFF for <user>` and that the provider stops at logout. The banner keeps its row on every page and in the compact view. Press `L` or click the banner for a confirmation dialog that names the commands it will run, `loginctl enable-linger <user>` first and `sudo loginctl enable-linger <user>` if that is refused. Yes hands the terminal back for the sudo password prompt and takes it over again, and top rechecks before it claims success; a refusal or a terminal that does not come back is reported on the footer. If top cannot hand the terminal back, it does not run sudo: it stops with a notice that gives `sudo loginctl enable-linger <user>` to run in a root shell. The banner clears only when the recheck says lingering is on.

## Encryption breakdown

`urnet-tools status` prints an `encryption` table on its live block, and `top` shows the same table in the `N` Now popup. The Now side panel keeps a compact `sessions pqe 200 cl 12 tls 3` row, and the blend style's SESSIONS box lists PQE, Classical and TLS only. The table has post-quantum, classical and TLS only rows with `now` and `all time` columns. The units are on each row: post-quantum and classical count sessions; TLS only counts peers for `now` and finished visits for `all time`. `now` is the provider's live count: active end to end sessions for the first two, and peers with no verified end to end session at the moment for TLS only. That includes a peer whose handshake has not finished yet and one that has been idle for up to 5 minutes. `all time` is the provider's saved totals across restarts. A TLS only visit is added when the peer leaves, and only if none of its sessions verified, so `all time` can be lower than `now`. A peer that comes back, or that uses several proxies, is added each time. `pq` and `cl` are the provider's counted values; classical is never worked out as clients minus post-quantum. A figure the provider does not report reads `unknown` (and `?` in the compact side row).

Post-quantum sessions use TLS 1.3 with the X25519MLKEM768 key exchange; classical sessions use TLS 1.3 with X25519; both use an AES-256-GCM session cipher. These counts say that the peer verified. They do not say that every frame was encrypted: in the opportunistic mode the provider runs, it still accepts plaintext from a verified peer. A TLS only peer has no verified end to end session: only the transport TLS to the platform protects its traffic. Do not read the TLS only count as a security guarantee. When the provider's handshake histogram recorded a key-exchange group other than those two, the table names the recorded group as well. On a narrow terminal the parameter names fold onto one wrapped `detail` line instead of widening the table.

## The Bytes page

Press `b` for the Bytes page. It lists the session billable and moved bytes of this run (labelled `counter` for a provider that reports no `direct_session`), the lifetime billable and moved bytes in full units, and then, under the caption `this run by IP family (including direct)`, the IPv4 and IPv6 billable and moved sums. The IPv4 and IPv6 billable and moved sums are drawn as one stacked bar each, green for IPv4 and blue for IPv6, with the total after the bar, and on a wide terminal the IPv4 and IPv6 byte counts with their whole-number shares. A missing lifetime figure shows `-`. When the provider records when the saved traffic totals began, a line under them says `lifetime moved since <date>`, or `start unknown`. Below that, when the extender is on, the page shows an `Extender` block. Its headline gives the total the extender relayed and the rate now. One stacked bar for all ports gives the overall IPv4 and IPv6 share. Then each carrier (`tcp-443`, `udp-443`, `udp-4053` and `udp-53`) has a row with a bar scaled to the busiest port and split into IPv4 and IPv6, its total, its rate now, a 30 minute trend and its live connections. Carriers that have moved nothing yet keep their row. The counts are the lifetime totals the provider saves across restarts in `extender_bytes_tally.json` in its state directory, and the line under the headline says when the count began. Stop the provider before you delete that file to start the count again. Press `e` on this page to switch to what the extender relayed since the provider started. A provider that saves no lifetime totals is shown since it started. A short page keeps one row per carrier and drops the notes and the all-ports bar first. A terminal without color or braille uses `#` for IPv4 and `=` for IPv6, and the legend says so. The page appears only when the provider reports traffic. `moved` counts every byte on the provider's sockets, including traffic forwarded for other peers and control traffic, so it is expected to be larger than billable.

The lifetime total on the moved line can read `since before <date>`. The history then started earlier than the oldest date the tool knows.

## Lanes page

Lanes is page 2. It shows the billable traffic as OUT and BACK lanes. OUT is a request leaving the host for a website. BACK is the reply returning to the user. Green is paid traffic. Gold is traffic relayed by extender, bytes only. Per-carrier extender lanes and the CPU subsystem split sit below the lanes. A page that is too small for the lanes says `Lanes need more room`.

## Gauges page

Press the digit shown in the strip to open Gauges. OUT is a request leaving the host for a website. BACK is the reply returning to the user. The dials show billable traffic and host CPU busy. The extender bars show traffic relayed by extender, bytes only. The trip rows show H1 and H3 link RX and TX and counted socket RX and TX. Socket coverage is incomplete. Warning lamps mark stale data, incomplete coverage, high GC, active extender traffic, high CPU and low idle. The CPU subsystem split comes from the provider. A provider that cannot give it shows `Unavailable on this provider`. A failed request names the reason, for example `Request timed out`.

### The CPU window request

The Lanes and Gauges pages ask the provider for its CPU split with the control socket request `cpu_window`. The provider samples a window of about five seconds with the Go CPU profiler and reuses a successful result for 15 seconds, so requests during that time do not start another profile. The reply carries a `state` (`ok`, `warming`, `busy` or `unavailable`), the age of the sample in milliseconds, the sample count, the lost sample count and the truncated flag. Once a profile has succeeded, it also carries one row per class in tenths of a percent. The classes are `h3`, `h1`, `tls`, `proxy_dial`, `extender`, `contracts`, `gc`, `idle` and `other`. The rows add up to about 1000. The pages show `Collecting` for `warming` and `Profiler busy` for `busy`. An older provider answers with an unknown command error, and the pages show `Unavailable on this provider`.

## The Host page

Press the digit shown in the strip to open Host when the miner supplies CPU or memory readings.
On Linux the left side shows host CPU across all logical cores, scaled from 0% to 100%.
The memory panel shows Total, Used, Available, Cached and Free, plus Buffers and Swap when reported.
Used is Total minus Available. Available estimates the RAM that new work can use without swapping.
Swap shows used and total space.

The right side shows the miner's CPU and resident memory (RSS). For the miner's CPU, 100% is one core, so the value can go higher.
The graphs show the latest readings and the peak in the visible sample window.
A miner without host readings shows the available process graphs and a short note.
Run `urnet-tools top --demo` to see sample readings move.

## The Resources panel

The Resources panel lists the figures the provider process reports: heap, open file descriptors, the CPU load, resident memory (`rss`) and, without the runtime panel, the goroutine count. A figure the platform cannot supply is left out. The `cpu` row shows the load as a percentage of one core, so 100% is one core and 250% is two and a half cores. top works the load out from the change in the provider's CPU seconds between two readings, so the row shows `...` until the second reading arrives. The `cpu` and `rss` rows each carry a small trend of the readings top has taken. The provider also exports the CPU time as `urnet_cpu_seconds_total`. The `cpu` row is absent on Windows and with a provider that does not send the figure.

## The Proxies heatmap in `urnet-tools top`

The Proxies panel turns into a heatmap grid when the window has room: one dot per proxy, two dots stacked in a text cell when the pool is dense. The count for the direct connection is separate from the proxy counts, and a cell that holds more than one proxy shows one state for its group: `dropped` if it has at least as many dropped as up proxies, else `up` if it has any, else `connecting`, `held` or `parked`. It shows `dead` only when all of its proxies are dead. The legend has the exact counts. Hover or click a cell for the address, state and clients of the proxies it holds.

Colors use a lit-on-dark palette on every color theme (`default`, `neon` and the rest), so live proxies stand out from dead ones by lightness as well as hue:

| State | Truecolor | xterm 256 | ANSI 16 |
| --- | --- | --- | --- |
| up, UDP ok | ![#87FB67](https://raw.githubusercontent.com/full-bars/sn/main/docs/images/swatches/87fb67.png) `#87FB67` | `119` | `10` |
| up, UDP unchecked | ![#4C9A3A](https://raw.githubusercontent.com/full-bars/sn/main/docs/images/swatches/4c9a3a.png) `#4C9A3A` | `71` | `2` |
| up, no UDP (`no_relay`, `mismatch`) | ![#EFF7BB](https://raw.githubusercontent.com/full-bars/sn/main/docs/images/swatches/eff7bb.png) `#EFF7BB` | `229` | `11` |
| connecting | ![#0099FF](https://raw.githubusercontent.com/full-bars/sn/main/docs/images/swatches/0099ff.png) `#0099FF` | `33` | `12` |
| dropped | ![#007ACC](https://raw.githubusercontent.com/full-bars/sn/main/docs/images/swatches/007acc.png) `#007ACC` | `32` | `6` |
| parked | ![#4B5563](https://raw.githubusercontent.com/full-bars/sn/main/docs/images/swatches/4b5563.png) `#4B5563` | `240` | `7` dim |
| dead | ![#1C232B](https://raw.githubusercontent.com/full-bars/sn/main/docs/images/swatches/1c232b.png) `#1C232B` | `235` | `8` |

The up shades brighten slightly with throughput. `NO_COLOR`, the mono theme, the ASCII theme and the colorblind theme keep their own symbols and colors.

### The IPv6 layer on key `h`

Press `h` to switch the Proxies heatmap from the health layer to the IPv6 layer, and again to go back. The choice lasts for the session and is not saved in `top.conf`. The panel title reads `Proxies [IPv6]` while the layer is on.

| IPv6 state | Truecolor | xterm 256 | ANSI 16 |
| --- | --- | --- | --- |
| yes, UDP ok | ![#0099FF](https://raw.githubusercontent.com/full-bars/sn/main/docs/images/swatches/0099ff.png) `#0099FF` | `33` | `12` |
| yes, UDP unchecked | ![#2F6F9F](https://raw.githubusercontent.com/full-bars/sn/main/docs/images/swatches/2f6f9f.png) `#2F6F9F` | `25` | `4` |
| yes, no UDP | ![#EFF7BB](https://raw.githubusercontent.com/full-bars/sn/main/docs/images/swatches/eff7bb.png) `#EFF7BB` | `229` | `11` |
| no | ![#5B6674](https://raw.githubusercontent.com/full-bars/sn/main/docs/images/swatches/5b6674.png) `#5B6674` | `242` | `7` |
| unknown or not probed | ![#16324D](https://raw.githubusercontent.com/full-bars/sn/main/docs/images/swatches/16324d.png) `#16324D` | `17` | `6` |
| dead | ![#1C232B](https://raw.githubusercontent.com/full-bars/sn/main/docs/images/swatches/1c232b.png) `#1C232B` | `235` | `8` |

The legend under the grid switches to `yes`, `no`, `unknown` and `not probed` counts. The IPv6 UDP split is drawn only when a proxy carries an IPv6 UDP verdict, so a pool with no such measurement shows the counts alone. On a panel 12 rows or taller, two rows under the grid carry the IPv6 UDP row, which reads `not probed` when nothing was measured, beside the dead count. Hit testing, the per-proxy popup and the `m` menu keep working in both layers.

The provider answers per proxy from state it already keeps: the IPv6 verdict is the pin ledger's trusted answer for the proxy's IPv6 TCP route, taken with a SOCKS5 CONNECT, and the UDP row is the last completed relay check with its TCP and UDP exits. That relay check sends STUN to an IPv4 address, so its UDP result describes the IPv4 relay and is separate from the IPv6 pin probe, which measures IPv6 UDP over the proxy and supplies the per-proxy IPv6 UDP verdict. A proxy that carries an IPv6 UDP verdict shows that result; a provider that reports no IPv6 UDP result leaves an IPv6 proxy reading as `yes` with UDP unchecked. The provider starts no check and no probe to fill the panel. A proxy with no live verdict reads `unknown`, and its popup reads `IPv6 unknown`.

### The linked maps view on key `x`

Press `x` to toggle the three linked maps view in the Proxies panel (session only; the single-map view stays the default and is not saved in `top.conf`). It draws Health, IPv6 capability and UDP side by side using the same column-major contiguous index groups so position `(x, y)` always refers to the same proxies in all three maps. One linked cursor (arrow keys or mouse hover over any map) highlights the same position in every map and updates the detail line with exact counts and the proxy ID range. Press `Enter` or click a cell to open a group popup with exact counts across all three dimensions; press `Esc` to close the popup, and `Esc` again (or `x`) to return to the single-map view. Digits `1` through `9` count affected members in a group (`9` means nine or more): dead proxies in Health and UDP failures in UDP. IPv6 uses leaf green (`#C1F28C`) for IPv6 yes (`6`) and IPv6 UDP pass (`*`), amber (`#F5C451`) for IPv6 UDP failure (`!`), IPv4 blue (`#508CEE`) for IPv6 no (`-`), and dim slate for unknown/not probed (`·`). The UDP map distinguishes IPv4/general UDP (`·` in blue for ok, `1`-`9` in amber for failure, `?` for unresolved) from IPv6 UDP (`*` in leaf green for ok, `!` in amber for failure). Probe coverage sits below the maps so the decided, unknown and not-probed counts stay visible. Shared location does not prove shared identity: a group can hold one proxy that passes IPv6 and a different proxy that fails UDP. Dot motion and afterglow are disabled in the linked view so capability and count glyphs stay steady. On narrow panes (such as an 80-column terminal), the linked view switches to a compact stacked layout (or a single map with a note when too short). With an older provider that sends no IPv6 or UDP detail, only the Health map is drawn with a one-line note explaining why. Run `urnet-tools top --demo` and press `x` to preview it without a live provider.

### Probe coverage view

In mouse mode, a click on a row of the `m` menu selects it and steps it forward, and a click on its left arrow steps it back. A click on `Capability scan` starts the scan. A reset row still needs uppercase `R`. A click outside the menu closes it.

Press `m` to open the menu. The `Heatmap view` row (`proxy.heatmap_view` in `top.conf`, values `health`, `ipv6`, `linked_maps` and `probe_coverage`) picks what the Proxies panel draws: Health (the default heatmap), IPv6 layer (the same view as key `h`), Linked maps (the three linked maps of key `x`) or Probe coverage. Left and right step the row, the screen behind the menu previews the choice as it changes, and the choice is saved at once and restored on the next start. The `h` and `x` keys still toggle their own layers for the session only and do not change the saved view. The key hint in the help overlay (`?`) lists the same views under `m`.

Probe coverage shows how much of the online proxy pool has a decided answer before a scan or a diagnosis. It draws three stacked horizontal bars over the online proxies: IPv6 decided (yes + no), UDP decided (OK + no UDP) and UDP over IPv6 decided (OK + failed among the IPv6 yes proxies). Each bar splits from left to right into yes, no, unknown and not probed (unchecked for UDP; unresolved or not probed for UDP over IPv6, where an IPv6 yes proxy without a UDP record counts as not probed). A category with a non-zero count keeps at least one cell, so a single confirmed proxy stays visible. The colours follow the family palette: leaf green `#C1F28C` for IPv6 yes and UDP over IPv6 OK, IPv4 blue `#508CEE` for general UDP OK, amber `#F5C451` for no, dark slate `#333A44` for unknown and slate `#4B5563` for not probed. The colorblind theme uses its own roles, and mono and ASCII draw distinct block glyphs (`█ ▓ ▒ ░`, or `# + : .` in ASCII) so no state depends on color alone. Each bar prints its title, the decided count over its denominator (all online proxies for IPv6 and UDP, the IPv6 yes count for UDP over IPv6) and a percentage rounded to two decimals; a non-zero share below one percent prints `<1%` and never `0%`. The line under each bar keeps all four counts, a totals line gives proxies, online, dead and connecting (and up, degraded, parked and direct excluded when a row is free), and a note says that unknown means probed without an answer and not probed means never tried. When the Proxies panel is at least 86 columns wide, the heatmap stays visible beside the bars with a short `map: ...` caption; at 80 columns the view falls back to the bars only. With an older provider that sends no IPv6 or UDP detail, the view shows the totals and any bar it can fill, with a line explaining why the missing bars are absent. The map beside the bars does not open the per-proxy popup. Run `urnet-tools top --demo` and choose Probe coverage in the `m` menu to preview it without a live provider.

### Heatmap styles

The `m` menu has a `Heatmap style` row that cycles six ways to draw the same pool: `Glow` (the default grid with the state legend), `Aurora` (waves across contiguous index ranges), `Sonar` (angle is index order, distance is throughput), `Locality` (adjacent indices along a Hilbert curve), `Blocks` (index ranges as health rectangles) and `Timeline` (one column per minute while the panel is visible). The choice is saved as `proxy.heatmap_style` in `top.conf`, and an unknown or missing value falls back to `Glow`.

### Dot motion

The `m` menu item `Dot motion` (key `proxy.motion`, values `off`, `flash`, `pulse`, default `pulse`) controls heatmap animation in `Glow`, `Aurora`, `Locality`, `Blocks` and `Timeline`. In `pulse` mode, busy up cells breathe in brightness: faster and deeper at higher throughput, with each proxy on its own phase. Idle and non-up cells stay still. Grouped or packed cells follow the group's highest bucket and its first member's phase. When an up proxy starts carrying traffic or jumps by three or more buckets, its cell flashes white for 350 ms, with a two-second cooldown per proxy. If more than a quarter of visible up cells would flash in the same frame, all flashes are skipped for that frame. In `flash` mode, cells flash on onset and jumps without breathing. In `off` mode, motion and flashes are disabled. In the `mono` and `ASCII` themes, breathing uses bold and dim and flashes use reverse video. `Sonar` keeps its own rotating radar sweep with afterglow. While a capability scan runs, the panel draws the Sonar scan view with `scanning <done>/<total>` progress in place of the chosen style, and the chosen style returns when the scan ends. The redraw timer runs at 150 ms only while `Sonar` is visible or while motion is active with busy or flashing up cells.

## Targeting and Selectors

The tool accepts selectors in both space-separated and equals-separated format (`--flag value` or `--flag=value`):

| Flag | Selects by | Example |
|---|---|---|
| `--unit <name>` or `--unit=<name>` | systemd unit name (system or user) | `--unit=urnetwork-native.service` |
| `--user <user>` or `--user=<user>` | OS user running the provider | `--user=urnet` |
| `--network <name>` or `--network=<name>` | JWT network name (account) | `--network=alpha-fleet` |
| `--state-dir <path>` or `--state-dir=<path>` | Explicit state directory | `--state-dir=/home/urnet/.urnetwork` |

### Targeting Rules

1. **One provider per OS user** is the supported deployment model. An unprivileged `urnet-tools` command with no explicit target resolves to the provider owned by your own OS account.
2. **Unprivileged, no target, exactly one provider for your user = AUTO-SELECT.** The tool acts on it with minimal commentary. It deliberately does not enumerate other users' providers on every command.
3. **Unprivileged, no target, more than one provider for your user = REFUSAL**, with a short inventory of *your* providers (you broke the one-per-user contract), pointing at `urnet-tools providers`, `default set --network <name>`, or `--unit <unit>`. The tool never guesses.
4. **Unprivileged, no provider for your user = error** saying so, pointing at `urnet-tools providers --all` (as root) to see other users' providers.
5. **`providers` shows your providers by default; `providers --all` (root) shows every provider on the box.** It is the single place a multi-user inventory is visible.
6. **Explicit target always wins.** `--unit`, `--user`, `--network`, `--state-dir` resolve exactly, never narrowed.
7. **Root, no target, more than one provider total = REFUSAL** with the full inventory. Root must name a target or pass `--all`.
8. **Persisted default provider:** `urnet-tools default set <target>` pins an implicit target for future no-flag commands, printing a visible notice to stderr. It only fills the "no target" gap.
9. **Conflicting selectors** (for example `--unit foo --network bar` pointing at different instances) = ERROR.
10. **`-f` / `--force` (or `-y` / `--yes`) only skips confirmation prompts.** It **never** selects a provider. To target all providers with force, use `-f --all`.
11. **`--help` always prints help** and never executes actions.
12. **Every provider unit is discovered, not just `urnetwork.service`.** The listings also include `urnetwork@*.service` template instances and other `urnetwork-*.service` units whose `ExecStart` runs a provider binary, so one box can run more than one provider. When more than one provider shares an identity directory, the tool says so once; it never deletes or disables anything.
13. **Update verification does not fail on an unreadable image.** A provider binary with a file capability (`cap_net_bind_service`) is non-dumpable, so `/proc/<pid>/exe` is unreadable. The verifier then confirms the restart through the process start time after the binary swap, the installed binary's version stamp, the control socket version, and a changed pid. A restart that truly did not land still fails.

---

## Deep-Dive: Key Features

### 1. Persistent Proxy Trim (`proxy trim <N>`)

`urnet-tools proxy trim <count>` sets a persistent hard cap on the number of running proxies:

```bash
# Preview what proxies would be shed without making changes
urnet-tools proxy trim 500 --preview

# Set running proxy cap to 500
urnet-tools proxy trim 500

# Remove the cap
urnet-tools proxy trim off
```

- **A-F grade ranking:** sheds worst-graded proxies first using the provider's website-reachability probe scores (`dead` then `never-graded`, `F`, `D`, `C`, `B`, `A`).
- **Traffic tiebreaker:** proxies with active billable bandwidth are shed last within their grade tier, preserving active earning connections.
- **Persistence:** stored at `~/.urnetwork/proxy_trim`, surviving provider restarts and reloads.
- **AIMD integration:** clamps the AIMD pool controller `TargetPoolSize` so automated pressure management works within the hard cap.

### 2. Session Save and Load

Securely back up, migrate, or clone provider identities:

```bash
# Save encrypted identity bundle (AES-256-GCM, prompts for password)
urnet-tools session save /path/to/backup.urnsession

# Load identity bundle (automatically backs up existing state directory first)
urnet-tools session load /path/to/backup.urnsession

# Load onto a host with a different account identifier
urnet-tools session load /path/to/backup.urnsession --allow-different-account
```

- **Format:** current bundles use AES-256-GCM (PBKDF2-HMAC-SHA256 key derivation, random salt and nonce). Legacy AES-256-CBC bundles remain loadable.
- **Pre-load safety backup:** automatically creates a timestamped copy of `~/.urnetwork/` (for example `~/.urnetwork.bak.1724288000`) before modifying live files.
- **Permission hardening:** unpacks files with `0700` directory permissions and `0600` file permissions, automatically chowning them to the unit owner when run with elevated privileges.

### 3. Persisted Default Provider

Avoid passing `--unit` or `--network` on every invocation:

```bash
# Set default provider by unit name
urnet-tools default set --unit urnetwork.service

# View current default
urnet-tools default show

# Clear default
urnet-tools default clear
```

### 4. Control Socket and Queued Overrides

Runtime settings no longer go through hand-edited systemd drop-ins. The provider owns a Unix domain socket in the state directory (`~/.urnetwork/provider.sock`, owner-only) and is the single writer of `~/.urnetwork/provider_state.json`.

```bash
# Change a setting on a running provider. No restart.
urnet-tools set proxy-url-refresh 30m

# Read one back
urnet-tools set proxy-url-refresh

# Clear it
urnet-tools set proxy-url-refresh off
```

**When the provider is stopped**, the change is written to `~/.urnetwork/pending_overrides.json` instead (flock-guarded, so the CLI and the installer's shell helpers cannot lose each other's writes) and applied on the next start. The provider applies each queued change once, across crashes, restarts and hot swaps. It renames the queue to `pending_overrides.claimed.<seq>.<id>`, saves the values with a receipt for that file, then removes the file. This holds for a process crash and does not hold for a power loss. After a power loss that undoes the removal of a claimed file, the file can come back without its receipt. The provider replays nothing from it and stops applying queued changes at that file, and the log names it. Remove that file to continue. The queue and the live socket are ordered by that same lock: a socket `set`, `clear` or `proxy audit on|off` first applies the older queued changes, then the one you just sent, so the newer value is the one the next start keeps. An older queued value for the same key is applied first and then replaced by your value. Only a same-key value the drain could not commit is dropped when the socket command lands. If the provider is killed while a socket command is being saved, after the queued value for its key was dropped and before the new value was saved, both values are lost and the command is not acknowledged. Queue the value again. The provider never stops for the queue and never refuses a change for a queued value. A queued change it cannot commit stays on disk and is retried on the next start or the next command. A claimed file that cannot be read as a list of changes is left in place for inspection and reported once per start. `get`, `status` and the other read commands always answer. If the provider cannot lock the queue, cannot rewrite a queue file it could not apply, or cannot list the claim directory, the command fails with a message that names the queue file and the state directory, and that change is not applied. A queued value gets the same check as a socket value and is capped at 4 KiB.

**Confirming the change registered.** The CLI's exit code only tells you the request was accepted. The provider logs the change itself, which is the authoritative confirmation:

```text
[control] set proxy-url-refresh=30m rejected: <error>
[control] set gogc=on failed to persist, rolled back: <error>
```

Rejected changes log too, so a setting that did not take explains itself.

In this line `rename` and `show-ip` change no label the miner reports. See [Node-Identity](https://github.com/full-bars/sn/wiki/Node-Identity).

Reads are deliberately not logged: `urnet-tools status` polls the socket on every invocation, so logging them would bury the writes that matter.

> [!TIP]
> `urnet-tools status` also reports whether the control socket is actually bound. A running PID with no reachable socket can mean that the provider is still starting, that another process holds the socket, that the socket stopped answering, or that the bind failed during a takeover. While another process holds the socket, the provider tries again every second. It checks a bound socket every 30 seconds and binds it again if it does not answer. A first bind that fails for any other reason is not retried: at a normal start the miner stops with the error, and after a takeover it keeps running without the socket.

### 5. Lifetime counters

The miner keeps all-time counters in `provider_state.db`, so they survive a restart, a reboot, an update and a hot swap. `urnet-tools top` shows the saved billable and moved totals in the `lifetime` column of its BYTES block, and `/metrics` carries the `urnet_lifetime_*` family. See [Lifetime counters](https://github.com/full-bars/sn/wiki/Configuration#-lifetime-counters). `moved` counts every byte read from or written to the provider sockets, including traffic forwarded for other peers and control traffic, so it is expected to be larger than billable. When the store recorded an exact start, `urnet-tools status` dates the totals on its `moved` row as `lifetime totals since <date>`. The same row carries the session billable and moved figures, then lifetime billable and lifetime moved when the provider reports them.

Tooling that needs the raw figures can read the control socket's `snapshot` reply. It carries `traffic.lifetime_billable_bytes`, `traffic.lifetime_total_bytes`, `traffic.lifetime_traffic_since` (the date the saved totals began, when the store has an exact start to report), and `unique_clients` with `lifetime`, `hour`, `day` and `since`.

Two control-socket commands reset the store. `reset_lifetime_traffic` zeroes the billed and moved totals and starts a new traffic generation; `reset_unique_clients` starts the client count again. Both need the value `RESET`. In `urnet-tools top`, the `m` menu has a `Reset lifetime traffic` row and a `Reset unique clients` row for them. Select a row and press `Enter`; the row then waits for an uppercase `R`, and any other key or `Esc` cancels. The menu reports the provider's answer on its note line, so a missing socket or a refused request says the reset failed. The `usage` command's `LIFETIME` card is a different figure, summed from `usage_history.jsonl`.

### 6. Proxy Doctor (`proxy doctor`)

`urnet-tools proxy doctor [target] [--json]` explains why proxies are missing
from the running pool and why proxies that are up earn nothing. It changes
nothing in the provider, needs no root when you own the
provider, and works on systemd, OpenRC, launchd and Windows providers the same
way the other commands discover them.

```bash
# Diagnose the targeted provider
urnet-tools proxy doctor

# Machine-readable report with every proxy, from saved platform answers
urnet-tools proxy doctor --json
```

While the client limit holds clients, the report lists each one with its cause,
check status and next check time (`held_clients` in `--json`). `urnet-tools
proxy health` prints the same list.

#### Held proxy tests

The doctor tests held proxies (held by a cap, and held by the platform client
limit) through the proxy itself, so the report says what works and what does
not instead of only what the platform calls `network_checks`:

- TCP connect to the proxy.
- SOCKS5 handshake and auth (no auth, or username/password from
  `proxy_url.json` when the proxy is URL-sourced).
- DNS through the proxy: a SOCKS5 CONNECT by host name, so the proxy resolves
  it and reaches it.
- Three small HTTP GETs with timing: `example.com` (about 1.3 KB),
  `cp.cloudflare.com/generate_204` (no body) and
  `www.msftconnecttest.com/connecttest.txt` (22 bytes).

Each tested proxy costs about 3 KB of proxy traffic, including the SOCKS5
exchanges; the report states the measured data per tested proxy on its
`Test data:` line (`bytes_per_proxy` in `--json`). Tests run on their own
connections with at most 8 at once and per-step timeouts (4-10 seconds, 2
minutes for a whole run), so they do not touch the running provider or its
state.

Sampling: 20 or fewer held proxies are all tested. More than 20 are sampled at
random across proxy sources (at least one from each source when the sample is
large enough): 10 percent, minimum 20 and maximum 50. `--test-all` tests every
held proxy. The section header says `tested N of M held proxies`. Each line
names the step that failed (or the site that failed and why) and the timing of
the steps that worked. `--dry-run` runs no test and says so; `--json` carries
the same results in `held_tests`.

Exit codes for scripts:

- `0`: no warnings.
- `2`: the report was built and lists warnings: running URL proxies below the
  target pool size while self-heal is on, an enforced OOM cap, held or
  shed proxies, a corrupt cap file (`oom_cap.json`, `thrash_cap.json`), or a
  `local_problem` verdict (the provider is stopped, no proxies are loaded, or
  none is running or up).
- `1`: the command cannot read the state (corrupt or unreadable `proxy.state`
  or `proxy_url.json`, or a bad target).

Every warning line says what is wrong and what to do about it, for example
`Run 'urnet-tools proxy trim off' to clear it` or
`Run 'urnet-tools set oom-cap off' to clear the standing cap`. The `--json`
output carries the same list in its `warnings` array.

#### Reading the report

The first two lines are the verdict and the next step. The verdict is one of:

| `verdict.status` in `--json` | Meaning |
|---|---|
| `local_problem` | Something on this box: the provider is stopped, or no proxy is running or up. |
| `platform_reason` | The platform holds most of the checked idle proxies back and says why. |
| `still_measured` | The platform is still testing most of them. Wait, and avoid restarts. |
| `nothing_wrong` | Most of them are ready and accepted. Earnings depend on client demand. |
| `earning` | Every up proxy has billable traffic. |
| `unknown` | It cannot be told yet. The line says why. |

A `local_problem` verdict is a warning too: it is listed in `warnings` and the
command exits 2. A proxy without a traffic record is never counted as fine.

An idle proxy is up and has zero billable bytes since the provider started,
read from `proxy_traffic.state`. The doctor does not judge traffic when the
provider has run for less than 15 minutes or when the snapshot is missing or
older than three heartbeats (`URNETWORK_HEALTH_INTERVAL`, 5 minutes by
default). Up proxies without a traffic record are counted as unknown, not idle.

The answers are grouped by cause. Each cause has one action (`Do`), the places
it applies to (`Where`: list, list URL, vendor domain or address range) and a
few proxies as examples. What the doctor cannot know is written there too. The
platform does not publish client demand, so "not shown to any client in the
last hour" is not proof of a fault.

#### How the platform is asked

A terminal run with idle proxies asks `GET /network/provider-status` once for
the whole account, then once per proxy with `client_id`. It is the same command
for 5 proxies and for 5,000:

- One proxy per second, at most 100 requests in 5 minutes, one request for
  the whole account included in that budget, and at most 3 minutes per run.
- Every list, domain or address range gets its turn, so a small group is not
  hidden by a large one.
- It stops early after 30 answers when one cause has 80% of them, more than 30
  proxies are left, and every group of 5 or more has 3 answers with the same
  cause in the lead.
- It stops when the platform asks for a pause (`Retry-After`, or 15 minutes when
  none is named), after 3 failures in a row, and on `Ctrl-C` or `SIGTERM`. What
  is known by then is shown.
- The answers are kept for 6 hours in `~/.urnetwork/proxy_doctor_platform.json`
  (mode `0600`, no tokens, client ids, addresses or list names). The next run,
  5 minutes later or more, goes on with the proxies not asked yet and then
  renews the oldest answers. The 5 minute gap applies after a failed run too.
- The window count and each answer are written as the run goes, so a crash or
  kill does not hand the next run a fresh budget or forget what was received.
- A verdict built from saved answers older than 5 minutes names how old the
  newest answer is.

The login goes only to the API the provider itself uses: its `--api_url` flag,
else the network saved with `choose_network`, else the main network. If the
provider is running and its command line cannot be read, the doctor sends
nothing. A list URL is shown
by its host only. `--json` and output that is not a terminal show saved answers
and send nothing. Platform answers do not change the exit code.
`urnet-docker proxy doctor` works the same way.

---

## Safety and Security Guarantees

- **Mandatory digest verification:** `update` verifies downloads against release API SHA-256 checksums.
- **Isolated staging:** temporary files created in private `0700` directories.
- **Atomic binary replacement:** new executables are written to a temporary file beside the destination and renamed into place, so the configured path is never missing or half-written. On Unix the tool's own self-update first takes a backup of the running binary (a hard link, or a copy when linking is not possible) and stops with an error if it cannot; Windows still renames the running executable aside first, because it cannot rename over a running image.
- **Privilege separation:** delegated commands automatically drop root privileges to the provider's UID/GID.

---

## Getting the Tool

To install the Docker host tool, run:

```bash
curl -fSsL https://raw.githubusercontent.com/full-bars/sn/refs/heads/main/scripts/install-urnet-docker.sh | sh
```

To install the process tool, pass its name to the script:

```bash
curl -fSsL https://raw.githubusercontent.com/full-bars/sn/refs/heads/main/scripts/install-urnet-docker.sh | sh -s -- urnet-tools
```

For a full provider install (native or container), use the main installer:

```bash
curl -fSsL https://raw.githubusercontent.com/full-bars/sn/refs/heads/main/scripts/Provider_Install_Linux.sh | sh
```