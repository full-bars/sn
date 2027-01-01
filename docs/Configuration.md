# ⚙️ Configuration Reference

> [!IMPORTANT]
> **Systemd and native installs configure the provider through the control
> socket, not by hand-editing `override.conf`.**
> `URNETWORK_PROFILE`, `URNETWORK_RAMLOGS`, `GOMEMLIMIT` and `GOGC` are now held
> in the provider's runtime state and set with `urnet-tools`:
>
> ```bash
> urnet-tools turbo v8          # profile
> urnet-tools ramlogs on        # ramlogs
> urnet-tools set gogc 200      # any runtime tuning key
> ```
>
> The environment variables below still work and remain the configuration
> surface for **Docker**, where they are passed to the container. On systemd,
> prefer `urnet-tools`: it is the single source of truth that `urnet-tools set`
> and `urnet-tools status` both read, and a hand-edited drop-in can silently
> disagree with it. See [Control Socket & Runtime Settings](#-control-socket--runtime-settings).

## 🌍 Environment Variables

Quick jump:
- [Authentication & Identity](#-authentication--identity)
- [Performance & Hardware Profiles](#-performance--hardware-profiles)
- [Proxy Feeds & Reaping](#-proxy-feeds--reaping)
- [Self-Healing & Resource Pressure](#-self-healing--resource-pressure)
- [Monitoring & Telemetry](#-monitoring--telemetry)

### 🔑 Authentication & Identity

| Variable | Default | Description |
| :--- | :--- | :--- |
| `AUTH` | inferred | `userpass` (with `USER_AUTH` and `PASSWORD`) or `authcode` (with `AUTHCODE` or `URNETWORK_AUTH_CODE`). An explicit `AUTH` always wins over `BUILD`. |
| `BUILD` | - | **Deprecated.** `stable` maps to `AUTH=userpass` and `jwt` maps to `AUTH=authcode`, each with a deprecation warning. `nightly` is ignored. See [Docker Deployment](https://github.com/full-bars/sn/wiki/Docker-Deployment). |
| `USER_AUTH` | - | Your email. Required with `AUTH=userpass`. Only `userpass` mode uses it to re-authenticate; `authcode` mode does not. |
| `PASSWORD` | - | Your password. Required with `AUTH=userpass`. Only `userpass` mode uses it to re-authenticate; `authcode` mode does not. |
| `URNETWORK_AUTH_CODE` | - | First-run auth code for `AUTH=authcode` (alias `AUTHCODE`). Use this instead of passing the code as a trailing command argument. Ignored once a JWT exists in the volume. |
| `UR_API_URL` | `https://api.bringyour.com` | Custom API URL, for operators running their own backend. Must be set together with `UR_CONNECT_URL`. Applied once at startup and persisted to `~/.urnetwork/network.json`, so it survives restarts if that directory is on a volume, same as the JWT. |
| `UR_CONNECT_URL` | `wss://connect.bringyour.com` | Custom connect (WebSocket signaling) URL, for operators running their own backend. Must be set together with `UR_API_URL`. See `UR_API_URL`. |
| `URNETWORK_TLS_HELLO` | `chrome` | Default TLS ClientHello for new connect TCP dials. Set to `go` when a network device mishandles the Chrome hello. A stored or queued `tls_hello` control value takes precedence. |
| `URNETWORK_PLATFORM_AUTH` | `default` | Startup default for the `platform_auth` control key: `default`, `on` or `off`. A stored or queued value takes precedence. Another value counts as unset. See [Platform server check](#platform-server-check). |
| `URNETWORK_NODE_NAME` | - | **Not implemented in this line.** Nothing in the tree reads this variable, and the miner publishes no node name, so setting it changes nothing. See [Node-Identity.md](https://github.com/full-bars/sn/wiki/Node-Identity). |
| `HOST_HOSTNAME` | - | **Not read by this image.** Only the removed vnStat-era scripts used it. |
| `URNETWORK_FLEET_AUTO_SIGN` | `1` (on) | Set to `0` to stop the provider from asking for and signing a Top 200 fleet binding. The same as `provide --no-fleet-auto-sign`. `provider fleet leave` returns the device to the pool. See [TOP200-ONE-TAP.md](https://github.com/full-bars/sn/blob/main/docs/TOP200-ONE-TAP.md). |
| `URNETWORK_EXTENDER_TCP443` | `1` (on) | Set to `0`, `false`, `off` or `no` to stop the extender binding tcp 443. A saved `extender_tcp443` control setting overrides it. |
| `URNETWORK_EXTENDER_UDP443` | `1` (on) | Set to `0`, `false`, `off` or `no` to stop the extender binding udp 443. A saved `extender_udp443` control setting overrides it. |
| `URNETWORK_EXTENDER_UDP4053` | `1` (on) | Set to `0`, `false`, `off` or `no` to stop the extender binding udp 4053. A saved `extender_udp4053` control setting overrides it. |
| `URNETWORK_EXTENDER_UDP53` | `1` (on) | Startup default for udp 53. `URNETWORK_EXTENDER_DNS53=off` still turns udp 53 off when neither `extender_udp53` nor `URNETWORK_EXTENDER_UDP53` is set. |
| `URNETWORK_EXTENDER_WEBRTC` | `1` (on) | Set to `0`, `false`, `off` or `no` to keep the extender on public tcp only and serve no peer-to-peer webrtc carrier. |
| `URNETWORK_EXTENDER_SECRETS_FILE` | - | File with one shared secret per line. Makes the extender private. The secrets saved by `urnet-tools extender secrets set` come first. An unreadable or empty source stops the start. |
| `URNETWORK_EXTENDER_SECRETS` | - | Shared secrets, separated by commas. Used when no saved secrets and no secrets file are set. |
| `URNETWORK_PRIVATE_EXTENDER_FILE` | - | File with one `<ip> <secret>` line for each private extender the direct slot uses. The entries saved by `urnet-tools extender private set` come first. |
| `URNETWORK_PRIVATE_EXTENDER_ADDRESS`, `URNETWORK_PRIVATE_EXTENDER_SECRET` | - | One private extender IP address and its secret. Set both. |
| `URNETWORK_PRIVATE_EXTENDERS` | - | `<ip>=<secret>` entries, separated by commas. Used last. |
| `URNETWORK_PORT_MAPPING` | `1` (on) | Set to `0`, `false`, `off` or `no` to stop the router port mapping of the extender for a run and for the service it installs. Same as `provide --no-port-mapping`. See [Extender.md](https://github.com/full-bars/sn/blob/main/docs/Extender.md#router-port-mapping). |

### ⚡ Performance & Hardware Profiles

| Variable | Default | Description |
| :--- | :--- | :--- |
| `URNETWORK_PROFILE` | - | Advanced provider profile: `auto`, `lowmem`, `eco`, `turbo-v4`, or `turbo-v8`. For turbo, prefer `TURBO`. On systemd/native, set this with `urnet-tools turbo/eco/lowmode/auto` rather than a drop-in. |
| `TURBO` | - | Set to `v4` or `v8` to enable turbo mode. Prefer this variable for Docker turbo mode. |
| `URNETWORK_RAMLOGS` | `0` | Set to `1` to redirect provider logs to RAM instead of stdout. Cannot be used with Docker `--log-opt`. On systemd/native, set this with `urnet-tools ramlogs on\|off`. |
| `URNETWORK_METRICS` | - | Exact bind address for the Prometheus `/metrics` endpoint, for example `100.64.0.10:9100`. Overrides `urnet-tools metrics listen`. Leave it unset and auto mode chooses: loopback plus the machine's Tailscale address on bare metal, and every interface inside a container only when every address it holds is private or unique-local; a container that shares a publicly addressed network stays on loopback plus Tailscale. Never bind a public interface. See [Monitoring](https://github.com/full-bars/sn/wiki/Monitoring). |
| `URNETWORK_SKIP_AUDIT` | `0` | Set to `1` to skip the whole startup system audit (ulimit and conntrack checks, and the disk benchmark). |
| `URNETWORK_DISK_BENCH` | unset | Controls only the startup disk write benchmark, which runs only under `URNETWORK_PROFILE=auto` and decides whether to switch to RAM logs. Unset: runs on bare metal and VMs, never inside a container, and never while the host disk is busy. `1`: also run it in a container (still skipped when the disk is busy). `0`: never run it. It is capped at 16 MiB and 3 s, writes only inside the state dir, and caches its result (see `urnet_disk_write_mbps` and `urnet_disk_slow` in `/metrics`). |

### 🌐 Proxy Feeds & Reaping

| Variable | Default | Description |
| :--- | :--- | :--- |
| `PROXY_URL` | - | Live proxy list URL, fetched and merged on an interval. Comma-separate for multiple sources. See [Proxy URL Sources](https://github.com/full-bars/sn/wiki/Proxy-URL-Sources). |
| `PROXY_URL_REFRESH` | `1h` | How often `PROXY_URL` is re-fetched to add new entries. |
| `PROXY_URL_MAX` | `500` | Caps total proxies sourced from `PROXY_URL`. `0` = unlimited. |
| `PROXY_DEAD_CLEANUP_SCOPE` | `url` | `none`, `url`, or `all`: which proxies the automatic dead-proxy cleanup may touch. Default `url` means only URL-sourced dead proxies are cleaned up automatically. |
| `PROXY_DEAD_CLEANUP_INTERVAL` | `6h` | Base cadence of the automatic cleanup job, when scope is not `none` (shrinks under pressure when self-heal is on). The reaper runs this often to sweep dead proxies from the allowed sources. |

### 🩹 Self-Healing & Resource Pressure

| Variable | Default | Description |
| :--- | :--- | :--- |
| `URNETWORK_SELF_HEAL` | `0` (off) | Set to `1` to enable the pressure-based self-heal system: proportional URL-fetch pacing, probe concurrency scaling, pressure-scaled cleanup/reaper cadence, and AIMD proxy-pool sizing. Off by default: with self-heal off, every actuator behaves exactly as it did before this system existed. Toggle at runtime with `urnet-tools self-heal on`, `urnet-tools self-heal off`, or `urnet-tools self-heal status` (no restart required; the monitor starts sensing within ~30s). |
| `URNETWORK_IDENTITY_SELF_HEAL` | `1` (on) | Set to `0` at startup to stop automatic replacement of a client identity the platform removed. Same-ID renewal continues. Toggle at runtime with `urnet-tools set identity-self-heal off` or `on`. See [Automatic client identity recovery](#automatic-client-identity-recovery). |
| `URNETWORK_PROXY_AUDIT` | `0` (off) | Set to `1` to enable automated [proxy audit](#proxy-audit) and quality enforcement: parks paid and file proxies that grade as proven junk. Off by default (observe mode). Toggle at runtime with `urnet-tools proxy audit on\|off\|status\|release` without restarting or dropping sessions. |
| `URNETWORK_ADAPTIVE_GC` | - | **Not implemented in this line.** The miner has no GC governor (`miner/resource_config_warn.go:63-66`), and nothing reads this variable. The GOGC knob is set only by the profile tier default (`miner/profile_tiers.go`, `applyProfileGCPercent`) or by an operator-set `GOGC`. No memory-pressure tightening happens. |

The startup runtime-tuning line reports the live GOGC value. If it differs from the current `GOGC` environment value, the line says its source is unknown instead of attributing the live value to the environment. Check the process environment and startup logs before changing tuning.

### 📊 Monitoring & Telemetry

| Variable | Default | Description |
| :--- | :--- | :--- |
| `ENABLE_VNSTAT` | - | **Removed.** The image installs no vnStat and serves no port 8080, so this does nothing. See [Docker Deployment](https://github.com/full-bars/sn/wiki/Docker-Deployment). |
| `ENABLE_IP_CHECKER` | - | **Not in this image.** The IP-checker script is not packaged, so nothing prints your public IP at startup. |
| `/metrics` endpoint | auto (`9100`-`9103`) | The Prometheus metrics endpoint is enabled by default. In auto mode the listener binds loopback plus every Tailscale IPv4 address on bare metal, and every interface inside a container only when every address it holds is private or unique-local (a container that shares a publicly addressed network stays on loopback plus Tailscale), trying the first free port in `9100`-`9103`. Scrape `http://<host>:<port>/metrics` from Prometheus or any compatible collector. Override the bind address with `URNETWORK_METRICS=ip:port`; disable with `urnet-tools metrics off`. |
| `URNETWORK_PUBLIC_IP` | `<auto-detected>` in Docker, otherwise unset | A public address this host is reachable from, for example the NAT gateway in front of a home link. The Docker startup scripts set it from `ip.me`. The provider adds it to the [provider-local guard](#-provider-local-destinations), so a remote client cannot reach the router or the host through that address. Accepts one address or a comma-separated list of IPv4 and IPv6 addresses; an entry that does not parse is ignored. It does not change the actual egress IP. Node labels are not implemented in this line; see [Node-Identity.md](https://github.com/full-bars/sn/wiki/Node-Identity). |
| `URNETWORK_HEALTH_INTERVAL` | `5m` | How often the health heartbeat pulses: one `[health]` log line per pulse, plus the `heartbeat:` line it publishes into `proxy_health.state` (the stamp an external monitor checks to tell a wedged process from a quiet one — a heartbeat older than its own `stale_after` means the pulse loop stopped). Carries uptime, heap/sys MiB, goroutine, proxy and client counts. Accepts Go duration strings such as `10m` or `1h`. Minimum `1m`: a smaller duration is raised to `1m`, and only an unparseable value falls back to `5m`. |
| `URNETWORK_LOG_LEVEL` | `normal` | Startup log level: `quiet` or `normal`. A saved `urnet-tools set log-level` value wins over it. `quiet` hides the high volume per-request and per-contract lines. See [Log level](#log-level). |
| `URNETWORK_PPROF` | - | An explicit override of the diagnostics address, for example `127.0.0.1:6060`. Loopback diagnostics are on by default at `127.0.0.1:6060` through the `pprof` setting (`urnet-tools set pprof off` turns them off, `urnet-tools set pprof 127.0.0.1:7000` moves them). When this variable is set it decides the address and the `pprof` setting waits. Only literal loopback IPs are accepted. |
| `URNETWORK_PROXY_BENCHMARK` | - | **Not implemented in this line.** Nothing in the tree reads this variable, so setting it enables no per-proxy latency probes. |
| `URNETWORK_PROXY_BENCHMARK_ENDPOINT` | - | **Not implemented in this line.** Nothing in the tree reads this variable. |
| `URNETWORK_AUTH_UNLIMITED` | `false` | Bypass the auth rate limiter; every auth attempt fires immediately. Equivalent to creating `~/.urnetwork/fast_auth`. Only for trusted or benchmark environments. |
| `URNETWORK_SHM_LOG` | `/dev/shm/urnetwork.log` | **Not implemented in this line.** Nothing reads this variable. The RAM log path is fixed at `/dev/shm/urnetwork.log` (`miner/shmlog_fallback.go:11`, `miner/cmd_logs.go:26`), so setting it changes nothing. |
| `URNETWORK_PROXY_HEALTH_DIR` | `<home>/.urnetwork` | Directory for persistent `proxy_health.state` and `proxy_traffic.state` files (Docker: `/root/.urnetwork`). Health files only — `billable_rate`, which `urnet-tools update --idle` polls, always lives in the state dir (`URNETWORK_STATE_DIR`, else `<home>/.urnetwork`), so relocating health files never hides the rate from `idle-update`. |
| `URNETWORK_CONTAINER` | unset | Set to `1` to mark the process as containerized when `/.dockerenv` is absent (Podman, Kubernetes and other runtimes). A container counts as a restart supervisor for the thrash watchdog's exit 75. |
| `URNETWORK_CONTAINER_NAME` | `<container-id>` | Container name used in copy-paste `docker exec <name> tail -f` hints for RAM logs. |
| `WARP_HOST` | `<hostname>` | Override the host string reported by the warp status endpoint. Diagnostic only. |

## 📄 `proxy_probe.json` (Stage-1 Gate)

Location: `~/.urnetwork/proxy_probe.json`. Controls the stage-1 table-probe
quality gate for URL-source proxy admission (see
[Proxy URL Sources](https://github.com/full-bars/sn/wiki/Proxy-URL-Sources#stage-1-quality-gate)). All
fields are optional; omitted fields keep their default. The file is
re-read on a short cache (a few seconds), so changes take effect without
a restart.

| Field | Type | Default | Meaning |
|---|---|---|---|
| `enabled` | bool | `true` | Kill switch. `false` disables stage-1 entirely; proxies are admitted on stage-0 alone. |
| `sample_width` | int | `12` | Intended sample base width, in destination-table hosts. |
| `min_sample_width` | int | `0` | The small width a probe starts at. The paid grader forces 6. A clean verdict settles here and spends almost no probe bandwidth. |
| `max_sample_width` | int | `36` | Upper bound adaptive sample growth may reach for a borderline proxy. |
| `timeout_ms` | int | `4000` | Per-target dial timeout, in milliseconds. |
| `pass_bar` | float | `0.6` | Minimum score (fraction of successful dials) required for admission to the auth queue. |
| `preferred_bar` | float | `0.9` | Score threshold above which a proxy is marked preferred tier. |
| `border_line_band` | float | `0.15` | Half-width around the pass bar that counts a proxy as borderline. A borderline score grows the sample toward `max_sample_width`; a score farther away is a decisive verdict and stops at the base width. |
| `max_paid_probes_per_tick` | int | `200` | Cap on how many paid/file proxies one 5-minute scoring sweep probes. |
| `stage0_liveness` | bool | `false` | One-dial SOCKS5 and API reachability gate before a sample block. The paid grader forces true. |

Example, disabling the gate entirely:

```json
{"enabled": false}
```

## 📝 Critical Event Log

The provider writes a per-process event log to `~/.urnetwork/events.log` (on disk, not RAM: survives restarts). It records STARTUP, SIGNAL, PROVIDER EXIT, PANIC, and FATAL events. Capped at 1 MiB with automatic rotation.

```bash
cat ~/.urnetwork/events.log
```

## 🔌 Control Socket & Runtime Settings

*(systemd and native installs)*

| Path | Purpose |
| :--- | :--- |
| `~/.urnetwork/provider.sock` | Unix domain socket, owner-only `0600`. The live control plane `urnet-tools` talks to. |
| `~/.urnetwork/provider_state.json` | Persisted runtime state. The provider is its single writer (atomic temp file + rename). |
| `~/.urnetwork/provider_state.db` | bbolt store. Holds the lifetime totals, the client count, the identity event record, the settings and the extender activation. The provider is its only writer and holds an exclusive lock while it runs. See [Lifetime counters](#-lifetime-counters). |
| `~/.urnetwork/pending_overrides.json` | Queue for changes made while the provider is stopped. Flock-guarded (the same lock the provider takes when it consumes the queue, so a change written during the merge cannot be lost). The provider renames it to `pending_overrides.claimed.<seq>.<id>` before it applies anything, saves the values with a receipt for that file in `provider_state.json`, then removes the claimed file. A queued change is applied once across crashes, restarts and hot swaps. The guarantee covers a process crash and does not cover a power loss. After a power loss that undoes the removal of a claimed file, the file can come back without its receipt. The provider replays nothing from it and stops applying queued changes at that file, and the log names it. Remove that file to continue. A claimed file that is still there after a start is one the provider could not apply, could not archive the refusals for, or could not remove after it saved the values and the receipt. The last case is harmless: the receipt stops a replay and the next merge removes the file. The Log Message Reference lists the log line for each case. |
| `~/.urnetwork/pending_overrides.rejected.json` | Queued changes the provider refused when it read the queue. A plain JSON list of `op`, `key`, `value`, `reason` and `at`, newest 50 kept. The provider checks a queued value with the same grammar a socket `set` uses and caps it at 4 KiB. The reason is the provider's own message, cut at 200 bytes on a character boundary so the file stays readable. It is never deleted automatically: fix the value, run the command again, then remove the file. If the provider cannot write this file, the other queued values still apply and the claimed file stays until the refusals are archived. |

```bash
urnet-tools set                     # list current overrides
urnet-tools set proxy-url-refresh 30m # change one, live, no restart
urnet-tools set proxy-url-refresh off # clear it
```

**Confirming a change landed.** The provider logs every accepted and rejected
change, which is the authoritative signal rather than the CLI's exit code:

```text
⚙️ [control] set proxy-url-refresh=30m (was unset)
⚙️ [control] applied 2 queued override(s) from pending_overrides.claimed.00000000000000000001.4f1c0a9e7d2b4c6f8a0e2d4b6c8a0e2d: profile=v8, cleared gogc
❌ [control] set gogc=abc rejected: ...
❌ [control] rejected queued override (key="h3" op="set"): h3: must be off, direct, ... Kept in pending_overrides.rejected.json
```

`profile` and `ramlogs` still require the restart that `urnet-tools` performs
for you: buffer and worker sizing is baked into objects allocated once at
startup, and ramlogs is a live stdout redirect. `smart_dialer` no longer does.
The probes that measure the alternatives run in one background scheduler over
the distinct egress paths rather than one loop per identity, so the socket
starts it when the preference goes on and cancels and joins it when it goes
off: the change applies to the running provider with no restart. The value is
set through the socket either way, so `urnet-tools set` and `status` stay the
single source of truth.

> [!TIP]
> `urnet-tools status` reports whether the socket is actually bound. A running
> PID with no reachable socket can mean that the provider is still starting,
> that another process holds the socket, that the socket stopped answering, or
> that the bind failed during a takeover. While another process holds the
> socket, the provider tries again every second. It checks a bound socket every
> 30 seconds and binds it again if it does not answer. A first bind that fails
> for any other reason is not retried: at a normal start the miner stops with
> the error, and after a takeover it keeps running without the socket. The
> provider log names the cause. See the [log message
> reference](https://github.com/full-bars/sn/blob/main/docs/Log-Message-Reference.md).

### Log level

`urnet-tools set log-level quiet` hides the high volume lines the connect client writes, live and persisted: the successful `[net][s]select` line, the `[contract] acquired` and `contract set` lines and the pool tag lines. A `[health][backend]` summary comes every 5 minutes instead. `urnet-tools set log-level normal` brings the lines back. `off` clears the key back to `URNETWORK_LOG_LEVEL`, which is `normal` when unset. A `[health][backend]` warning when a proxy stops reaching the backend shows at both levels, and at `normal` it is coalesced to at most one warning and one recovery line every 5 minutes. Errors, warnings and state changes stay. See the [log message reference](https://github.com/full-bars/sn/blob/main/docs/Log-Message-Reference.md).

To start quiet, set `URNETWORK_LOG_LEVEL=quiet` in the service environment.

We do not recommend `quiet` while you are troubleshooting. It hides lines that can help find the problem. Run `urnet-tools set log-level normal` first. It applies without a restart.

### Memory and listen address keys

These runtime keys apply through the control socket, like the other `urnet-tools set` keys.

| Key | Values | Effect |
| :--- | :--- | :--- |
| `oom-cap` | `on`, `off`, `shadow` | The OOM-aware start cap. `shadow` is the default. It logs what the cap would do and does not enforce it. `on` enforces the cap. `off` is the kill switch and forgets the standing cap. |
| `mem-shed` | `on`, `off`, `shadow` | The memory shed. When the live heap plus stacks stays at its memory limit and the host is short of memory for ten minutes, it lowers a running-proxy cap by about 5 percent (rounded up) every 5 minutes, never below 50 proxies and never more than 30 percent of the starting pool in a day. It stops for an hour when a step frees too little, waits during a thrash escalation, lets the pool regrow slowly to 90 percent of the starting level when the host is calm, and the cap expires a day after the last step. `shadow` is the default and only logs `[proxy][memshed]` lines. The cap sheds the lowest ranked proxies first, so a newly added proxy with no earnings history can go before an old idle one. Keep `shadow` until you have compared its log with your own trims. |
| `gomemlimit` | bytes, for example `256MiB` or `1GiB` | The Go runtime memory limit. |
| `metrics-listen` | `auto` or `ip:port` | The `/metrics` listen address. `auto` is the default. It binds loopback and every Tailscale IPv4. A container whose addresses are all private binds `0.0.0.0`. A container that shares a publicly addressed network uses loopback and Tailscale. An explicit address is used as it is. `off` clears the value back to `auto`. A change rebinds a running listener with no restart. |

To set a key, run `urnet-tools set <key> <value>`. To read it back, run `urnet-tools get <key>`.

```sh
urnet-tools set oom-cap shadow
urnet-tools get oom-cap
urnet-tools set gomemlimit 1GiB
urnet-tools set metrics-listen auto
```

If the command cannot reach the provider, run `urnet-tools status` to see whether the control socket is bound, and read the provider log. A change made while the provider is stopped is queued and applies on the next start.

The records that `oom-cap` writes are in [Monitoring](https://github.com/full-bars/sn/wiki/Monitoring#records-of-capacity-decisions-and-enforcement).

### TLS ClientHello

Run `urnet-tools set tls-hello go` to use Go's TLS ClientHello for new
connect TCP connections. Run `urnet-tools set tls-hello chrome` to use the
Chrome profile. The aliases `off` and `on` mean Go and Chrome and are also
the stored values. The change applies live. Established connections keep
the hello they used, and connect uses Go for TLS settings that the Chrome
profile cannot support.

The control socket's `clear` command for `tls_hello` restores
`URNETWORK_TLS_HELLO`, which defaults to Chrome. `urnet-tools set tls-hello off`
stores Go, which is a value and not a clear, so `off` cannot go back to the
unit. Use `urnet-tools unset tls-hello` for that: it clears the key, applies
live when the provider runs and queues a clear when it does not. If the provider is
stopped, `set` queues the value. One-shot miner commands such as auth and
claim use it on their first connect dial. The provider persists the queue when
it starts. The `tls hello` row in `urnet-tools status` and the
`urnet_tls_hello_info` gauge show the running selection and Chrome profile
version.

### Platform server check

The miner checks that it talks to the real platform. The check uses
post-quantum signatures and runs beside the normal certificate check. The
[design](https://github.com/full-bars/connect/blob/main/PLATFORM-AUTH.md) describes it.

| `urnet-tools set platform-auth` | What the miner does with a failed check |
|---|---|
| `default` | It counts the failure and warns about it. The connection goes on. |
| `on` | It refuses the connection. |
| `off` | Nothing is checked or asked. |

Enforcing comes later. For now the check ships permissive: it warns and never
refuses by default. A future release will change the default to enforcing.

- The checked hosts are the api and connect hosts under `bringyour.com` and
  `ur.network`, on the direct slot and on proxy slots. Custom urls are never
  checked.
- The alternative HTTP/3 path (the `alt` host) has no check. With `default`
  it is used as before. With `on` the miner does not use it. If your network
  lets only that path through, `on` leaves the miner without API access.
- `on` takes the miner offline while the check fails, for example behind a
  server front that ends TLS itself, or with a clock that is wrong by more
  than 10 minutes.
- The change applies live. Turning `on` closes the open connections that did
  not pass the check and dials them again. A dial or request already in flight
  finishes as it started. The other values apply to new connections.
- A claim daemon reads the setting at start. Restart it to apply a change.
- `urnet-tools sn-status` and `urnet-tools proxy doctor` also refuse under
  `on`. They read the stored or queued value, or `URNETWORK_PLATFORM_AUTH`
  from their own shell, and do not see a value set only in the miner service's
  environment.
- The check proves who the server is. It does not look at the key exchange, so
  it gives no post-quantum confidentiality.
- With the check on, requests to the platform also carry a count of the check
  results.
- `urnet-tools unset platform-auth` returns to `URNETWORK_PLATFORM_AUTH`.
- `urnet-tools status` shows the setting and the result.

### Secure DNS backup servers

When the default DoH servers do not answer, the miner asks backup DoH
servers. They are on by default. Each server asked learns the names.
The backups are AliDNS, DNSPod, Yandex, DNS4EU and AdGuard. All but DNSPod
are also asked over IPv6.

Run `urnet-tools set dns-backup off` to turn the backup servers off. The
change applies live and is saved. A restarted provider replays it before its
first lookup, and one-shot commands such as auth, claim, wallet, sn-status
and proxy doctor read it when they start. `claim-daemon` reads the setting
only when it starts, so restart it after a change. A request already sent
still finishes, and an answer already cached is used for up to a minute.
Run `urnet-tools set dns-backup on` to turn them back on. `off` is a stored
value, not a clear, so `urnet-tools unset dns-backup` clears the key and
returns to the default.

The setting belongs to one operator state directory. With `--all-operators`,
each operator child has its own state directory and setting: `off` in the base
directory does not reach the children, and a new operator starts with the
default on.

### Transport datagrams

sn runs the platform transport over H3 (QUIC). QUIC DATAGRAM (RFC 9221) lets the
platform send small frames on an unreliable lane so one lost packet does not
hold up the frames behind it. Which identities run H3, and whether H3 offers
DATAGRAM, are two operator settings.

**Which identities run H3.** The `h3` key takes four values and applies live,
with no restart.

| Value | Meaning |
| :--- | :--- |
| `off` | No identity runs H3. |
| `direct` | The direct (native) identity only, which is what the sibling forks do. |
| `<int>` | The N best proxies, best first, by grade then earnings. N is a positive integer. The number caps the PROXY set only: while direct providing is on, the direct identity is additionally eligible and does not consume one of the N, so `h3 = 10` with direct on runs ten H3 proxies plus the direct identity. |
| `all` | Every identity. This is the default, matching sn before the key existed. |

`on` is kept as an alias for `direct`, `0` as an alias for `off`, and `auto`
as an alias for `all`. Any other
zero spelling (`00`, `+0`) is rejected rather than read as a count, because a
count of zero would keep the direct identity eligible and mean `direct` instead.
Set it with `urnet-tools set h3 direct` (and so on). A number caps the proxy set
only: while direct providing is on, the direct identity keeps H3 on top of the
cap and never consumes one of the N, because it is the baseline path and costs
one carrier. So `h3 = 10` with direct on runs ten H3 proxies plus the direct
identity, eleven carriers in total. A change reconnects only the identities
that join or leave the set; the rest keep their connections.

The `[health]` line carries `h3=<mode>`, `h3_set=<n>` and `h3_proxies=<m>`.
`h3_set` is the grand total of running identities that run H3, which is the
proxies plus the direct identity; `h3_proxies` is the proxy count only. On the
relaying provider, `/metrics` carries the same split as `urnet_h3_set_size`
(the grand total) and `urnet_h3_proxy_set_size` (proxies only), alongside
`urnet_h3_mode_info`. The miner exports none of those three yet: its H3 metrics
seam is unwired, so a scrape from a miner omits the whole family rather than
reporting a mode it cannot size (see [Monitoring.md](https://github.com/full-bars/sn/wiki/Monitoring)).

**Whether H3 offers DATAGRAM.** QUIC DATAGRAM is always on at the upstream
default in this build: the offer is made on every H3 connection, and a server
that accepts sends its small frames to this provider as datagrams while a
server that does not understand the offer echoes it back and the connection
runs on the plain stream. There is no toggle and no environment variable.

The `h3_datagram` and `h3_datagram_send` control keys are accepted so 3.23-fix
tooling does not fail, but they change nothing here: setting either one returns
an explicit acknowledgement that datagrams stay on at the upstream default
instead of claiming an effect the pinned connect revision cannot provide.
Clearing them restores the same always-on default.

Which identities carry the datagram-capable H3 connections follows the `h3`
set above.

### Peer-to-peer source checks

Two rules guard frames that arrive on a direct peer-to-peer lane, which is a
lane opened to one peer by the stream signaling. Both are runtime keys and
apply live with no restart. Neither has an environment variable.

| Key | Values | Effect |
| :--- | :--- | :--- |
| `p2p-forged-source-drop` | `on`, `off` | Whether a frame on a direct peer-to-peer lane that names the platform id or this client's own id is dropped before decode. A relayed frame can never legitimately name either. On by default, and `off` is the kill switch. Drops are counted per kind in `urnet_p2p_forged_source_drops_total`. |
| `p2p-source-binding` | `off`, `count`, `drop` | What to do with a frame on a lane bound to one peer that names a different source. `drop` is the default in this build, because a bound lane carries only its adjacent peer's frames and discards mismatches before decode. Switch to `count` if the node relays multihop streams on a P2P leg or if you want to measure mismatched frames without dropping them. Transit traffic is not measured by these counters, and there is no `forwarded` outcome. Under `count`, zero `decoded` over an observation period means only that no mismatched frame ending at this node was counted as decoded in that time. It does not prove that no multihop stream ended here, because such a frame can also count as `rejected`. `off` counts nothing and never drops by this rule. |

The kill switch is separate from the binding rule. With `drop` set, a frame
that is not the bound peer is still dropped, so the way to restore delivery on
a bound lane is `p2p-source-binding count` or `off`, not the forged drop key.

```sh
urnet-tools set p2p-source-binding count   # measure, deliver, and count
urnet-tools set p2p-source-binding drop    # enforce: discard before decode
urnet-tools set p2p-forged-source-drop off # kill switch for the platform/self drop
```

Both keys are persisted, so they survive a restart. A change made while the
provider is stopped is queued in `pending_overrides.json` and applied on the
next start, before any provider builds a transport. The counters are in
[Monitoring](https://github.com/full-bars/sn/wiki/Monitoring#metrics-for-peer-to-peer-source-checks).

### Peer session and receive sequence limits

Three automatic transport limits bound per-peer memory in `connect`. None of
these values is exposed through `urnet-tools` or environment variables; the
provider sets them automatically at startup.

| Limit | Default | Applies in | Notes |
| :--- | :--- | :--- | :--- |
| Per-peer handshake inbox | `512 KiB` | All modes | Fixed upper bound on buffered handshake bytes per peer. |
| `MaxSessionCount` | `1` slot per MiB of RAM (`4096` floor, `32768` ceiling) | `Opportunistic` and `Required` session modes | Bounds live per-peer encryption sessions (a benchmark measured about `1.8 KB` of heap per session). The session layer defaults to `EncryptionModeOff`, so this cap only applies when enabled. At the cap, new peers are refused with no plaintext fallback. |
| `MaxPeerSequenceCount` | `1` slot per MiB of RAM (`4096` floor, `32768` ceiling) | All modes | Bounds live ordinary peer receive sequences (a benchmark measured about `9 KB` of heap per sequence). |

Effective RAM is read from the cgroup v2 limit, then cgroup v1 inside a
container, or the host total on other platforms. An unreadable value maps to
the `4096` floor.

Control sources never count toward `MaxPeerSequenceCount` and bypass them. A live peer that retries or replaces its own sequence is not refused at the limit, up to twice the limit while retiring workers exit. Retiring workers
count until they exit, and refused peers release their queue budget.

The limits apply to each client, because every client owns its own receive buffer and session manager. A process that runs several clients applies them to each client separately, so the memory rule bounds one client and not the whole process.

## 🔐 Provider-local destinations

The provider role refuses remote client traffic to addresses that belong to the provider's own host or its links. The rule ships in the pinned `connect` library and has no on or off switch. The widths below are narrower than the rule upstream ships, and they are a temporary choice while the long term design is undecided. The open question is how much of the host's subnet the rule should block, and whether a refusal should be reported.

- **Blocked:** the public IPv4 address of every interface, up or down, and its whole interface subnet only when that subnet is `/28` or narrower, such as a static block or a point-to-point uplink (a wider public subnet is a shared segment, so a neighbor on it stays reachable); the `/56` around every public IPv6 interface address, never narrower than its `/64`, so a `/128` from DHCPv6 still covers its `/64`, and an interface prefix wider than `/56` is kept as reported down to `/48`, so a `/32` or a `/0` on a tunnel adds only the `/56`; the public addresses the platform observes for this host, which behind a NAT is the router's public address, and the addresses in `URNETWORK_PUBLIC_IP`, an IPv4 one as itself and an IPv6 one as its `/56`; and the service anycast addresses `192.0.0.9`, `192.0.0.10`, `2001:1::1`, `2001:1::2` and `2001:1::3`.
- **Checked at the packet and at the socket.** The packet check runs first. The NAT dials the numeric destination again before it opens a socket, because a host address can change in between.
- **Extender forwards.** A forward dial of the extender role is judged after the name resolves, so a name that points at this host or at a non-public address is refused before a socket connects.
- **Reasons.** A known local address is refused with `provider-local` as a drop. The refusal is not reported as abuse, because the consumer may only have asked for a neighbour and did nothing wrong. Refusals by other rules still report.
- **Before the first address read.** Until the host's interface addresses have been read once, every other public destination is allowed. The service anycast addresses and the published addresses are local from the start, because they need no read. A refused read logs one warning and the first read after it logs one recovery line; both are in the [log message reference](https://github.com/full-bars/sn/wiki/Log-Message-Reference).
- **Not blocked.** Same-network (`Network` mode) traffic bypasses the guard, so a user's own devices still reach their own LAN. The client role has no guard.
- **Fresh addresses.** The address snapshot refreshes every 30 seconds and about a second after a network change. A failed later read keeps the last good snapshot.
- **No local signal.** A refused packet is not written to the provider log and adds no metric in this line. The provider diagnostics a client reads carry the blocked packet and byte counts and the policy generation, not the reason string.

Do not point a client at the provider host as a test. Use a destination on another network.

## 🧮 Lifetime counters

The provider keeps all-time counters in `provider_state.db` (bbolt). They survive a restart, a reboot, an update and a hot swap.

- **Traffic.** Billed and moved byte totals. An older build wrote them to `lifetime_metrics.json`; the first start imports that file once and leaves it on disk. A store that predates moved totals starts that total at zero.
- **Operational counters.** Sessions by encryption, acquired contracts, and proxy recovered and lost transitions. `/metrics` exports them as the `urnet_lifetime_*` family, with the start time and an approximate flag; see [Monitoring](https://github.com/full-bars/sn/wiki/Monitoring#lifetime-counters).
- **Unique clients.** Clients for all time, the last hour and the last day. Client IDs stay in memory, are dropped 24 hours after their last observation and are never written to disk. Only the count and its start date are saved. A client counts again when it returns after 24 hours or after a restart, and the hour and day figures start empty after a restart.
- **Flush.** Traffic totals flush at most every 5 minutes and on exit. A hot swap hands the totals to the successor before the old process exits.
- **Where to read them.** The traffic block of `urnet-tools top` shows the billable lifetime total. The control socket's `snapshot` command carries `unique_clients`, `traffic.lifetime_total_bytes` and, when the store recorded an exact start, `traffic.lifetime_traffic_since`.
- **Reset.** `reset_lifetime_traffic` zeroes the billed and moved totals and starts a new traffic generation; the operational counters stay. `reset_unique_clients` starts the client count again. Both are control-socket commands and require the value `RESET`.
- **Restore.** The store is single-writer. Stop every provider process before you restore an older copy. If a copy does arrive under a running process, the next write keeps the higher billable and moved totals that process already counted when the copy carries the same traffic epoch; a copy from another epoch is a reset and is taken as it stands.

## 🎛️ Profile Selection

| Profile | Docker Value | Best For | RAM |
| :--- | :--- | :--- | :--- |
| Auto | `URNETWORK_PROFILE=auto` | Recommended zero-config mode (auto-selects Low/Balanced/Perf/Extreme by RAM) | Any |
| Turbo V8 | `TURBO=v8` or `URNETWORK_PROFILE=turbo-v8` | Maximum throughput, dedicated servers | 16 GiB+ |
| Turbo V4 | `TURBO=v4` or `URNETWORK_PROFILE=turbo-v4` | High throughput, well-provisioned VPS | 4-16 GiB |
| Default | unset | General use | 2-4 GiB |
| Eco | `URNETWORK_PROFILE=eco` | RAM-constrained, full throughput | 1-2 GiB |
| Lowmem | `URNETWORK_PROFILE=lowmem` | Minimum RAM, reduced throughput | < 1 GiB |

The profile names and their effects are summarized above.

## 🔎 Proxy capability scan

`urnet-tools proxy scan` refreshes UDP relay and IPv6 capability for every online proxy on one provider. It also checks the box's own native egress. Press `S` in `urnet-tools top`, or use the Capability scan row in the `m` menu, to start the same command on the selected provider.

The scan forces due UDP checks without changing stored result times, using its own sixteen socket slots so normal checks and their limits stay as they are. IPv6 probes run through the miner's single v6 pin controller and write to its existing v6 ledger; the scan does not create a second verdict registry or change pinning. Under pressure the scan pauses for up to ten minutes before stopping with a deferred note, and its deadline never exceeds six hours.

A partial scan keeps its start stamp in the miner's `proxy_udp_state.json`; the next `proxy scan` continues with proxies that have no result newer than that stamp. Status and top show scan progress and the direct UDP and IPv6 result. The direct result is display only and never affects routing, grade, trim or admission. A restart cancels a running scan. The scan reports itself in the event list and the menu note and leaves the heatmap style alone.

## 🩺 Viewing proxy health

You can view the full list of never-up and dropped proxies, as well as a live event log of proxy state transitions:

*   **Host**: Run `urnet-tools proxy health`.
*   **Docker**: See [Docker Deployment](https://github.com/full-bars/sn/wiki/Docker-Deployment) for the `proxy-health` command.

> [!NOTE]
> The proxy health files are stored in `URNETWORK_PROXY_HEALTH_DIR` (defaults to `<home>/.urnetwork` or `/root/.urnetwork` in Docker). Heartbeat intervals are tied to `URNETWORK_HEALTH_INTERVAL` (defaults to 5m).

> [!NOTE]
> **Reading the heartbeat for stall detection.** `proxy_health.state` carries two stamps: `Updated:`, written by the 60-second status writer, and `heartbeat.at`, written by the pulse. They move independently, but they reach disk through the same writer, so the two failure directions are not equally visible. If the pulse stalls and the writer keeps running, `Updated:` advances while `heartbeat.at` freezes past `stale_after_seconds` — that is detectable from the file alone, and it names the pulse loop. If the status writer stalls while the pulse keeps running, nothing is written at all: both stamps freeze at their last written values, and a file monitor cannot tell a wedged writer from a wedged process. Treat a stale heartbeat as "the pulse loop, or everything that feeds this file, has stopped", and pair it with an out-of-process liveness check (systemd's watchdog, or the `[health]` lines still arriving in the log) when you need to name the failing part. The history-store prune runs on its own loop at the same cadence, so a slow disk delays a prune rather than a stamp.

> [!NOTE]
> The status server (served on the provider's `--port`) sets `ReadHeaderTimeout: 10s` and `IdleTimeout: 120s`, matching the provider, so dribbled-header (Slowloris-style) clients cannot hold connections open indefinitely; `WriteTimeout` is deliberately unset so live streams are not killed.

## 🩹 Pressure system (self-heal)

`URNETWORK_SELF_HEAL=1` (or `urnet-tools self-heal on` at runtime) turns on a resource-pressure monitor that scales several actuators proportionally instead of gating them on/off. It's off by default.

**Sensors** (sampled every 30s, worst-of-N combined, then smoothed with an asymmetric EWMA: fast to react, slow to relax):
- `/proc/pressure/memory` and `/proc/pressure/cpu` (PSI `some avg60`), where available
- `MemAvailable / MemTotal` from `/proc/meminfo`
- `loadavg1` per core (fallback where PSI is unavailable)
- Self-signals: goroutine count and heap fraction of the configured `max-memory` soft limit

These combine into a single smoothed pressure score in `[0, 1]`. A self-inflicted blowout (heap ≥90% of the soft limit, or ≥25,000 goroutines) pins the score to `1.0` immediately, bypassing smoothing.

**Actuators**, all driven off that one score:
- URL-fetch pacing stretches from 1× to 8× the configured interval as pressure rises (replaces the old binary skip-at-threshold gate)
- Proxy probe concurrency scales down toward a floor of 1 worker
- The dead-proxy cleanup job and the reaper's stale re-probe window both run *more* often under pressure (6h → 1h and 3h → 1h respectively): cleanup and the reaper shed load, so pressure is exactly when they should run harder, not less
- An AIMD pool controller adjusts a persisted `TargetPoolSize` (stored in `proxy_url.json`) every 5 minutes: +25 proxies when calm, ×0.7 after two consecutive high-pressure samples (floor 50, capped by `PROXY_URL_MAX`). Shrinks evict the worst URL-sourced proxies first (dead, then degraded tiers, then healthy ones by ascending traffic) with a 1h re-admission backoff. This learned target only caps admission while self-heal is enabled.

### Swap-thrash watchdog

Memory pressure alone does not mean the box is thrashing. The watchdog watches for the signs that it is: PSI memory `full` (tasks stalled on memory), swap activity (`pswpout`/`pswpin` rates), page refaults, and direct reclaim. It keeps one state, `calm -> under-pressure -> thrashing -> critical`, and acts in steps:

- **Freeze growth** first: no new pool admissions while the condition holds. Nothing is lost yet.
- If the condition persists, the watchdog **restarts the provider** in a supervised way: the process exits with status 75 and the service manager restarts it. This is the only automatic restart the watchdog performs. It is capped at 3 restarts per 24 hours with a growing backoff (30m, 2h — a third rung is reserved for if the daily ceiling ever rises), skipped while a hot-swap is draining, and it refuses to act when the swap belongs to another process on the box.
- A restart leaves a **thrash cap** (`~/.urnetwork/thrash_cap.json`): the next start begins with a smaller pool so it fits in RAM — about 60% of what was running before the restart, at least one proxy — and the cap holds until the box shows it has recovered. Once the hold window elapses, the cap lifts only if the watchdog is calm and memory headroom sits 25% above the low-headroom threshold; a recovered box then relaxes in stages (+20% per clean window) towards the capacity it held before the cut, and clears when it reaches it. A box that is still thrashing keeps the cap however much time passes. Nothing running before the restart sets no new cap (there is nothing to protect).

The supervised restart needs a service unit that restarts on exit status 75. The shipped units use `Restart=on-failure`, which covers it. If you override the unit with a drop-in, use `Restart=on-failure` or `Restart=always`, keep 75 (or its name `TEMPFAIL`) out of `RestartPreventExitStatus`, and do not mark 75 a success in `SuccessExitStatus` — under `Restart=on-failure` systemd would then treat the watchdog exit as a clean stop. The installer warns when a drop-in weakens any of this.

**In a container** the watchdog counts the container as a supervisor, the same as systemd, with no extra switch beyond self-heal. A container is recognised by `/.dockerenv`, or by `URNETWORK_CONTAINER=1` on runtimes without that file (Podman, Kubernetes). Use a restart policy that restarts on exit (`restart: unless-stopped` or `always`, or the shipped start scripts, which restart on exit 75 after 5 seconds). Before exiting, the watchdog proves that `~/.urnetwork` can be written and read back within a short timeout. If it cannot, it logs a `persist-failed` alert and does not restart, because a self-exit without its throttle record could loop. Keep `~/.urnetwork` on a persistent volume so the 3 restarts per 24 hours ceiling survives the restart.

Where there is no watchdog to starve the same detection still runs, with a different action: a container's start script restarts the provider on exit 75 but has no sd_notify watchdog, so after 10 minutes without a tick the provider exits with status 75 itself and the container restarts it. It leaves the same lean start cap and counts against the same 3 per 24 hours ring, and the switch, the 30 minute startup grace and the resolution handling are identical to the systemd path; with self-heal off it logs what it would have done and keeps running. The exit is refused when the state directory holding `thrash_cap.json` is not writable, because a mounted volume that does not survive the restart would reset the throttle on every restart.

All of this rides the existing self-heal switch (`URNETWORK_SELF_HEAL=1` or `urnet-tools self-heal on`). Off means off for actions: with self-heal off, the watchdog still senses and logs, so you can watch it work, but it never restarts anything.

**The miner runs the same watchdog.** `miner provide` carries the same ladder, gates, thrash cap (`<state dir>/thrash_cap.json`, honoured by the launch and reload trim alongside the OOM cap and the operator's `proxy_trim`), exit status 75 and 10-minute liveness self-exit as the provider. Its supervisor is the miner image's start script (which restarts on 75 after 5 seconds) or a systemd unit that restarts on failure; on a host with neither, the stall is detected and logged but never acted on, because a self-exit would not be restarted. The status file is `<state dir>/thrash_status` (`URNETWORK_STATE_DIR` honoured, `~/.urnetwork` by default) and the log lines start with `[miner][thrash]`; the escalation's restart line is written to `events.log`.

Where to look:
- `urnet-tools status`'s live block prints the current reading as one sentence (the `summary` field the provider persists to `~/.urnetwork/pressure_status`).
- `~/.urnetwork/thrash_status` carries the machine-readable state for tooling.
- Log lines start with `[proxy][thrash]`.

### Proxy audit

The paid and file proxies you supply are graded A to F by a probe from this box. With proxy audit **on**, the audit engine uses that grade to rest proxies that are proven junk, so their slots are not wasted. With proxy audit **off** it only watches and logs what it would have done, so you can see its judgement before you let it act. It also stays in observe mode when hot restart is off, because every relaunch would then mint a new client identity.

A proxy is **parked** (stopped, and not relaunched until its backoff ends) only when all of these hold:

- Its last two grades, from separate probe passes taken after the provider started, both scored 0.4 or lower. Tier F is anything under 0.6, but only 0.4 or lower counts as proven junk, and any grade above 0.4 in between resets the count.
- It is running, has no active clients, and has not earned recently. **Idle alone never parks a proxy.** A well-graded idle proxy is simply not being assigned traffic and is left alone; idle and earnings can only protect a proxy, never condemn it.
- The pass can be trusted: at least half of your proxies could be graded from this box, and there was no sudden mass failure (more than 40% of fresh grades bad at once, or twice the recent norm), which points at the box or its network rather than at the proxies.

Limits: at most 3 parks per 5-minute pass, at most 15% of your paid set per 24 hours (rounded up, so always at least 1), and proxy audit never parks a box down to fewer than `max(10, half)` running paid proxies. **A box with 10 or fewer running paid proxies therefore never parks anything.**

Backoff grows each time the same proxy is parked again: 6h, 12h, 24h, 48h, then 7 days, each varied by up to 25% so a batch does not return at once. A parked proxy returns early when it regrades to 0.6 or better after at least an hour. Turning proxy audit off returns everything it parked: it is released within one 5-minute pass, and the proxy is relaunched by the next reload, within about an hour (a reload is forced hourly). A regrade-based restore has the same lag. Parks are held in memory, so a provider restart returns them all and the evidence starts again.

A parked proxy is marked `parked` in `proxy.state`. It stays in your proxy file. Dead-proxy cleanup and `proxy remove-dead` never collect it in any category (dead, inactive, degraded or auth-failing, including the auth-failure check that `--degraded` turns on by default).

`urnet-tools proxy audit status` shows whether audit is observing or acting (and, when observing, whether proxy audit or hot restart is the switch that is off), what is parked and for how long, and why a pass parked nothing. On Linux, `urnet-tools status` shows the count in the unit's status line (`3 parked by proxy audit`); parked proxies do not make it read `partial`.

Proxy audit **pauses** when your paid proxy list cannot be read or is empty, since that list is what proves a proxy is yours to park. That is usually one skipped 5-minute pass while the file is being edited, but a missing or unreadable file keeps it paused until fixed. It logs `[proxy][audit] paused` and `resumed`, shows `proxy audit: PAUSED` in `proxy audit status`, and adds `proxy audit paused` to the unit's status line. Turning proxy audit off still releases parks while paused. The same is exported as `urnet_proxy_audit_*` gauges (see [Monitoring](https://github.com/full-bars/sn/wiki/Monitoring)). Log lines start with `[proxy][audit]`.

Toggle or inspect at runtime:
```sh
urnet-tools proxy audit on
urnet-tools proxy audit off
urnet-tools proxy audit status
urnet-tools proxy audit release <addr>
urnet-tools proxy audit release --all
```

> [!NOTE]
> The ramp anchors (PSI 10%/60%, MemAvailable 25%/5%, load 1.0/3.0 per core, etc.) are properties of what each metric means: e.g. "a box stalled on memory 60% of the time is exhausted" holds regardless of core count or RAM size. They are not per-server capacity tuning knobs.

## 🔐 Authentication backoff

When a start has no authenticated slot and every slot failed with a credential
rejection or a 429, the miner records the failure in
`<state>/auth_backoff.json` and waits before the next login: none for the
first 9 failures, 60 seconds from 10, and 300 seconds from 20. The time
already spent restarting counts against the wait.

After 30 failures spanning at least 2 hours the node stops with exit 79
(`minerExitAuthStopped`). Under systemd the unit sets
`RestartPreventExitStatus=79`; the miner image's supervisor keeps the
container up but parked. Fix the credentials, then start it again. The first
successful login resets the file; deleting it also resets the streak.

## Automatic client identity recovery

Recovery is on by default. If you remove a client on the website while its slot is still configured, the slot can register again. Remove the proxy from your configuration or turn off the direct slot to retire it.

Use `urnet-tools set identity-self-heal off` to stop new replacement attempts. Use `urnet-tools set identity-self-heal on` to allow them again. The change applies to running slots. Set `URNETWORK_IDENTITY_SELF_HEAL=0` at startup to keep replacement off even with a live override. Same-ID renewal continues in both cases.

The miner tries the saved ID first. A missing-client reply starts a confirmation: the miner waits 60 seconds up to 90 seconds and asks once more with the same account sign-in. A second missing-client reply allows a replacement. A timeout, an HTTP refusal or any other reply keeps the saved login. When the saved login file itself is unreadable, the miner keeps the damaged copy beside it and does not write over it.

Automatic replacements share one budget per network in the provider state directory. Creates are spaced 5 seconds apart plus up to 1 second of jitter, and only one create runs at a time. A confirmed slot waits its turn in line and checks the saved ID once more if it waited over 10 minutes. On success the slot keeps its new client and waits 24 hours before it can be replaced again. A clear refusal gives the slot's turn back and holds every slot for 5 minutes, doubling up to 1 hour while refusals continue, and a longer Retry-After from the platform wins. After a lost reply the slot waits an hour before checking again. If the provider saved the new login, it completes the handoff. Otherwise the .registration.allocation file blocks another create until you check the network’s client list. Remove that file only if the request created no client. A connection-limit hold on another client does not pause replacements. The budget survives a restart and a backend outage can delay recovery further. Independent state directories have independent budgets. Keep hot restart on so a restart can reuse saved IDs. The spacing and the slot allowance apply to replacements, not to first registration.
