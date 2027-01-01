# Monitoring with Prometheus and Grafana

Every provider can serve Prometheus metrics at `/metrics`. This page covers enabling the endpoint and running the included Grafana stack.

## Enable the metrics endpoint

The provider listens on auto ports by default. It tries ports 9100, 9101, 9102, and 9103 in order and binds the first free one. On a container the listener binds `0.0.0.0` when every address the container holds is private or unique-local; on a native host it binds `127.0.0.1` plus a Tailscale auto-bind when a tailnet interface is present. A container that shares a publicly addressed network keeps loopback plus Tailscale, so the endpoint never lands on a public interface. If another program holds the Tailscale port and forwards it to the miner (`tailscale serve` does this), the start-up line says `/metrics` is already reachable there.

Control the endpoint with the manager tool:

```sh
urnet-tools metrics status
urnet-tools metrics on
urnet-tools metrics off
urnet-tools metrics listen auto
urnet-tools metrics listen 0.0.0.0:9100
```

`urnet-tools metrics off` is the same control-socket toggle as the runtime tuning override. The `URNETWORK_METRICS` environment variable also sets a fixed listen address at startup. The provider logs the chosen address:

```text
[metrics] enabling Prometheus /metrics on 127.0.0.1:9100
```

## Included Grafana stack

The `monitoring/` directory contains a full compose stack: Prometheus scrapes your providers, Grafana shows them.

Run it from the repository checkout:

```sh
cd monitoring
./setup.sh          # writes .env with the Grafana admin password, then starts the stack
docker compose up -d
```

Services:

- Prometheus on `127.0.0.1:9090`, 30-day retention by default (`PROMETHEUS_RETENTION`).
- Grafana on `:3000` (`GRAFANA_BIND` default `0.0.0.0`, `GRAFANA_PORT` default 3000). Login with `admin` and the password from `.env`.

The Grafana dashboard auto-loads from `monitoring/grafana/dashboards/urnetwork-providers.json`. Provisioning files live under `monitoring/grafana/provisioning/`.

## Per-proxy series limit

A provider with thousands of proxies would export tens of thousands of per-proxy lines at every scrape, and Prometheus keeps each one as a series. By default the 200 proxies that earned the most recently have their own `proxy` series (`urnet_proxy_bytes_total`, `urnet_proxy_billable_bytes_total`, `urnet_proxy_clients` and `urnet_proxy_session_age_seconds`). Proxies selected earlier can keep theirs, so more than 200 can have series. The totals (`urnet_billable_bytes_total`, `urnet_bytes_total`, `urnet_clients_active`) still count every proxy.

A proxy gets its own series at the next scrape once its rank is within the limit. With a positive limit, it loses the series only after it has had it for at least a day and its rank is past 125% of the limit. The counters are cumulative totals, so `rate()` and `topk()` see no counter reset. A proxy that leaves and later returns has a gap in its series. The dashboard graphs the top 15 proxies, so the default keeps it unchanged.

```
urnet-tools set metrics-proxy-series 1000   # more proxies
urnet-tools set metrics-proxy-series all    # every proxy, as in earlier versions
urnet-tools set metrics-proxy-series 0      # no per-proxy series
```

A rendered scrape is reused for 15 seconds, so several scrapers or retries cost one render. `urnet-tools set metrics-cache-seconds <n>` changes that time, and `0` turns the cache off.

`urnet_proxy_series_exported` shows how many proxies have their own series, and `urnet_proxy_series_tracked` shows how many proxies the selection covers. `urnet_proxy_earnings_share{bottom="10|25|50"}` shows how much of the recent billable traffic the lowest earners carry, and `urnet_proxy_zero_earners` counts the proxies with no billable bytes in the last 24 hours. Use them to size a pool without per-proxy series.

## Scrape configuration

The Prometheus config in `monitoring/prometheus/` targets your provider nodes. Refer to `monitoring/prometheus/prometheus.yml` and the `targets/` directory for the exact scrape job definitions. The same bundle ships with every release as `urnetwork-monitoring-<version>.tar.gz`.

## New dashboard panels

The providers dashboard has a **Lifecycle** row (restarts by reason, uptime per node, HotSwap outcomes per hour, and version skew: each version in the fleet and how many nodes run it) and two **Node health** panels that plot memory and file descriptors against their limits (the limit is a dashed line).

The memory, descriptor and restart-reason panels need a provider that exports `urnet_mem_limit_bytes`, `urnet_rss_bytes`, `urnet_open_fds`, `urnet_fd_limit` and `urnet_restart_reason`. On older providers those panels stay empty and the rest of the dashboard works as before. Descriptor metrics are Linux only.

## Alerts

The bundle ships alert rules in `monitoring/prometheus/rules/urnetwork.yml`. Prometheus loads them at startup, and `docker compose up -d` mounts the `rules` directory for you. Firing alerts show at `http://127.0.0.1:9090/alerts`.

> [!NOTE]
> The bundle has no Alertmanager. Alerts are visible in Prometheus and as the `ALERTS` series, but nothing is emailed or posted until you add an Alertmanager and point Prometheus at it.

### Enabled by default

| Alert | Fires when | Does not detect |
|---|---|---|
| `UrnetworkNodeDown` | A node's `/metrics` endpoint has not answered for 5 minutes (`up == 0`). | A stopped provider looks the same as metrics switched off, a blocked port or a Tailscale outage. A node removed from `targets/providers.yml` never fires. It says nothing about whether a reachable node is earning. |
| `UrnetworkRestartLoop` | More than 3 restarts of one node in an hour. | A restart that hides between two scrapes, and the cause of a restart. Check `urnet_restart_reason` and the node's logs. |

`UrnetworkRestartLoop` counts drops of `urnet_uptime_seconds` with `resets()`. It does not use `urnet_startup_restarted`, because that gauge keeps one fixed value for the life of a process, so it cannot be counted with `increase()`.

### Optional rules

These are in the same file, commented out, because they need thresholds that suit your fleet.

| Alert | Fires when | Does not detect |
|---|---|---|
| `UrnetworkOldVersion` | A node runs a different version from most of the fleet for 7 days. | Which version is newer. During a slow rollout it can flag the early upgraders. It does not fire on a fleet that is uniformly out of date. |
| `UrnetworkMemoryNearLimit` | `urnet_mem_sys_bytes` is above 90% of `urnet_mem_limit_bytes` for 15 minutes. | Resident memory, other processes on the machine, and a container limit lower than the Go limit. Nodes with no limit set are skipped. |
| `UrnetworkFileDescriptorsNearLimit` | `urnet_open_fds` is above 85% of `urnet_fd_limit` for 10 minutes. | Which kind of descriptor leaks, and a spike between two scrapes. |
| `UrnetworkNoBillableTraffic` | A node is up, has been up for over 30 minutes, and billed no traffic for 30 minutes. | A broken node versus a quiet one with no demand. It can be noisy on idle nodes. |

To enable one, open `monitoring/prometheus/rules/urnetwork.yml`, read the note above the rule, adjust the threshold, and remove the leading `# ` from every line of that block (the block ends at the next blank line). Then reload Prometheus:

```bash
curl -X POST http://127.0.0.1:9090/-/reload
```

Nodes whose provider does not export a metric never match its rule, so a fleet with mixed versions is safe.

> [!NOTE]
> The miner exports `urnet_billable_bytes_total` once its provide run has
> published the bandwidth registry, so `UrnetworkNoBillableTraffic` can fire on
> a miner that is up but idle. Before there is a counter to read, the family is
> omitted rather than reported as zero, so the rule has no series to match.
> The other rules use metrics listed in the table below.

### Checking your changes

If you have `promtool` (it ships with Prometheus), run these from the `monitoring/` directory after editing the rules:

```bash
promtool check rules prometheus/rules/urnetwork.yml
promtool test rules prometheus/rules/urnetwork.test.yml
```

The test file covers the two enabled rules. `prometheus.yml` lists `urnetwork.yml` by name, so the test file is never loaded as rules.

## Records of capacity decisions and enforcement

Two commands read records that the provider keeps in its state directory. The records survive restarts and reboots. On a machine with several providers, add a target flag such as `--unit` or `--user`.

### Capacity decisions

```sh
urnet-tools autopilot log        # the newest 20 decisions
urnet-tools autopilot log 50     # the newest 50, at most 200
```

The command lists the newest capacity decisions, newest last. They are the OOM-aware start cap decisions and the results of operator trims. A shadow decision is a "would" action. The provider noted it and did not enforce it. The command also prints the `oom-cap` value. To change it, run `urnet-tools set oom-cap on|off|shadow`.

### What the governors did

```sh
urnet-tools enforcement summary  # counts per kind and mode
urnet-tools enforcement history 50
```

The record covers releases of silent clients, connect budget cuts, attempt caps, memory holds and crash-loop starts. `summary` is the default. It counts events per kind and mode for today, the last 7 and 30 UTC days, and since the log began. `history [N]` lists the newest N events, newest last. The default is 20 and the maximum is 500. Mode `shadow` means the governor noted what it would have done and did nothing.

## Metrics added with the live status snapshot

| Metric | Type | Labels | Meaning |
|---|---|---|---|
| `urnet_uptime_seconds` | gauge | | Provider uptime |
| `urnet_mem_sys_bytes` | gauge | | Memory obtained from the OS |
| `urnet_mem_limit_bytes` | gauge | | The Go memory limit in effect; absent when none is set |
| `urnet_rss_bytes` | gauge | | Resident set size (Linux) |
| `urnet_cpu_seconds_total` | counter | | CPU time the provider process has used, user plus system (not on Windows) |
| `urnet_open_fds` | gauge | | Open file descriptors (Linux) |
| `urnet_fd_limit` | gauge | | File descriptor limit (Linux) |
| `urnet_restart_reason` | gauge | `reason` | Value 1 for the reason the current process started; absent for other reasons |
| `urnet_gc_gogc` | gauge | | GOGC value currently in force |
| `urnet_gc_tightening` | gauge | | 1 while the GC governor holds GOGC below its baseline |
| `urnet_gc_cpu_fraction` | gauge | | Share of CPU spent in GC over the last window; absent until a window completes |
| `urnet_conntrack_used_ratio` | gauge | | `nf_conntrack_count` over `nf_conntrack_max` (Linux, when conntrack is loaded). Overflow drops packets silently |
| `urnet_tcp_time_wait` | gauge | | TCP sockets in TIME_WAIT (Linux) |
| `urnet_tcp_orphans` | gauge | | Orphaned TCP sockets (Linux) |
| `urnet_auth_consecutive_failures` | gauge | | Counted sign-in refusals in the current streak (401 or 429) |
| `urnet_auth_backoff_wait_seconds` | gauge | | Wait before the next sign-in; 0 when idle |
| `urnet_auth_backoff_streak_seconds` | gauge | | Age of the current failure streak; 0 when idle |
| `urnet_auth_backoff_stopped` | gauge | | 1 once the node has decided to stop after repeated refusals |
| `urnet_auth_all_slots_failed_total` | counter | | Lifetime runs where every slot was refused for its credentials |
| `urnet_auth_backoff_waits_total` | counter | | Lifetime backoff waits before a first sign-in |
| `urnet_auth_backoff_stops_total` | counter | | Lifetime terminal stops after repeated refusals |
| `urnet_auth_backoff_recoveries_total` | counter | | Lifetime recoveries from a non-zero failure streak |
| `urnet_client_ipv6_dials_total` | counter | `proxy`, `result` | Users' IPv6 connections through proxies, `ok` or `failed`. `proxy="capable"` is a proxy known to reach IPv6 and `other` is the rest. A refused connection, an expired TTL and a failed dial to the proxy are not counted. Saved over restarts |
| `urnet_client_ipv6_would_refuse_total` | counter | `proxy` | IPv6 connections that the former per-proxy rule would have refused |
| `urnet_client_ipv6_rescued_total` | counter | `proxy` | Connections the former rule would have refused that connected |
| `urnet_auth_outcomes_total` | counter | `result` | Provider sign-in attempts by `ok`, `rejected`, `rate_limited` or `error`. `rejected` is a refused credential, a client limit or a revoked client. `rate_limited` is a 429. Every other failure counts as `error`. Counts from process start |
| `urnet_identity_recovery_total` | counter | `event` | Automatic client identity recovery, by `event`: `confirmed`, `deferred`, `attempted`, `replaced` and `rejected`. Counts from process start |
| `urnet_extender_carrier_requests_total` | counter | `carrier`, `outcome` | Cumulative extender requests by carrier (`tcp-443`, `udp-443`, `udp-4053`, `udp-53`) and outcome (`served`, `refused`) |
| `urnet_extender_carrier_refused_total` | counter | `carrier`, `stage` | Cumulative extender requests refused by carrier and refusal stage |
| `urnet_extender_carrier_bytes_total` | counter | `carrier`, `direction`, `family` | Bytes this extender relayed by carrier and address family (`v4`, `v6`) (`tcp-443`, `udp-443`, `udp-4053`, `udp-53`), cumulative since the provider started. `direction="in"` is from clients, `out` is to clients. These are relayed bytes, not earnings: the network credits contracts. |
| `urnet_extender_service_bytes_total` | counter | `service`, `carrier`, `direction` | Every byte the extender moved, by the service that used it. See the lists below |
| `urnet_extender_all_bytes_total` | counter | `direction` | Everything the extender moved: the sum of `urnet_extender_service_bytes_total` |
| `urnet_extender_carrier_listening` | gauge | `carrier` | 1 while the carrier (`tcp`, `quic`, `dns`, `webrtc`) is listening or offering this host |
| `urnet_extender_carrier_connections` | gauge | `carrier`, `family` | Connections this extender is relaying now, by carrier and address family (`v4`, `v6`). |
| `urnet_traffic_v6_bytes_total` | counter | `kind`, `direction` | The IPv6 share of the billable (`kind="billable"`) and total (`kind="total"`) traffic, `direction="in"` or `out`. It never decreases while the provider runs: a proxy that leaves keeps its IPv6 bytes in it. It starts at zero when the provider starts. |

`urnet_extender_service_bytes_total` counts live, while the bytes move. `direction="in"` is received by this host and `out` is sent by it, on every connection.

`service` is one of:

- `forward`: client traffic relayed to the platform.
- `gossip` and `feed`: the extender directory.
- `probe`: checks that the extender can be reached.
- `proxy`: the web site served to visitors who are not clients. `splice` is a borrowed site passed through unread. `nlayer` is a relay to another extender (NLayer).
- `dns`: name lookups the extender makes itself.
- `other`: handshakes, refused connections, and the QUIC and DNS overhead on the udp carriers.

`carrier` is one of the counted carriers (`tcp-443`, `udp-443`, `udp-4053`, `udp-53`, webrtc), or `outbound` for the connections the extender opens itself, for example to the platform or to a gossip peer. The gossip node's own dials (its operator link and the gossip peers it opens) count under `gossip` and `outbound`. Relayed traffic appears once on the client side and once under `outbound`, so `forward` is about twice `urnet_extender_carrier_bytes_total`. That counter keeps its meaning: client side relayed bytes only.

What the counts leave out:

- TCP, UDP and IP headers. A network interface counter is therefore higher.
- The ICE, DTLS and SCTP bytes under the webrtc carrier. Only its data channel is counted. The QUIC framing of an NLayer hop over a udp carrier is not counted either; its relayed stream is.
- TCP connections refused before a byte is read.
- The provider's own traffic outside the extender, such as proxied client traffic and platform API calls.

On the udp carriers a service gets its stream payload and `other` gets the rest of the datagrams. On `tcp-443` the TLS overhead is part of the service.

These counts are not earnings. The network credits contracts, and the provider cannot see which relayed bytes belong to one.

The two extender carrier metrics gained the `family` label. Their series without it stopped, so a graph or alert on the old series needs `sum by (carrier, direction)` or `sum by (carrier)`.

`urnet_traffic_v6_bytes_total` pairs with the aggregate series `urnet_billable_bytes_total` (billable) and `urnet_bytes_total` (total), both with `direction="in"` and `out`. They come from the same reading as the IPv6 counter, include the direct slot, and keep a departed proxy's bytes, so they never drop while the miner runs. Work out IPv4 as the aggregate's `rate()` minus the matching IPv6 `rate()`, for example `clamp_min(rate(urnet_bytes_total{direction="in"}[5m]) - ignoring(kind) rate(urnet_traffic_v6_bytes_total{kind="total",direction="in"}[5m]), 0)`. The `ignoring(kind)` is needed because the aggregate series has no `kind` label, and without it the subtraction matches nothing. Do not use the per-proxy `urnet_proxy_bytes_total` for this: it has series only for running proxies and leaves out the direct slot.

The family means different things for the two kinds:

- **Billable** traffic is the users' packets. Its family is the IP version in each packet's header.
- **Total** traffic is the provider's own sockets. Its family is the address family of the socket's far end. A TCP connection through a proxy counts the proxy's address family. A UDP socket counts the address of each packet. The direct slot's H3 traffic is not counted in total traffic.

The `proxies` counts in `urnet-tools status` and `urnet-tools top` cover the running pool only. A proxy the trim cap holds back on purpose is `parked` in the snapshot JSON (`proxies.parked`), and the status `trim` row shows how many are held back. A parked proxy is not down, so a node whose running pool is healthy never reads `degraded` because of it.

The auth series are read from `auth_backoff.json` in the state directory, so
the counters survive a restart without a second store. They are exported at
zero before the first failure, so panels and alerts have a stable series.

## TLS ClientHello

| Metric | Type | Labels | Meaning |
|---|---|---|---|
| `urnet_tls_hello_info` | gauge | `hello`, `chrome_version` | Value 1 for the selected TLS ClientHello (`go` or `chrome`) and the reference version of the Chrome profile. |

The `tls hello` row in `urnet-tools status` reports the same selection.
It applies to new connect TCP dials. Existing connections keep the hello
they used, and TLS configurations that cannot use the Chrome profile use Go.

## Platform server check

| Metric | Type | Labels | Meaning |
|---|---|---|---|
| `urnet_platform_auth_info` | gauge | `mode` | Value 1. `mode` is the `platform_auth` setting: `default`, `on` or `off`. |
| `urnet_platform_auth_checks_total` | counter | `outcome` | Connections to the platform by the result of their post-quantum server check. `verified` passed. Every other outcome is a failed check, and `unavailable` means that no proof came. |

The `platform auth` row in `urnet-tools status` reports the same.

## Proxy health counts

`urnet_proxy_health` counts known proxies by live health. A saved `up` grade that this run has not seen is counted as `last_known_up`, not as `up`. `urnet_proxy_saved_unreached` counts the proxies that were up at startup and are not reached yet.

## Lifetime counters

The `urnet_lifetime_*` family reads the persisted store, so the values survive a restart, a reboot and a hot swap. See [Configuration](https://github.com/full-bars/sn/wiki/Configuration#-lifetime-counters) for where the store lives and how to reset it.

| Metric | Type | Labels | Meaning |
|---|---|---|---|
| `urnet_lifetime_sessions_total` | counter | `encryption` | Lifetime sessions opened, split by `pqe` and `classical` |
| `urnet_peers_tls_only` | gauge | none | Served peers with no verified end-to-end session now (TLS only), including idle peers and unfinished handshakes. A peer that sends plaintext beside a verified session is not counted |
| `urnet_peers_tls_only_total` | counter | none | Finished peer visits without a verified end-to-end session since start. A returning peer counts again |
| `urnet_lifetime_peers_tls_only_total` | counter | none | Finished peer visits without a verified end-to-end session, persisted across restarts. `urnet_peers_tls_only_total` counts since start. A peer is counted when it leaves |
| `urnet_lifetime_contracts_total` | counter | `result` | Lifetime contract outcomes. Only `acquired` is exported: the miner has no denial source, so a denied series would read as zero when nothing was refused |
| `urnet_lifetime_proxies_total` | counter | `event` | Lifetime proxy transitions, `recovered` and `lost` |
| `urnet_lifetime_billable_bytes_total` | counter | | Lifetime billable bytes transferred |
| `urnet_lifetime_start_timestamp_seconds` | gauge | | When the counters began accumulating; absent before the first store write |
| `urnet_lifetime_start_approximate` | gauge | | `1` when the start predates tracking, so the totals cover earlier history |
| `urnet_lifetime_errors_total` | counter | `category` | Persistent error counts by category |

A reset moves the values down in one scrape. Plot the value itself to see it. `rate()` treats the drop as a counter restart and keeps working, so a rate panel cannot show that the reset happened.

The unique client counts are not exported as metrics. The control socket's `snapshot` command carries them as `unique_clients` (`lifetime`, `hour`, `day` and `since`), together with `traffic.lifetime_total_bytes` and, when the store recorded an exact start, `traffic.lifetime_traffic_since`. `urnet-tools top` shows the billable lifetime total in its traffic block.

## Reading the pool health line

`[health][proxies]` is one line per interval, and every field is a count of
proxies in that state at the moment of the tick:

```
❤️ [health][proxies] up=482 dead=127 degraded=424 connecting=44 parked=0 held=0 members=1077 target=500 floor=482 dips=60 verdict="mostly healthy" scope=isolated
```

`up` is serving and reachable now. `dead` failed outright and `degraded` is
reachable but failing some checks; together they are the failed count, and there
is no `down` field, because a single field summing the two read as a separate
population and invited `members - up` arithmetic that counts `connecting` as a
failure when it is not. `connecting` is registered and not yet observed either
way. `parked` is held out by the audit for a backoff window: it is not a health
failure, it does not count against the verdict, and because it is marked
`parked` rather than `inactive` it is not collected by dead-proxy cleanup or by
`proxy remove-dead` (a parked proxy is resting, not dead). `held` is the members the trim cap keeps the pool from running:
they are a decision already taken, not a shortfall, and they are left out of the
judged totals for the same reason. Together `parked` and `held` are why `members`
can exceed what the pool is actually trying to serve, and the line always
reconciles:

    members = up + degraded + dead + connecting + parked + held

A trimmed pool therefore looks like this, and none of it is a failure:

```
❤️ [health][proxies] up=329 dead=60 degraded=80 connecting=31 parked=0 held=577 members=1077 target=500 floor=482 dips=60 verdict="mostly healthy" scope=isolated
```

`degraded` counts only the members the pool is actually running, so a member the
trim holds back never inflates it. Before `held` existed those members kept
whatever label their last attempt left, which is why a trimmed box read as mostly
degraded. `members` is every
proxy the registry knows. `target` is the size the pool is asked to run: the
curated proxies from the operator file or the internal config, plus the URL
source's admission cap (the tighter of `proxy_url_max` and the self-heal
operating point), then the operator's trim cap over that total. It is `0` when
there is no combined size to judge, which is a curated-only pool or a URL pool
with no cap set. `floor` is the lowest `up` count over the history window rather
than the current value, and `dips` counts how often the pool went below it.
`verdict` is one of starting up, held, down, needs attention, mostly healthy or
healthy. `scope` says whether the failure is none, isolated to specific proxies,
or the pool failing as a unit; a member that has not been observed is never a
failure, so a pool still filling its target is starting up rather than down.

Judge the pool against `target`, not `members`. A trimmed pool keeps the members
it has already seen, so `members` can be far larger than the number of proxies
the provider is actually serving from. When `target` is known the verdict
measures the shortfall against it: 482 up against a target of 500 is 96% and
mostly healthy, while the same 482 against 1077 members would read as half the
pool being down. `target=0` means there is no combined size to judge, and the
verdict then falls back to every member.

Some of the `held` members can wait on the platform's concurrent client limit
and not on the trim cap. That is a hold the platform set, and it is not a proxy
fault. The plain-sentence `Verdict` line counts those members in its total and
names them:

```
❤️ [health] Verdict: mostly healthy — 480 of 500 wanted proxies up, 20 down of 1000 members (12 dead, 8 failing). Only a minority of the pool is down, so this is about those proxies rather than the pool. 300 of 1000 on a platform client limit hold (not a proxy fault).
❤️ [health] Verdict: held — all 7 proxies are on a platform client limit hold (not a proxy fault); nothing can earn until it lifts.
```

A pool where every admitted member is on such a hold reads `held` and not
`starting up` or `down`. The `[profit]` line gives `reason=held` when no proxy is
up and members are held, where it gave `no_proxies`.

With the extender on and tcp 443 unbound for more than 15 minutes, the `Verdict` line ends with a clause such as `Extender not listed: tcp 443 could not be bound for 1h20m.` While the webrtc carrier offers the host it reads `Extender on webrtc: tcp 443 could not be bound for 1h20m.` A node with no proxies still prints the clause on a `❤️ [health]` line of its own. It leaves when the extender listens again and never appears while the extender is off.

## Proxy capability scan

`urnet-tools proxy scan` starts a bounded UDP and IPv6 refresh on one provider. The miner logs `🔍 [proxy][scan] started:` with the candidate and worker counts, then a completion line with the reason, checked count, total and duration. Reasons are complete, deadline, deferred, partial, cancelled and panic. Two reasons end the request before a scan runs, so they write no completion line: `error`, when the proxy state or the proxy URL source cannot be read, and `disabled`, when both probe switches are off. The command reports both, and both appear in `proxies.scan.reason`.

The snapshot carries `proxies.scan` with running, started, checked, total and reason, and `proxies.direct` with the native UDP and IPv6 result. Status shows both blocks. Top draws the scan view over the whole screen while a scan runs and returns to the normal view afterward. `Esc` leaves the scan view early and the scan carries on. A terminal below 72x20 keeps the compact view. Top also shows the scan and the direct result as one compact phrase on the direct-only panel line. The scan adds no new metric; existing UDP and IPv6 coverage gauges update as results land. IPv6 verdicts continue to come from the v6 ledger, not from a second registry.

## Metrics for proxies that cannot carry traffic

A proxy can pass its SOCKS login and still be unable to reach the platform: the dial through it times out inside the proxy's own connect step. These failures are counted in a category of their own and never as auth failures, because the auth counters drive renewing or deleting an identity, which is the wrong remedy for a bad proxy. The `[health][proxies]` line shows them as `proxy-leg:N`.

| Series | Type | Meaning |
|---|---|---|
| `urnet_proxy_leg_failures` | gauge | Platform dials that failed inside the proxy's own connect step, summed over the proxies currently registered. Removing a proxy drops its count. |
| `urnet_proxy_leg_shadow_flagged` | gauge | Proxies the shadow shed decision flags right now. |
| `urnet_proxy_leg_shadow_shed_total` | counter | Proxies the shadow shed decision has flagged since the process started. |

The shed decision is shadow only. A proxy is flagged when at least 5 proxy-leg failures in a row have gone 10 minutes without a platform dial succeeding through it, and a platform dial succeeded through some other path within the last 5 minutes. The second condition is the outage guard: when the platform itself is down every proxy shows the same failure and none is to blame, so nothing is flagged. A flagged proxy is logged once as `[proxy][shed] shadow: would shed ...` and nothing is changed. A platform dial that succeeds through the proxy ends its streak.

## Metrics for QUIC DATAGRAM

This build offers QUIC DATAGRAM on every H3 connection at the upstream
always-on default: there is no gate to enable, no control key that changes it,
and no environment variable.

On the relaying provider, the H3 identity set itself is always exported:

| Metric | Type | Labels | Meaning |
|---|---|---|---|
| `urnet_h3_mode_info` | gauge | `mode` | Value 1 for the resolved `h3` mode (`off`, `direct`, a proxy count, or `all`) |
| `urnet_h3_set_size` | gauge | | Grand total of running identities that run H3: proxies plus the direct identity. Under an `<int>` cap the direct identity is counted on top of the N proxies. |
| `urnet_h3_proxy_set_size` | gauge | | Running proxies that run H3, excluding the direct identity. `urnet_h3_set_size` is this plus the direct identity when it runs. |

The miner does not export these three yet. Its H3 seam
(`metricsSeamH3` in `miner/metrics_seams.go`) is unwired, because the direct
identity's slot is owned locally by the provide run and the scrape has no
accessor for it; the mode and the launched proxy set exist separately but the
grand total cannot be computed outside that scope. A scrape from a miner
therefore carries none of the `urnet_h3_*` families rather than a partial set.

The per-datagram families the 3.23-fix fork exports
(`urnet_h3_datagram_rx_*`, `urnet_h3_datagram_tx_*`,
`urnet_h3_datagram_offered_total`, `urnet_h3_datagram_accepted_total`,
`urnet_h3_datagram_blackholes_total`) are not exported by this provider: those
counters live inside the connect library, and the pinned revision sn builds
against exposes the DATAGRAM data plane but not the counters the fork added.
Until sn moves onto a connect revision that carries them, datagram traffic is
not visible in `/metrics` here.

## Metrics for streams, P2P transports and dial backoff

These families come from the connect library the provider pins. The provider
appends them to its own scrape, so a provider built against an older revision
serves none of them.

| Metric | Type | Labels | Meaning |
|---|---|---|---|
| `urnet_stream_sequences_by_kind` | gauge | `kind` | Live stream sequences: `single` (this provider is one end of the stream) or `two_ended` (it relays between a source and a destination) |
| `urnet_stream_sequences_opened_total` | counter | `kind` | Stream sequences started |
| `urnet_stream_sequences_closed_total` | counter | `kind`, `reason` | Stream sequences ended: `transport_ended` (its P2P transport gave up on its own) or `cancelled` (platform close, reset, replacement or shutdown) |
| `urnet_stream_sequence_lifetime_seconds` | histogram | `kind` | Lifetime of ended sequences, observed when they end (buckets 1 s, 10 s, 60 s, 5 min, 30 min, 1 h, 6 h, 24 h) |
| `urnet_stream_open_requests_total` | counter | `result` | Platform stream-open requests by what the buffer did: `created` (started a new sequence), `existing` (reused a live one), `replaced` (cancelled an older one for the same stream id) |
| `urnet_stream_control_frames_total` | counter | `type` | Stream control frames received: `open`, `close`, `reset` |
| `urnet_p2p_transports_started_total` | counter | | P2P transports started |
| `urnet_p2p_transports_stopped_total` | counter | | P2P transports stopped |
| `urnet_p2p_connect_failures_total` | counter | | P2P connection attempts that returned an error (a connection that came up and then failed its readiness exchange is not counted) |
| `urnet_tls_handshakes_total` | counter | `path`, `host`, `result` | Client TLS handshakes on the platform and API dial paths. `result` is `full`, `resumed` (resumed handshakes skip certificate verification) or `failed`; `path` names the dial strategy (`normal`, `normal_proxy`, the `resilient_*` modes); `host` is the target class (`api`, `connect`, `other`). 54 bounded series |
| `urnet_dial_backoff_long_tier_active` | gauge | | Identities currently waiting in the long dial backoff tier because their own path keeps failing |
| `urnet_dial_backoff_long_tier_entered_total` | counter | | Times an identity's dial backoff entered the long tier |

### Reading the stream sequence and P2P transport series

Providers carry streams for their tunnel clients, and the P2P transports are
the direct WebRTC hops those streams can use. None of these counters is
touched per packet.

- `urnet_stream_sequences_by_kind`: `single` tracks the client streams the provider is serving. `two_ended` is relay bookkeeping (the provider sits between a source and a destination) and a provider that does not relay should hold it near zero. `two_ended` stuck above 0 for more than half an hour, or either kind climbing while connections do not, means sequences are outliving their purpose.
- `urnet_stream_sequences_closed_total`: in steady state sequences end in step with the connections that carried them. A `cancelled` count that stays near zero while `opened_total` keeps climbing is the shape of sequences that nothing ever closes.
- `urnet_stream_sequence_lifetime_seconds`: healthy streams end with the connection that carried them, so the 1 s to 5 min buckets should dominate. Growth in the 1 h and up buckets is the one to watch; it is the shape of a sequence that outlived its transport. `+Inf` counts every ended sequence.
- `urnet_stream_open_requests_total`: mostly `created` with some `existing` (the platform re-sends opens and the buffer reuses the live sequence). A rising `existing` rate against a flat `by_kind` means the platform is asking for streams the provider is only just reaping. `replaced` spikes during resets.
- `urnet_stream_control_frames_total`: what the platform asked for. `open` counts StreamOpen frames alone; a reset carries its own type and its stream entries surface in `open_requests` (`created` or `replaced`), so read open frames against the sum of `created`, `existing` and `replaced` while remembering that a reset adds requests without adding open frames.
- `urnet_p2p_transports_started_total` minus `stopped_total` is the live transport count; in steady churn the pair should move almost evenly, and a growing gap means transports are not stopping. `urnet_p2p_connect_failures_total` climbing at a fast steady rate means a peer is unreachable and the transport is retrying; a slow trickle is the normal cost of peers going away.
- These counters are process-local: a restart resets them, so alert on rates and ratios, not absolute values.

### Reading the handshake and backoff series

- `urnet_tls_handshakes_total`: full handshakes are the expensive ones (certificate verification happens on each). A large `full` share from one `path` with few `failed` means that path is not taking its resumed-session cache; a rising `failed` share is the real connection problem. Resumed share per path is `sum(rate(urnet_tls_handshakes_total{result="resumed"}[5m])) by (path) / sum(rate(urnet_tls_handshakes_total[5m])) by (path)`.
- `urnet_dial_backoff_long_tier_*`: `active` above zero is normal after trouble (an identity whose own path keeps failing is backed off at the long tier instead of burning the shared attempt budget). An `entered` rate that stays high while `active` is flat is ordinary churn; `active` growing across hours is a node whose paths keep failing.

## Metrics for peer-to-peer source checks

Two rules guard frames that arrive on a direct peer-to-peer lane, which is a lane opened to one peer by the stream signaling.

- A frame that names the platform id or this client's own id is forged. Only the platform may name the platform, and only this client names itself. The frame is dropped before decode when `p2p-forged-source-drop` is on, which is the default. The drop is counted per kind.
- A frame on a lane bound to one peer that names a different source follows `p2p-source-binding`. This build defaults to `drop`, because a bound lane carries only its adjacent peer's frames. `count` delivers those frames and counts the outcome, which is how a node measures before it enforces. `off` counts nothing and never drops by this rule.

Both keys apply live through `urnet-tools set` with no restart and survive one. There is no environment variable.

| Metric | Type | Labels | Meaning |
|---|---|---|---|
| `urnet_p2p_forged_source_drops_total` | counter | `kind` | Frames dropped because they named the platform (`kind="platform"`) or this client (`kind="self"`). Cumulative since the process started, not persisted across restarts |
| `urnet_p2p_source_mismatch_total` | counter | `mode`, `outcome` | Frames on a lane bound to one peer that named a different source, by the mode in force when the frame arrived and what happened to it. Cumulative since the process started, not persisted across restarts |

The outcome values have one meaning each:

| Outcome | Meaning |
|---|---|
| `decoded` | The frame was accepted: it parsed, and the receive path did not discard it |
| `rejected` | The frame could not be used. It failed to parse or decrypt, the receive buffer discarded it (such as an older sequence), or this client requires encryption for that source and threw the plaintext frame away |
| `dropped` | A policy discarded the frame: `p2p-source-binding drop`, or a receive guard that could not place it |

Only `mode="count"` produces `decoded` and `rejected`. `drop` resolves every mismatch before decode, so it reports `dropped` alone. There is no `forwarded` outcome: transit traffic is not measured by these counters.

### Reading the counters

In `count` mode, `decoded` and `rejected` measure mismatched frames destined for this client. They do not measure transit traffic. Compare counter changes over the observation period; the counters reset on restart.

| Signal | Reading | Action |
|---|---|---|
| `urnet_p2p_forged_source_drops_total` rises | A peer is naming the platform or this client on a direct lane, which no legitimate peer does | Inspect the peers on the P2P lanes. `urnet-tools set p2p-forged-source-drop off` turns the drop off while you look, at the cost of accepting the frames. With `p2p-source-binding drop` set, the binding rule still drops them |
| `mode="count",outcome="decoded"` does not increase for a week on a busy node in count mode throughout the observation period | No mismatched frame ending at this client was counted as decoded during that week. This does not measure transit traffic | You may switch to `drop` for strict enforcement, and switch back to `count` if streams ending here fail. A zero count-mode increase while in `drop` gives no such evidence |
| `mode="count",outcome="decoded"` above zero | The node delivered frames that named a source other than the lane's peer. Some can be multihop traffic and some can be spoofing, and the count does not tell which | Find which peers send them, or keep `drop` if this node should not carry them at all |
| `mode="count",outcome="rejected"` rises | Frames that cannot be used, including an older sequence discarded by the receive buffer, a corrupt frame, or plaintext where encryption is required | Investigate a sustained rise. It does not by itself establish spoofing, even without multihop traffic |
| `mode="count",outcome="dropped"` above zero | A receive guard discarded a frame this node could not place | Look for stream churn on the P2P lanes |
| `mode="drop"` only | The enforced setting. Every mismatch reaching this check is discarded before decode | Switch to `count` if multihop streams must end at this node over a P2P leg |

Zero on both families is the expected state on a node with no P2P traffic. It is evidence of silence, not proof that the guard would have dropped nothing.

## Vitals metrics

The provider exports its latest vitals sample as `urnet_vitals_heap_fraction`, `urnet_vitals_load`, `urnet_vitals_proxies` and `urnet_vitals_sample_timestamp_seconds`. Use the timestamp to tell a fresh sample from an old one.
