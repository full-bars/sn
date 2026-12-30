# Proxy Management

This guide covers how to monitor, update, and prune your proxy list
dynamically without restarting the provider.

## Proxies and UDP

A proxied identity sends its traffic through a SOCKS5 proxy. TCP works through any working SOCKS5 proxy. UDP works only when the proxy has a UDP relay. A relay is the SOCKS5 feature that forwards UDP packets. UDP carries DNS queries, STUN requests, QUIC, HTTP/3, and some game traffic. HTTP/3 is QUIC over UDP.

### Why it matters

The network's quality checks include an HTTP/3 leg. An identity whose proxy cannot relay UDP can fail that leg and fall back to TCP. It can still look healthy over TCP. It can also fall out of the quality bucket and receive less traffic. A proxy that relays UDP keeps the identity eligible for that traffic.

This is a financial incentive. A connection that fails the UDP check does not qualify for the quality bucket. The network promotes quality bucket nodes and sends them more traffic than an otherwise equal node that fails the check. More traffic means more earnings. Supporting UDP is worth money.

### What the provider checks

The provider checks each proxy's relay when its slot starts, with a few seconds of random delay. It remembers the result and checks again later. The check reports one of four states:

- `ok` means the relay answers and its exit address matches the TCP exit address.
- `no-relay` means the proxy refuses UDP ASSOCIATE or the relay does not answer.
- `exit-mismatch` means the relay answers but its exit address differs from the TCP exit address.
- `unknown` means the relay answers but the TCP exit address could not be learned.

For `ok` and `unknown`, the provider allows HTTP/3 and client UDP. For `no-relay` and `exit-mismatch`, it refuses both and uses TCP.

Until the first answer, the slot carries up to four UDP flows as a trial, and refuses more. A failed check, or a UDP connection through the proxy that fails or drops, makes the slot TCP only at once. The slot asks again after 10 seconds, doubling up to 30 minutes. A proxy that answers that it does not support the command is asked again after about 30 minutes, doubling up to three hours. A restart starts this schedule again. UDP never goes out from the host's own address.

Run `urnet-tools proxy scan` to refresh UDP relay and IPv6 capability for online proxies without waiting for the background sweep. The bounded scan shares the existing proxy state. The UDP relay probe uses IPv4; the IPv6 pin probe measures IPv6 TCP and IPv6 UDP capability and stores the result in `v6-ledger.json`, but proxied client UDP to IPv6 destinations is still unsupported. Check progress and results with `urnet-tools status` or in `urnet-tools top`. If a scan stops partway through, run `urnet-tools proxy scan` again to resume from saved progress.

The IPv6 pin probe measures whether a proxy can carry IPv6. Stage 1 dials up to two public IPv6 targets per pass and sends no data. IPv6 routing refusal (`0x03`, `0x04`, `0x08`) is `no`; a SOCKS5 ruleset refusal (`0x02`) on both targets is confirmed against two unrelated IPv6 destinations: reaching either is `yes`, refusing both is `no`, and an inconclusive confirmation stays `unknown`. A CONNECT timeout, hang-up (EOF, reset or Windows `WSAECONNABORTED` 10053) or `0x01` general failure after a fresh IPv4 control proves the proxy forwards traffic pauses briefly and runs a second full pass; a success overrides the negative, and `no` is recorded only when that pass also fails. A proxy that reaches IPv6 then gives Stage 2 (IPv6 TCP exit lookup through `api6.ipify.org` with fallback to `ipv6.icanhazip.com`, AAAA lookups cached for 10 minutes, a fresh exit reused for up to 6 hours, each address attempt bounded to 6 seconds including the proxy dial, and hosts tried one address per round) and Stage 3 (an IPv6 UDP STUN check through the proxy relay) their own 15 second budgets, bounded by the parent context and a 45 second cap. A cached IPv4 UDP verdict counts as live proof only while under 5 minutes old and its expiry is rechecked at dispatch and at each decision. Stage 3 bounds each STUN host lookup, matches the reply by the expected port and 96-bit transaction ID, and records `udp: no` only when the proxy refused UDP ASSOCIATE (`0x02`, `0x07`, `0x08`) or when both IPv6 STUN servers completed unanswered requests over a working relay after Stage 2 learned the IPv6 TCP exit and that exit is still fresh. Other relay open errors keep Stage 3 running, local socket failures and incomplete STUN exchanges are not counted as server silence, and IPv6 STUN silence without a fresh TCP exit stays `unknown`. Results are stored in `v6-ledger.json` and drive the recheck interval: `yes` with unknown UDP backs off 1, 2, 4 and 12 hours, `yes` with `udp: no` backs off 6, 12, 24 and 72 hours, and reaching `yes` with `udp: yes` starts at 12 hours.

### Choosing a proxy

Choose a SOCKS5 proxy that relays UDP and uses the same exit address for UDP and TCP. If the logs show `no-relay` for a proxy, ask the proxy provider for UDP ASSOCIATE support, or replace the proxy. Proxied identities do not carry UDP to IPv6 destinations.

### Seeing the result

Search the provider logs for `[proxy][udp]`. Each line names the proxy and gives the relay result or what the slot carries now. A new line appears when it changes. The lines are explained in the [log message reference](https://github.com/full-bars/sn/blob/main/docs/Log-Message-Reference.md).

### Testing a proxy by hand

Use a SOCKS5 client that supports UDP ASSOCIATE:

1. Open a TCP connection to the proxy and complete the SOCKS5 handshake.
2. Request UDP ASSOCIATE and keep the TCP connection open.
3. Send a DNS query for an IPv4 DNS server through the UDP relay the proxy returns. Use the SOCKS5 UDP packet format.
4. Check that a valid DNS response comes back.
5. To check the exit address, ask an address-check service for your address over TCP and over UDP (for example with a STUN request). The two answers should match.

## The problem with restarts

> [!WARNING]
> Proxies on the platform take roughly 8-12 hours to fully warm up and reach
> maximum traffic allocation. Previously, if you discovered a single dead
> proxy in your list, removing it meant restarting the entire provider. That
> restart wiped the warm state of every other live proxy on the machine,
> causing a temporary dip in earnings and throughput while the backend slowly
> re-ramped them.

## Proxy hot-reload

You can add and remove proxies from a running instance without a restart.
Changes to your proxy list are applied live:

- **Dead or removed proxies** are cancelled and their connections drained
  gracefully. An idle proxy stops at once; one with live clients logs
  `[proxy] draining <addr> (N active clients)`, keeps serving those clients,
  and is cancelled after its last client leaves (`[proxy] drain complete:
  <addr>`). There is no drain deadline.
- **New proxies** are started with a staggered delay to prevent a burst of
  simultaneous authentication attempts at the API.

When a reload completes, the log prints a summary line in the form `✅ [proxy] reload complete: added 2, removed 0, rotated 0, unchanged 480, lost 0, skipped 3`, so you can confirm a `proxy refresh` or `--proxy_url` pickup actually applied what you expected. `rotated` counts proxies whose credentials changed, `lost` counts rotated proxies whose replacement failed to start (so that address is not being served), and `skipped` counts malformed lines the file ingest dropped.

A reload never replaces the running set with less than it read. If the proxy file cannot be read, produces no valid entries (an empty file, a truncated download, an editor mid-write, a list in the wrong format), or the URL cache `proxy_url.json` cannot be read, the reload aborts with `[proxy] reload failed: reload aborted, running set left as-is: ... (retrying in 2s)` and every running proxy keeps serving. A file where only some lines are bad loads the good entries and logs how many lines it skipped. Retries of a failed reload back off from 2 seconds to at most 5 minutes, resetting when a new trigger is written; a file-backed source that reads as empty for a moment is treated the same way and applied on the next retry once the file is complete. Only a second identity at an address already served in this run is a permanent refusal (reported once, not retried).

> [!NOTE]
> **Stable proxy identities**
>
> Proxy identities are stable across reloads. An identity is assigned once
> and persisted to `proxy.state` in your configuration directory. If you
> remove a proxy and later re-add it, the provider recognizes it and restores
> its original identity, so your logs and traffic reports remain consistent
> over time.

See [Proxy Hot-Reload](https://github.com/full-bars/sn/wiki/Proxy-Hot-Reload) for the full mechanics, the
trigger file, and the edge-case behavior, including the safety guard that
skips a reload when the source yields no usable proxies.

## Where a proxied slot's traffic leaves

A slot that has a proxy sends everything it relays through that SOCKS5 proxy: the UDP packets through the proxy's UDP relay and the TCP streams through a SOCKS5 CONNECT built from the same proxy address and credentials. If the proxy dial fails, the connection fails; the provider never retries it directly, because that would send the traffic out from the host's own address while the configuration says the slot is proxied. The direct slot (the native provider, with no proxy) is the only one that dials from the host.

## Modifying the proxy list

To update your proxy list:

1. Edit your proxy configuration file (for example `proxies.txt` or
   `proxy.txt`) as you normally would.
2. Run the `refresh` command to inspect the proposed additions and removals.
3. Review the list. Confirm the prompts to apply it, or decline to leave it unchanged. The preview includes cached URL proxies and applies the current trim and backoff rules. A refresh within eight hours of startup needs `--force` to pass the warmup guard.

### Update the list on Linux

```sh
urnet-tools proxy refresh
```

### Update the list in Docker

```sh
docker exec -it urfix urnet-tools proxy refresh
```

The refresh reads your updated configuration and applies the diff to the
running provider. Proxies that are unchanged keep serving without
interruption.

## Removing dead proxies interactively

If you want to clean up failing proxies without manually editing files, use
the interactive cleanup tool.

### Remove dead proxies on Linux

```sh
urnet-tools proxy remove-dead
```

### Remove dead proxies in Docker

```sh
docker exec -it urfix urnet-tools proxy remove-dead
```

> [!IMPORTANT]
> The provider continuously monitors proxy health. This command queries the
> live health state and groups failing proxies into two categories:
>
> 1. **Never-up proxies:** proxies that have never successfully authenticated
>    (likely bad credentials or unreachable IPs).
> 2. **Inactive or dropped proxies:** proxies that were previously working
>    but have been offline for an extended period.
>
> Proxies that proxy audit has parked (health `parked`) are resting, not failing, and are never listed here. See [Configuration](https://github.com/full-bars/sn/wiki/Configuration#proxy-audit).
>
> The tool prompts separately for each category so you can remove dead
> proxies while keeping inactive ones, or wipe all failing proxies at once.
> Offline proxies (`recently_offline`, `offline`, and `long_offline`) that have
> been down for 7 days or more count as inactive and are collected here. Pass
> `--degraded=<duration>` (for example `--degraded=24h`) to also remove
> degraded or offline proxies down for at least that duration. A bare
> `--degraded` flag defaults to `24h`.
>
> Removed proxies leave `proxy.state` immediately as part of the command, so
> `proxy refresh` stops listing them even when the provider is stopped or
> `proxy_url.json` is unreadable. If the reload trigger write fails, the command
> restores those `proxy.state` entries so you can run it again. Proxies shed
> under load keep their `proxy.state` entry so they can return with their ID and
> history.

Proxies that fail continuously are also cleaned up automatically. File-sourced
proxies that fail for 14 days are dropped from the active pool, persisted
across reboots. URL-sourced proxies are cleaned up after 65 minutes of
provider uptime. See [Proxy URL Sources](https://github.com/full-bars/sn/wiki/Proxy-URL-Sources) for the
cleanup scope controls. Use `proxy remove-dead` for immediate cleanup of
known-bad entries.

## Removing proxies by pattern

Remove every proxy matching a provider or IP range in one command, no list
reset, no provider restart. Matching is a case-insensitive substring test
against the proxy host.

### Remove matching proxies on Linux

```sh
urnet-tools proxy remove --match=dc.decodo.com --preview   # list matches, change nothing
urnet-tools proxy remove --match=dc.decodo.com             # prompt, then remove
urnet-tools proxy remove --match=192.3. --yes              # no prompt (IP prefix match)
```

### Remove matching proxies in Docker

```sh
docker exec -it urfix urnet-tools proxy remove --match=dc.decodo.com
```

> [!IMPORTANT]
> What it does:
>
> 1. Removes matching proxies from all three stores: the internal proxy list
>    (`proxy.state`), your proxy file (`--proxy_file`), and the URL source
>    cache.
> 2. Adds the pattern to a persistent exclude list, so future URL source
>    refreshes silently skip matching proxies. They cannot sneak back in.
> 3. Triggers a hot reload: the running provider drops only the removed
>    proxies; everything else keeps serving.

`--preview` lists the matches without changing anything. `--yes` skips the
confirmation prompt for scripted use.

## Persistent proxy trim (hard cap)

Operators can enforce a hard ceiling on running proxies without restarting
the provider or wiping configuration files:

```sh
# Report the cap in force, the configured pool and what the cap holds back
urnet-tools proxy trim

# Preview which proxies would be shed without making changes
urnet-tools proxy trim 500 --preview

# Set the running proxy hard cap to 500
urnet-tools proxy trim 500

# Remove the trim cap
urnet-tools proxy trim off
```

With no argument the command is read-only and prints the effective cap, where
it came from (operator, OOM or thrash), the configured pool size before the
cap, how many proxies the cap is holding back, and the live
up/connecting/dropped/dead counts. `urnet-tools status` shows the same as a
`trim` row on its live block whenever a cap applies.

### How an automatic cap ends

A cap written automatically (by the swap-thrash watchdog or by the OOM route)
is a brake, and it releases on evidence rather than on a timer. Once its hold
window elapses the provider asks the box whether it has recovered: the watchdog
must be calm, and memory headroom must sit at least 25% above the low-headroom
threshold, measured as the tighter of host `MemAvailable` and the cgroup
headroom.

A box that fails either check keeps its cap for as long as it is sick, however
much time passes. A box that passes relaxes in stages: +20% per sustained clean
window, towards the capacity it held before the cut, and the cap stops applying
only once that target is reached. A box that turns marginal mid-relaxation
stops there. An operator trim set with `urnet-tools proxy trim` is separate and
always applies as an upper bound, so the effective cap is the tighter of the
two.

### Docker (host-side)

```sh
urnet-docker proxy trim --unit urfix 500 --preview
urnet-docker proxy trim --unit urfix 500
```

> [!IMPORTANT]
> How trim ranking works:
>
> 1. **Health first:** dead, inactive, and offline proxies are always shed
>    first.
> 2. **Earning protection:** proxies with active billable traffic are
>    protected. An active earner is never shed while idle proxies remain.
> 3. **A-F reachability grade:** among idle proxies, worst-first order is
>    proven-failing (F) first, then never-graded, then D, C, B, A. Among
>    active earners, smaller earners shed before larger ones, with grade as
>    the tiebreak.
> 4. **Persistent cap:** the target count is persisted to
>    `~/.urnetwork/proxy_trim`. It stays in effect across restarts and
>    reloads until raised or cleared with `proxy trim off`.
> 5. **Prevents over-budget re-spawning:** during background URL fetch cycles
>    and configuration reloads, new proxy additions are capped to prevent
>    exceeding the trim target while retaining candidate history.

---

## 🔍 Automated Proxy Audit & Quality Enforcement

`URNETWORK_PROXY_AUDIT=1` (or `urnet-tools proxy audit on` at runtime) activates automated background proxy auditing. The provider evaluates proxy reachability scores every 5 minutes and temporarily parks proxies that grade as proven junk (scores <= 0.4 on two consecutive probe passes).

```sh
urnet-tools proxy audit on                  # Enable automated proxy audit & parking
urnet-tools proxy audit status              # Inspect audit state, parked proxies, and remaining backoffs
urnet-tools proxy audit off                 # Switch to observe-only mode (releases all parks)
urnet-tools proxy audit release <addr>      # Release a specific parked proxy immediately
urnet-tools proxy audit release --all       # Release all currently parked proxies immediately
```

- **Zero Downtime:** Toggle on/off or release proxies on the fly via the Unix control socket without restarting the provider or dropping connections.
- **Progressive Backoff:** Repeatedly parked proxies receive an escalating backoff ladder (6h → 12h → 24h → 48h → 7d) with ±25% jitter.
- **Safety Rails:** Distrusts passes during mass-failure events (>40% bad grades at once) or thin-grading conditions, and enforces a rolling 24h park budget.

## Pressure-based self-healing

`URNETWORK_SELF_HEAL=1` (or `urnet-tools self-heal on` at runtime) activates
an adaptive resource-pressure controller that protects running nodes from
memory exhaustion and high load:

```sh
urnet-tools self-heal on       # Enable pressure monitoring
urnet-tools self-heal status   # Inspect live score, components, and target pool size
urnet-tools self-heal off      # Disable pressure monitoring
```

When enabled, the controller dynamically paces URL fetches and probe
concurrency, accelerates dead-proxy cleanup and stale-entry re-probing under
pressure, and adjusts the target pool size to shed dead and lowest-grade
proxies first.

## Monitoring proxy health and traffic

To help you decide which proxies to prune, use the built-in telemetry
commands:

### Proxy health

View a live report of proxy states and stream live recovery and loss events:

```sh
urnet-tools proxy health                          # Binary
docker exec -it urfix urnet-tools proxy health    # Docker
```

> [!TIP]
> When you first deploy proxies or add new ones to your list, they appear as
> `connecting` in the health report during an initial startup period. This is
> not a sign they are broken. The backend cannot handle thousands of proxies
> authenticating at once, so the provider staggers the startup of newly added
> proxies. A large deployment takes minutes, not seconds, to fully
> initialize, and proxies show as `connecting` until their staggered slot
> comes up. A proxy that logged in and has had no connection for 65 minutes
> is shown as `dead` if it never connected, and as offline if it did;
> investigate those. In the first hour after a big add, `connecting` labels
> are normal and expected.

### Proxy traffic

View a sorted report of cumulative bandwidth per proxy, broken down by
billable vs. total traffic, along with the number of active NAT sessions
currently multiplexed through each proxy:

The `IPV6 BILLABLE` and `IPV6 TOTAL` columns show the IPv6 part of each total. Traffic from before the release that added these columns counts as IPv4.

```sh
urnet-tools proxy traffic                          # Binary
docker exec urfix cat /root/.urnetwork/proxy_traffic.state  # Docker
```

### Proxy Doctor
`urnet-tools proxy doctor` says in plain words why proxies are missing or earn nothing. The first line is the verdict. Below it are the warnings, the billable traffic of the up proxies, what the platform says about the idle proxies, and the local details (caps, proxies not running, proxies not up).

```sh
urnet-tools proxy doctor              # Binary, in a terminal
urnet-tools proxy doctor --json       # every proxy, asks the platform nothing
urnet-tools proxy doctor --dry-run    # no platform questions, no proxy tests, saves nothing
urnet-tools proxy doctor --test-all   # test every held proxy, not the sample
```

The doctor changes no setting and stops no proxy. In a terminal it may ask the platform about the idle proxies and save the answers for 6 hours. It asks again no sooner than 5 minutes after a run. `--json` and `--dry-run` ask the platform nothing. Exit code 0 means no warnings. Exit code 2 means warnings. Exit code 1 means the state could not be read.

Held proxies (held by a cap or by the client limit) are tested through the proxy: TCP connect, SOCKS5 handshake and auth, DNS through the proxy and three small HTTP GETs with timing (about 3 KB per tested proxy, stated in the report). 20 or fewer are all tested; more are sampled at random across sources (10 percent, at least 20 and at most 50), and `--test-all` tests every held proxy. The report says which step failed.

## Why a proxy is not running

Each entry in `proxy.state` can carry `last_launch_error` and `last_launch_at`. The first says why the last launch did not stay up, or why the proxy is held. The second says when that was.
