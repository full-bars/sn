# Troubleshooting

Start with the symptom you see. Each entry says how to confirm the problem, how to fix it, and what to collect if you need help.

> [!NOTE]
> On Docker, the image is `ghcr.io/full-bars/sn:latest` (Docker Hub mirror `3cape/sn:latest`). Run `urnet-tools` inside the container with `docker exec -it <container> urnet-tools <command>`, or from the host with `urnet-docker <command> --unit <name>`.

> [!WARNING]
> Some fixes below restart the miner or remove proxies. Those commands are marked. A restart also destroys the evidence of a stuck or slow miner, so [capture diagnostics](#a-miner-is-stuck-slow-or-uses-too-much-memory) first.

## Proxies show held by the platform

The platform has reached its limit on concurrent clients, and these identities retry at the times shown in status.

`urnet-tools status` and `top` also count why they are held: failed network checks, reliability, or unknown. `urnet-tools proxy doctor` lists each held proxy with its cause, check status and next check time, and tests held proxies through the proxy itself (TCP connect, SOCKS5 handshake and auth, DNS through the proxy, three small HTTP GETs with timing) so it says which step failed. For failed network checks, confirm that the proxy passes normal web traffic and that no firewall or DNS filter blocks it.

## Symptom index

| What you see | Go to |
| :--- | :--- |
| The miner stops when you log out | [The miner stops when you log out](#the-miner-stops-when-you-log-out) |
| `code=killed, signal=PIPE` and the unit stays inactive | [The miner stopped after SIGPIPE](#the-miner-stopped-after-sigpipe) |
| The startup log says the state folder belongs to another user, or other users can change it | [The miner will not start](#the-miner-will-not-start) |
| A `FATAL [exit <code>]: ...` line, or a non-zero exit code | [Exit codes](#exit-codes) |
| The miner is stuck and its control socket does not answer | [A miner is stuck and the control socket does not answer](#a-miner-is-stuck-and-the-control-socket-does-not-answer) |
| A framed block says clients' DNS lookups through the direct slot fail, or `provider doctor` shows a bad `Exit DNS` row | [DNS lookups fail through the direct slot](#dns-lookups-fail-through-the-direct-slot) |
| The container keeps exiting | [A container exits](#a-container-exits) |
| Exit `3`, `12`, `15`, `78` or `79`, or the auth code fails | [Login and auth](#login-and-auth) |
| Exit `1` with `no provider slot authenticated` | [No slot authenticated](#no-slot-authenticated) |
| The installer stops with a verification message | [Installer verification messages](#installer-verification-messages) |
| `urnet-tools update` prints a `verify:` notice | [Updater verification messages](#updater-verification-messages) |
| Proxies are dead, degraded or never come up | [Proxies](#proxies) |
| `urnet-tools hotswap` restarts instead of handing off | [HotSwap declines on an existing node](#hotswap-declines-on-an-existing-node) |
| Lifetime totals or unique client counts look wrong | [Lifetime totals and unique client counts](#lifetime-totals-and-unique-client-counts) |
| `client_limit_refused` or `client_allocation_unresolved` | [Login and auth](#login-and-auth) |
| `[proxy][udp] ... tcp only, no udp` | [A proxy slot is TCP only](#a-proxy-slot-is-tcp-only) |
| `provider update` says the package manager updates this miner | [The package manager updates this miner](#the-package-manager-updates-this-miner) |
| `extender setup` refuses to elevate | [Extender setup refuses to elevate](#extender-setup-refuses-to-elevate) |
| `urnet-tools set` succeeds but nothing changes | [Confirming a settings change](#confirming-a-settings-change) |
| `status` shows a PID but no control socket | [Confirming a settings change](#confirming-a-settings-change) |
| High memory, OOM kills, swap, a pegged CPU | [Memory, CPU and disk](#memory-cpu-and-disk) |
| A `[proxy][resources]` warning, or `low memory headroom` | [Resource warnings at startup](#resource-warnings-at-startup) |
| `No space left on device` | [Memory, CPU and disk](#disk-space) |
| The extender does not work | [Extender](#extender) |
| A metrics target or dashboard is down | [Other guides with troubleshooting sections](#other-guides-with-troubleshooting-sections) |

## Before you ask for help

Collect these and share them in a private channel:

1. `urnet-tools status`
2. The last miner log lines. Run `urnet-tools logs` when RAM logs are on. Otherwise use `journalctl --user -u urnetwork -n 200` for a systemd user unit (drop `--user` for a system unit) or `docker logs --tail 200 <container>`.
3. For a slow, stuck or memory-hungry miner, a diagnostic bundle from `urnet-tools diag` (see [Capture Diagnostics](https://github.com/full-bars/sn/wiki/Capture-Diagnostics)).

> [!CAUTION]
> Never share the token file `~/.urnetwork/jwt`, `~/.urnetwork/.client_jwts.json`, auth codes or passwords. A diagnostic bundle can also contain session tokens, so review it before you share it.

The meaning of most log lines is in the [log message reference](https://github.com/full-bars/sn/blob/main/docs/Log-Message-Reference.md).

---

## Install and service

### The miner stops when you log out

A miner that runs as a systemd user unit stops when the account logs out, unless lingering is on for that user. The installer turns lingering on. Check it, replacing `USER` with the service owner:

```sh
loginctl show-user USER -p Linger --value
```

`no` means the miner stops at logout. Turn lingering on:

```sh
loginctl enable-linger USER        # often works without a password for your own account
sudo loginctl enable-linger USER   # where the first one is refused
```

### The miner stopped after SIGPIPE

**Symptom:** `systemctl --user status urnetwork.service` shows `code=killed, signal=PIPE` and the miner stays inactive. systemd may have treated the signal as a clean exit.

**Fix:**

1. Start the miner with `urnet-tools start`.
2. Run `urnet-tools update` to set the restart setting on an existing systemd unit. This step does not restart the miner.
3. Read the warnings it prints. A `RestartPreventExitStatus` setting, or a later override that resets `RestartForceExitStatus`, can still block recovery after the managed drop-in is written.

### The miner will not start

1. Run `urnet-tools status` and read any error it prints.
2. Look for a `FATAL [exit <code>]` line in the log and find the code in [Exit codes](#exit-codes).
3. If the log or journal says the state folder belongs to another user, or can be changed by other users, the startup line names the folder and prints the command that makes it private to the provider user. Run that command, then start the miner again.
4. On Linux, the installer can be run again. It is the same command as the first install:

```sh
curl -fSsL https://raw.githubusercontent.com/full-bars/sn/refs/heads/main/scripts/Provider_Install_Linux.sh | sh
```

For FreeBSD, OpenBSD and OpenRC hosts, see the platform pages: [FreeBSD](https://github.com/full-bars/sn/wiki/FreeBSD), [OpenBSD](https://github.com/full-bars/sn/wiki/OpenBSD) and [OpenRC](https://github.com/full-bars/sn/wiki/OpenRC).

### Installer verification messages

The installer checks the release metadata before it changes anything on disk.

| Message | Meaning and fix |
| :--- | :--- |
| `Refusing to install an unverified provider binary.` | The release metadata could not be fetched or did not list the provider tarball: the GitHub API is unreachable or rate-limited, or neither `jq` nor `python3` is available on a FreeBSD host. Wait for the API limit to reset and run the installer again, or install `jq` (for example `pkg install jq`). A tag passed explicitly does not skip the lookup. |
| `has an invalid sha256 digest for provider asset`, or `for tool asset` | The release lists a digest for the asset that is not 64 hex characters. Nothing on disk was changed and the service was not stopped: both digests are checked before the swap. The installer follows with `Refusing to install an unverified provider binary.` or `Refusing to install an unverified urnet-tools.`. The release metadata needs correcting, so wait for a fixed release. |
| `SHA-256 digest mismatch for provider asset` | The downloaded tarball does not match the digest the release lists. Nothing was extracted or replaced. Run the installer again. If it repeats, the download is being altered or truncated on the way, so do not install it. |
| It reports that it restored the previous binary | The service failed to start on the new binary. The previous binary is back and the service was restarted on it. Read the miner log for the start failure before updating again. |

---

## Exit codes

A miner run that fails prints a `FATAL [exit <code>]: ...` line. It goes to stderr (so you see it in `docker logs` and the journal) and is written straight to the RAM log file `/dev/shm/urnetwork.log` (so you see it in `urnet-tools logs`). The message says what failed. A few CLI errors and a panic exit `2` with a plain message instead.

```sh
docker inspect <container> --format '{{.State.ExitCode}}'   # Docker
systemctl --user status urnetwork.service                   # systemd user unit
```

Exit `0` is a clean shutdown, for example after SIGTERM or a manual stop.

### Login (`auth`)

| Code | Meaning |
| :--- | :--- |
| 10 | The home directory could not be found, so there is nowhere to store the token. |
| 11 | The login request failed. A network error stopped it from reaching the API. |
| 12 | The API rejected the credentials. The email or password is wrong. |
| 13 | Verification is required. Finish the account setup in the app or on the web first. |
| 14 | The auth code request failed. A network error stopped it, or the code could not be read from stdin. |
| 15 | The auth code was rejected. It is expired, already used or invalid. Auth codes work only once. |
| 16 | The `~/.urnetwork` directory could not be created. |
| 17 | The token could not be written to `~/.urnetwork/jwt`. Check the permissions and free space. |

### Miner runtime

| Code | Meaning |
| :--- | :--- |
| 1 | A generic failure. The usual cause is that no launched slot authenticated in this run, and the log carries `no provider slot authenticated: tried N slots, top failure ...`. It also covers a refused startup, a shutdown that could not complete, and a run that ended with no stop request (the log says "provider stopped without a stop request"). Exit 0 now means a stop signal, a shutdown command or a hot swap. A miner with no slot to run, for example with direct off and every proxy removed, exits 1 and is restarted, so a later `proxy add` takes effect. A restart may succeed, so systemd restarts it on failure. The container start script retries it and exits after three consecutive crashes. See [No slot authenticated](#no-slot-authenticated). |
| 2 | A CLI usage error, a hotswap child pre-flight failure, or a panic. |
| 3 | The device needs setup: sign in or register. `provider setup` or `provider start` in a terminal does it. The Windows service stops restarting on 3, and a unit written by `provider service install` sets `RestartPreventExitStatus=3`. |
| 75 | A planned restart, or a rejected network sign-in. See [Exit 75](#exit-75). |
| 78 | The token is expired or invalid. The container start script deletes the stale token and signs in again. See [Login and auth](#login-and-auth). |
| 79 | Authentication stopped after repeated refusals. See [Authentication stopped after repeated failures](#authentication-stopped-after-repeated-failures). |

### `logs`

| Code | Meaning |
| :--- | :--- |
| 40 | No RAM log file at `/dev/shm/urnetwork.log`. Check that `URNETWORK_RAMLOGS=1` is set, or read the journal or `docker logs` instead. |

### `proxy refresh`

| Code | Meaning |
| :--- | :--- |
| 50 | `proxy.state` could not be read. The miner may not have started yet. |
| 51 | The miner is not running. |
| 52 | The miner has not run long enough. Proxies need 8 to 12 hours to warm up. `--force` overrides this. |
| 53 | The proxy lock could not be taken. Another proxy operation is running. |
| 54 | The desired proxy list could not be read. |
| 55 | The reload trigger path could not be found. |
| 56 | The reload trigger could not be written. |

### `proxy remove-dead`

| Code | Meaning |
| :--- | :--- |
| 60 | The miner is not running. |
| 61 | The miner has run for less than 65 minutes, so dead proxies are not confirmed yet. |
| 62 | The proxy list could not be updated. The message says why. |

### Proxy subcommand codes

Codes 70 to 77 and 80 to 83 come from one-shot proxy subcommands. Their meaning differs per command, so read the message on the `FATAL` line. None of them is a supervisor code.

| Code | Command | Meaning |
|------|---------|---------|
| 70 | `proxy add-source` | No URL provided. |
| 70 | `proxy trim` | The miner state could not be read, or the miner is not running. |
| 71 | `proxy add-source` | The proxy lock could not be taken. |
| 71 | `proxy trim` | The proxy trim cap could not be cleared. |
| 72 | `proxy add-source` | `proxy_url.json` could not be read. |
| 72 | `proxy trim` | The proxy trim cap could not be written. |
| 72 | `direct` | The direct setting could not be changed. |
| 73 | `proxy add-source` | `proxy_url.json` could not be written. |
| 74 | `proxy remove-source` | `proxy_url.json` could not be written. |
| 76 | `proxy remove-source` | `proxy_url.json` could not be read. |
| 77 | `proxy clear` | The proxy stores could not be cleared. |
| 80 | `proxy paste` | The input file could not be opened. |
| 81 | `proxy paste` | A temporary file could not be created, written or finalized. |
| 82 | `proxy paste` | The executable path could not be determined. |
| 83 | `proxy remove-source` | The proxy lock could not be taken. |

Exit 75 never comes from a one-shot proxy command. It is reserved for the miner runtime.

### Exit 75

Exit 75 has two causes. Read the exit log line before you act.

- **A planned restart.** The swap-thrash watchdog, or the liveness watchdog when the process made no progress for 10 minutes, asked for it. It is not a crash. Under systemd with `Restart=on-failure` the unit restarts the miner. The miner image's start script restarts `miner provide` after 5 seconds. The token is left alone. A one-shot `thrash_exit.<pid>` file in the state directory marks a planned restart. See [Swap-thrash watchdog](https://github.com/full-bars/sn/wiki/Configuration#swap-thrash-watchdog).
- **A rejected network sign-in** that was set aside for a fresh sign-in. Check `USER_AUTH` and `PASSWORD`, or `URNETWORK_AUTH_CODE`, before you touch the token.

`provide --all-operators` names the cause it saw in the operator log.

### Authentication stopped after repeated failures

A miner exits 79 only after it has asked for a sign-in 30 times over at least two hours and every attempt was refused. The streak lives in `auth_backoff.json` in the state directory (count, first and last failure, stopped, lifetime total, last reason). Fix the credentials (`provider auth`, or the container's `USER_AUTH` and `PASSWORD`), then start the miner again. A successful login resets the file. Deleting it also resets the streak.

The miner image's start script keeps the container up but parked and makes no further login attempt until you restart the container. Under systemd, set `RestartPreventExitStatus=79` in the unit so it parks instead of restarting. The repository's `deploy/urnetwork-provider.service` sets it. Check your unit with `systemctl --user show urnetwork.service -p RestartPreventExitStatus`.

### No slot authenticated

Every launched slot ended with an error before any of them authenticated, so the run ends instead of waiting with nothing running. The line names the count and the most common failure, for example `tried 2 slots, top failure (2): provider client identity requires recovery: http request attempts exhausted`. That wording points at the path, not the credentials: a slot whose proxy refuses the connection or never reaches the platform produces it, and `-v` prints one line per slot with the transport detail.

Check, in this order: that the proxies in `<state>/proxy` still answer (a dead list produces this on every restart), that the box can reach the platform directly, and only then the account. `urnet-tools proxy health` shows the per-address verdict, and `urnet-tools proxy remove-dead` drops the ones that will never answer.

### A shutdown that cannot complete exits 1

When a worker ignores cancellation, the miner stops waiting once the grace expires (about 35 seconds) and a five-second watchdog ends the process, writing an incident bundle before it does. The remaining shutdown steps are not run, so a blocked step cannot keep the process alive. The code is 1, which makes the supervisor start a clean process, except on a run that is already in network-sign-in quarantine: that path keeps 75, because the supervisor reads 75 as a deliberate quarantine and 1 as a crash worth restarting.

---

## Containers

### A container exits

1. Get the exit code: `docker inspect <container> --format '{{.State.ExitCode}}'`.
2. Find it in [Exit codes](#exit-codes).
3. Read the log. Run `docker exec <container> logs` when RAM logs are on. If it prints `RAMLOGS are not enabled`, run `docker logs <container>` instead.
4. Exit 78: the start script already tried to sign in again. Check that `USER_AUTH` and `PASSWORD`, or `URNETWORK_AUTH_CODE`, are set correctly.
5. Exit 79: the miner is parked after repeated login failures. Fix the credentials and restart the container.
6. Any other code points to a configuration or environment problem. The `FATAL` message names it.

More container setup help is in [Docker Deployment](https://github.com/full-bars/sn/wiki/Docker-Deployment) and [Miner Image](https://github.com/full-bars/sn/wiki/Miner-Image).

---

## Login and auth

| What you see | Fix |
| :--- | :--- |
| Exit 3 | The device needs setup. Run `provider setup`, or `provider start` in a terminal. |
| Exit 12 | Check the email and password in `USER_AUTH` and `PASSWORD`. |
| Exit 13 | Finish the account setup in the app or on the web, then start again. |
| Exit 15, or the auth code fails | Auth codes work only once and expire. Create a new one in the app or on the web. In Docker, mount `/root/.urnetwork` as a persistent volume, so a restart reuses the saved token and does not need the code again. |
| Exit 78 again and again in a container | The saved token is not kept between restarts. Mount `/root/.urnetwork` as a persistent volume and check the credentials in the environment. |
| Exit 79 | The node parked after 30 refusals over at least two hours. Fix the credentials, then restart the unit or container. |
| A command says you are not logged in | The token in `~/.urnetwork/jwt` belongs to one user. Run the command as the user that runs the miner. |
| `client_limit_refused` | The network's client limit is reached. Remove an unused device or disconnect a client, then start again. The provider's key is intact, so no recovery flag is needed. |
| `[identity] ... the platform rejected this client identity` | The platform removed this client, for example from the website. Only this slot stops. It confirms the loss with a second check, then registers a new identity by itself. The miner spaces new identities for the account (one at most every 5 seconds, one per slot per day, with a hold after a refusal). To keep a removed client off, remove its proxy or run `urnet-tools set identity-self-heal off` (or set `URNETWORK_IDENTITY_SELF_HEAL=0`). |
| `[identity] replacing rejected identities: ...` | Progress of that replacement: rejected, replaced, remaining and a rough time left. It is printed while the figures change. |
| `[notes] known errors since the last total: ...` | How often each known error appeared in the last 10 minutes. The first such line in the log ends with a note that says what it means. |
| `client_allocation_unresolved` | A request for a new client got no answer, so the provider will not create a second one. Check the network's client list. If it holds no client for this provider, delete the `.registration.allocation` file beside the credential, for example `~/.urnetwork/.provider.jwt.registration.allocation`, and start again. Keep the file while a client may exist. |

To check that a token exists without printing it:

```sh
test -s ~/.urnetwork/jwt && echo present
```

---

## Proxies

| What you see | How to confirm | Fix |
| :--- | :--- | :--- |
| Proxies are marked never-up or dropped | `urnet-tools proxy health` (read only) | Fix or replace the failing proxies. To drop them, run `urnet-tools proxy remove-dead`. |
| Proxies are missing or earn nothing | `urnet-tools proxy doctor`. It changes no setting and stops no proxy. In a terminal it may ask the platform about idle proxies, and it tests held proxies through them (sampled, about 3 KB each; `--test-all` for every one). Use `--dry-run` to skip both, or `--json` to skip the platform questions. | Follow the verdict and its next step. Exit code 0 means no warnings, 2 means warnings, 1 means the state could not be read. |
| No traffic flows | `urnet-tools proxy traffic` (read only) | See [Proxy Management](https://github.com/full-bars/sn/wiki/Proxy-Management) and the [log message reference](https://github.com/full-bars/sn/blob/main/docs/Log-Message-Reference.md) for `[proxy]` lines. |
| `proxy refresh` exits with 52 | The miner has run for less than 8 hours. | Wait, or run `urnet-tools proxy refresh --force`. |

> [!WARNING]
> `urnet-tools proxy remove-dead` removes proxies from your proxy source file and reloads the list. It asks before it removes each group. `urnet-tools proxy refresh --force` reloads the proxy list before the warmup is over. `urnet-tools proxy clear` removes every proxy from the list and reloads.

Adding and managing proxies is covered in [Adding Proxies](https://github.com/full-bars/sn/wiki/Adding-Proxies) and [Proxy Management](https://github.com/full-bars/sn/wiki/Proxy-Management).

### A proxy slot is TCP only

**Symptom:** The log says `[proxy][udp] slot=proxy:<address> tcp only, no udp: <cause>`.

**Cause:** The proxy's UDP relay failed a check or dropped a connection. The slot keeps serving over TCP and asks again later. The line says when.

**Fix:** Run `urnet-tools proxy scan` to check the proxies now. If the proxy keeps failing, ask its provider for SOCKS5 UDP ASSOCIATE support or replace it. See [Proxy Management](https://github.com/full-bars/sn/wiki/Proxy-Management).

### Lifetime totals and unique client counts

**Symptom:** The lifetime totals in `urnet-tools top` or in the `snapshot` reply look low, start from zero, or the unique client counts drop after a restart.

**Cause and answer:**

- The miner keeps the billed and moved byte totals, the session and contract counts and the proxy transitions in `provider_state.db`. They survive a restart, a reboot, an update and a hot swap. The first start of this build imports an existing `lifetime_metrics.json` once and leaves the file on disk.
- The unique client counts are not saved as a list. Client IDs stay in memory and are dropped 24 hours after their last observation. After a restart the hour and day figures start empty, and a client is counted again when it returns.
- A reset sets the totals to zero on purpose. `reset_lifetime_traffic` and `reset_unique_clients` are control-socket commands that need the value `RESET`. Check the audit log for a reset before you look for a bug.
- A lost or replaced `provider_state.db` also starts the totals from zero. Check that the miner runs as the same user and with the same state directory as before.

---

## Memory, CPU and disk

### A miner is stuck, slow or uses too much memory

Capture evidence before you restart anything. `urnet-tools diag` writes a plain `summary.txt`, logs and host facts without a restart. Add `--profile` for heap, goroutine and CPU profiles. See [Capture Diagnostics](https://github.com/full-bars/sn/wiki/Capture-Diagnostics).

Loopback profiling is also on by default at `127.0.0.1:6060`. These reads run on the host and change nothing:

```sh
# goroutines grouped by stack, the cheap first look
curl -s 127.0.0.1:6060/debug/pprof/goroutine?debug=1 | head -40
# where OS threads were created
curl -s 127.0.0.1:6060/debug/pprof/threadcreate?debug=1 | head -40
# the heap
curl -s 127.0.0.1:6060/debug/pprof/heap?debug=1 | head -40
# the OS thread count of the miner (systemd user unit)
ls /proc/$(systemctl --user show urnetwork -p MainPID --value)/task | wc -l
```

`goroutine?debug=2` prints every goroutine. On a host with tens of thousands of goroutines it costs memory and a short pause, so start with `debug=1`. The listener answers on loopback only, so any local user can read it, and a heap profile can hold tokens that were in memory. `urnet-tools set pprof off` turns it off and `urnet-tools set pprof 127.0.0.1:7000` moves it. If the default port stays in use, for example by another miner on the same host, the miner binds a free loopback port and the log names it.

### A miner is stuck and the control socket does not answer

Send `SIGUSR1` to the miner process:

```
kill -USR1 <pid>
```

The miner writes a goroutine profile to its standard error, between a `==== goroutine dump (SIGUSR1) <time> ====` line and a `==== end goroutine dump ====` line, and keeps running. Identical stacks are grouped with counts, and a dump over 1 MiB is cut and marked as truncated. It works when the control socket and the loopback profiling port do not answer. Read it in `journalctl`, `docker logs` or the miner log. Windows has no signal dump. A miner built before this release ignores the signal.

### Resource warnings at startup

**Symptom:** a `[proxy][resources]` line at startup, or `[proxy][resources] low memory headroom` while the miner runs.

The startup check compares the memory limits with an estimate of what the proxy pool needs. It reports a mismatch once and never changes the limits.

| Log line | Meaning |
| :--- | :--- |
| `[proxy][resources] warning: GOMEMLIMIT=... MiB is below the ~... MiB of heap this pool of ... proxies is expected to need ...` | The Go heap limit is short for the pool, so the runtime spends CPU on garbage collection. Raise the limit, or lower the pool. |
| `[proxy][resources] warning: this pool of ... proxies is expected to need about ... MiB of memory but this box gives the provider about ... MiB ...` | The whole process may not fit. Expect swapping and stalls. Lower the pool or move the miner to a larger box. |
| `[proxy][resources] effective RAM ceiling ... MiB (...)` | The RAM ceiling the miner tunes itself against, and which limit set it. Informational. |
| `[proxy][resources] low memory headroom: ... MiB available, below ... MiB ...` | The box is short of memory while running. Connected clients drive memory, so this can happen with no change in the proxy count. |

Lower the pool with `urnet-tools proxy trim <N>`. Read the miner's own decisions with `urnet-tools autopilot log`. To let the miner cap itself after a kill, run `urnet-tools set oom-cap on`. The default is `shadow`, which logs only.

### Memory growth and OOM kills

**Likely cause:** many proxies on a host without a memory profile.

**Fix:** set `URNETWORK_PROFILE=auto` or `eco` (or run `urnet-tools profile eco`, which restarts the miner), and turn on self-heal with `URNETWORK_SELF_HEAL=1` or `urnet-tools self-heal on`. If it still runs out of memory, run fewer proxies on that host. See the [swap-thrash watchdog](https://github.com/full-bars/sn/wiki/Configuration#swap-thrash-watchdog).

### CPU starvation

A pegged CPU delays the miner's signalling and shows up as frequent timeout errors on a stable network. If you limit the container with `--cpus`, give it enough CPU for the size of your proxy list.

### Disk space

**Symptom:** `No space left on device` errors.

**Fix:** turn on Docker log rotation (`--log-opt max-size=10m --log-opt max-file=3`) or RAM logs (`URNETWORK_RAMLOGS=1`), which write the log to `/dev/shm` instead of the disk.

---

## Updates and restarts

### The package manager updates this miner

**Symptom:** `provider update` prints `Not updated here: the package manager that installed this miner updates it.`

**Cause:** The binary was installed by a package manager. The provider never replaces such a binary.

**Fix:** Run the command the message prints.

### HotSwap declines on an existing node

**Symptom:** `urnet-tools hotswap`, or `urnet-tools update` on a release with HotSwap, restarts the miner instead of handing off with no downtime. The update prints `hotswap trigger unavailable (...); falling back to service restart`.

**Cause:** the handoff needs a `Type=notify` systemd unit. The retiring process aborts when systemd started it (`INVOCATION_ID` is set) but `NOTIFY_SOCKET` is empty. That is how a `Type=simple` unit looks. An older `Provider_Install_Linux.sh` wrote a unit with no `Type=` line. The current installer writes `Type=notify` with `NotifyAccess=all`. `urnet-tools update` converts an old unit when the binary it installs can signal readiness. That first update is a normal restart. Later updates hotswap.

**Confirm** (read only):

```sh
systemctl --user show urnetwork.service -p Type,NotifyAccess   # drop --user for a system unit
```

**Fix:** run `urnet-tools update` on a current release. The first update converts the unit and restarts once. See [HotSwap](https://github.com/full-bars/sn/wiki/HotSwap#which-update-hotswaps).

| Message | What to do |
| :--- | :--- |
| `note: ... is Type=simple but its unit file cannot be migrated automatically ...` | A file you control sets `Type=`. Set `Type=notify` and `NotifyAccess=all` there, then run `systemctl daemon-reload`. |
| `zero-downtime hotswap unavailable: the running provider was started before its systemd unit became Type=notify ...` | The unit was converted, but the miner has not restarted since. This update restarts it, and later updates hotswap. |

An update that restarts instead of handing off can report the `low_memory` outcome. A hotswap keeps the old and new miner resident while the old one drains, so the box must have enough memory for both. On a small box the update falls back to a plain restart.

For hot restart problems, see [Hot Restart troubleshooting](https://github.com/full-bars/sn/wiki/Hot-Restart#troubleshooting).

### Updater verification messages

After a restart or a handoff, `urnet-tools update` waits for the miner to report the new version. It prints a line when the wait would otherwise look silent.

| Line | Meaning | What to do |
| :--- | :--- | :--- |
| `verify: the updater cannot read the provider's image (normal for a provider with the port-443 permission); asking the provider for its own version` | A miner started with a file capability is non-dumpable. The updater asks it on the control socket and checks who answers. | Nothing. It prints once. An answer with the wrong version, or no answer, still fails the update. To avoid the notice, use the sysctl route in [Extender](https://github.com/full-bars/sn/wiki/Extender). |
| `verify: provider entry for state dir "<dir>" present but not ready (pid <n>, binaryDeleted=true) — restart has not landed` | Discovery sees the miner, but only the old process, whose binary was replaced. | Wait. It prints once. If the update later fails, check the unit with `urnet-tools status` and the miner log. |
| `verify: no provider entry matches state dir "<dir>"; discovery sees: <dirs>` | Discovery lists no miner for that state directory, so the restart has not landed or the directory differs. | Check that the state directory in the line is the one you expect. It prints once. |
| `verify: no matching provider yet (iteration <n>/<max>; discovery sees <k> provider(s))` | A heartbeat every fifth check while no entry is ready. | Wait, or read the earlier line for the reason. |

Under OpenRC, the updater reads the new version from build information and the release stamp. It does not run the new image as root. If neither holds a version, verification fails and the update reports what it saw.

### Extender setup refuses to elevate

`urnet-tools extender setup` binds an elevated run to the one miner it inspected. The root run resolves the miner again and stops when the result differs:

```text
elevated extender setup target changed after discovery; refusing to configure any provider (expected ..., resolved ...)
```

Nothing was changed. Root can see miners that an unprivileged user cannot, for example another user's unit. List them with `sudo urnet-tools providers --all`, then run setup again with an explicit `--unit` or `--state-dir`. When setup cannot name one miner uniquely, it prints `cannot safely elevate extender setup` and the same inventory command instead.

Without a terminal, setup stops and asks for `--route=sysctl`, `--route=capability` or `--route=skip`, even with `--yes`. See [Extender](https://github.com/full-bars/sn/wiki/Extender#choose-a-route-for-tcp-443-on-linux).

### Confirming a settings change

**Symptom:** `urnet-tools set <key> <value>` reports success, but the miner does not seem to use the new value.

The command's exit code only says that the request was accepted. The miner log says what it did:

```sh
urnet-tools logs | grep -E '\[control\]'
```

| Log line | Meaning |
| :--- | :--- |
| `⚙️ [control] set <key>=<v> (was <old>)` | Applied live. Nothing more to do. |
| `⚙️ [control] applied N queued override(s) from <file>: <keys>` | The miner was stopped when you ran the command. The change was queued and applied once when it started (the file is the claimed queue file it came from, which is removed after the values are saved). |
| `[control] <reason>, leaving <file> in place for inspection` | A claimed queue file could not be proven new, or the queue file is malformed. The provider keeps serving. Nothing newer is applied over that file. A `set` command still lands, except when the claim directory cannot be listed, the queue lock cannot be taken, or the queue file cannot be read or rewritten. Read the file. It can hold several queued changes, so run each change you still need again, and check that each command succeeds before you remove the file. |
| `⚠️ [control] ... persisted but live apply failed ...` | Saved, and it takes effect on the next restart. The live part failed. |
| `❌ [control] set <key>=<v> rejected: ...` | Not applied. The message says why. |
| `❌ [control] set <key>=<v> refused: the control queue <queue file> in state directory <dir> cannot settle this change: the claimed override files cannot be listed ...` | Not applied and not saved. The provider could not list the claim directory, so it cannot prove that no older unapplied claim would replay over this write. Check the permissions on the state directory and the open file limit of the provider process. Read commands keep answering. |
| `[control] keeping the claimed override files whose refusals are not archived yet: <error>` | The refusal archive cannot be used. The queued values still apply, the claimed files are kept, and one line covers the whole process. Fix or remove `pending_overrides.rejected.json`. A later drain archives the refusals and removes the files. |
| `[control] rejected queued override (key="<key>" op="<set\|clear>"): value too large (max 4096 bytes)` | The queued value is over the 4 KiB cap. Change it to a shorter value and run the command again. |
| `❌ [control] set <key>=<v> failed to persist, rolled back: ...` | The change could not be stored and was rolled back. |

**No `[control]` line at all** means the miner never got the request. Check that it runs and that its control socket is up. The socket is the sign of life. A PID alone is not enough.

```sh
urnet-tools status            # reports whether the control socket answers
urnet-tools providers --all   # as root, to find a second miner for the same user
```

If `status` shows a PID but no socket, look in the log for the control socket bind lines. A line about a live listener means another process holds the socket, and the provider binds it once that process exits. Other bind errors name the step that failed. The meaning of each line is in the [log message reference](https://github.com/full-bars/sn/blob/main/docs/Log-Message-Reference.md).

> [!NOTE]
> `profile` and `ramlogs` are set through the socket but need a restart, which `urnet-tools` does for you. Reads with `get` are not logged.

---

## The platform server check fails

`urnet-tools status` shows `platform auth: ... FAILED` and the log has `[platform-auth] check failed`. With the `default` setting nothing is refused, and the miner works as before. With `on` the failed connections are refused. Run `urnet-tools set platform-auth default` to accept them again. The reason `unavailable` means that no proof came back, for example through a server front that ends TLS itself. The reasons `expired` and `not_yet_valid` usually mean that the host clock is wrong.

## DNS lookups fail through the direct slot

**Symptom:** the log shows a framed block that starts with `Clients' DNS lookups through the direct slot fail`, `provider status` shows the same finding as a warning row, or `provider doctor` shows an `Exit DNS` row that is not ok.

Clients resolve names through the provider with DNS over HTTPS to well-known public servers, within a 5 second budget. The check asks each of those servers for one name from this host. It fails only when none of them answers. A network that blocks or slows those servers fails every lookup through the direct slot, and the network's quality check fails with it, so the network offers the device less on the direct slot.

A running miner with a direct slot checks 3 minutes after it starts and then every 6 hours. A run with only proxy slots checks nothing, because a proxy slot's exit leaves through its proxy. `provider doctor` runs the same check on demand, also while the miner is stopped.

**Fix:** nothing on the device changes how its network treats DNS over HTTPS. Run the miner on a network that allows it, or give it a proxy slot through a network that does: `provider proxy add <host:port>`. The finding leaves `provider status` when a later check passes.


## Extender

See [Firewall and common failure causes](https://github.com/full-bars/sn/wiki/Extender#firewall-and-common-failure-causes) and [If the role does not come up after a restart](https://github.com/full-bars/sn/wiki/Extender#if-the-role-does-not-come-up-after-a-restart) in the Extender guide. `urnet-tools extender status` and `urnet-tools extender events` show the current state.

---

## The log is too noisy

On a host with many proxies, most log bytes are the successful `[net][s]select` line and the contract lines.

1. Run `urnet-tools set log-level quiet`. The change is live. No restart is needed.
2. Watch the `[health][backend]` summary. It comes every 5 minutes.
3. To get all lines back, run `urnet-tools set log-level normal`.

Errors, warnings and state changes still show. The `[health][backend]` warning when a proxy stops reaching the backend shows at both log levels. At `normal` it comes at most once every 5 minutes.

We do not recommend `quiet` while you are troubleshooting. It hides lines that can help find the problem. Run `urnet-tools set log-level normal` first. It applies without a restart.

If you see `[health][backend] ... no good backend request`, the named proxy failed 3 or more API requests in 5 minutes and none worked. Read the error at the end of the line:

- `HTTP 401` or `403`: the platform refused the proxy's identity.
- `HTTP 429`: the platform is rate limiting.
- `HTTP 5xx` or `Timeout`: a platform or proxy problem. If many proxies fail at once, the platform is the likely cause.
- A proxy dial error: check that proxy with `urnet-tools proxy health`.

See the [log message reference](https://github.com/full-bars/sn/blob/main/docs/Log-Message-Reference.md) for each hidden line and its replacement.

---

## Other guides with troubleshooting sections

- [Hot Restart](https://github.com/full-bars/sn/wiki/Hot-Restart#troubleshooting)
- [Monitoring](https://github.com/full-bars/sn/wiki/Monitoring): metrics targets and dashboards
- [Capture Diagnostics](https://github.com/full-bars/sn/wiki/Capture-Diagnostics): `urnet-tools diag` messages
- [Proxy Management](https://github.com/full-bars/sn/wiki/Proxy-Management) and [Adding Proxies](https://github.com/full-bars/sn/wiki/Adding-Proxies)
- [Log message reference](https://github.com/full-bars/sn/blob/main/docs/Log-Message-Reference.md)

## A slot stays offline after I remove clients on the website

Leave the miner running. A saved login can still have weeks left before it expires. The platform can close a WebSocket after it opens. You may see no HTTP 401. When the platform refuses the login, the miner asks to renew that client ID. A proxy that was offline can do this when it connects again.

Check `urnet-tools status --json` for `identity_recovery`. The counters show confirmed checks, deferred attempts, create requests and stored replacements since startup. Check the `[identity]` lines for the reason a slot waits. Check the client limit and available disk space. Keep the account file and the saved logins in place. A restart does not clear the recovery budget.

Replacements are paced about 5 seconds apart, so a removal of hundreds of clients can finish in under an hour unless the platform refuses new clients. A refusal holds every slot for 5 minutes and doubles up to 1 hour while refusals continue. The miner saves the new login before it rebuilds the affected session. The old login stays on disk until the confirmation completes. That session can drop connections. The slot keeps its local totals. The new client has its own platform history.
