# HotSwap: updating the provider without a restart

HotSwap replaces the running provider with a new binary without stopping the service. The old process keeps serving what it already has while a new process starts, takes over, and the old one drains and exits. This page is the procedure, what you will see, and what it costs. Everything here was observed on a live node (Linux, systemd user unit, about 1,400 proxies), not just in tests.

> [!IMPORTANT]
> HotSwap removes the gap where **no provider process is running** (about 2 to 3 seconds on a plain restart on the test node). It does **not** keep your proxy connections up: the old process drops almost all of them within a second of the handover and the new process re-establishes them over about 30 seconds, the same ramp a plain restart has. Measured numbers are in [What it costs](#what-it-costs).

> [!WARNING]
> **Known limitation on sn miner builds before the fix (observed 2026-11-15).** On a miner node, the handoff starts and then aborts. The new process cannot take the provider key's owner lock (`.provider.key.registration.lock`), which the old process still holds. `clientauth/registration_store_unix.go` takes that lock without waiting and refuses with `errRegistrationOwnerActive`. The new process reports `startup_recovery_required` and exits, and the old process logs `Candidate failed active takeover (EOF). Aborting handoff; live provider retained.` The old process keeps serving and nothing is lost, but the node stays on the old binary. The old process now releases the lock when it sends the takeover message and takes it back if the handoff aborts. A node needs a build with that change on the running side before it can hot swap again. Until then, apply an update by restarting the service (`systemctl --user restart urnetwork.service`). A plain restart with the same binary starts normally. The 3.23 provider does not use this lock.

## What HotSwap is, and is not

- The new provider is a **separate OS process** started by the old one (`fork` and `exec` of the binary on disk). The two talk only over a private control socket, using READY, TAKEOVER and ACK messages.
- **Nothing is migrated.** Goroutines, connections and streams stay with the old process. The new process builds its own from scratch.
- The old process keeps its existing streams for a **graceful drain of up to 30 seconds**, then exits. New work goes to the new process.
- systemd is told about the new main PID, so `systemctl` and `Restart=on-failure` follow the new process (a crash after a swap is restarted normally).

> [!IMPORTANT]
> A stream that is still open when the old process exits after its 30-second drain is cut, and the client has to reconnect through the new process. Short flows finish on the old process. This drain cut has not been measured per stream yet.

## How to update with HotSwap

There is nothing to set up and no script to run. Use the normal update command:

```bash
urnet-tools update                          # latest release
urnet-tools update --tag v2026.10.21-1077735390-meso   # a specific release (a downgrade works the same way)
```

When a newer tool is available, `urnet-tools update` installs it first and runs it again before it touches the provider. If the install or the second run fails, the running tool continues. Verification asks the provider for its version over the control socket when the updater cannot read the running image. That happens for a provider with the port-443 file capability, and the updater says so once instead of printing the raw error. Under OpenRC, the updater reads the new version from build information and the release stamp only. It never runs the new image as root, and it fails closed when it cannot read a version.

`urnet-tools update` decides for itself: it hands off to the new binary when the node is eligible and falls back to a normal restart when it is not, and it prints which one it did and why. `update -n` is a dry run, but it currently prints only the target version, not whether the update will hotswap or restart.

> [!NOTE]
> `urnet-tools` is reachable from every kind of shell without any setup. The installer links `urnet-tools` and `urnetwork` into `~/.local/bin` (found by the shell behind `ssh host urnet-tools ...` and by cron, neither of which reads `~/.bashrc`), into `/usr/local/bin` so root and other users find them (directly when run as root, otherwise through passwordless `sudo`). In `/usr/local/bin`, `urnet-tools`, `urtop` and `urlogs` are small launchers: root runs its own copy in `/usr/local/libexec/urnetwork` and the installing user runs the copy in the install directory (see [root safety](root-safety.md)). The installer also writes the PATH block to `~/.bashrc`, `~/.profile` and `~/.zshenv`. A node installed before that is repaired by its next `urnet-tools update`. If root still cannot find it, the box has no passwordless `sudo` for the installing user; the installer and `update` cannot write `/usr/local/bin` unprivileged, so run the single `sudo <install>/bin/urnet-tools __root-tool` line the installer prints.

### Which update hotswaps

A node qualifies when the running provider and the new binary are both **v3.23.0-fix.31.0 or newer** and the provider was started by a systemd unit that is `Type=notify`. The current installer writes `Type=notify` with `NotifyAccess=all`, so a fresh install is eligible. An older installer wrote a unit with no `Type=` line (systemd's default, `simple`), so a node installed that way is not eligible yet. `urnet-tools update` fixes that for you:

| Update | What `urnet-tools update` does | Downtime |
|---|---|---|
| The first update on a build that includes the unit migration | Converts the unit to `Type=notify` (and reloads systemd), then restarts the provider once so it starts with a notify socket | a few seconds (a normal restart) |
| Every update after that | Hands off to the new binary | no gap without a process, but proxy connections ramp back up over about 30 s (see [What it costs](#what-it-costs)) |

You can see whether a node is ready at any time:

```bash
systemctl --user show urnetwork.service -p Type,NotifyAccess   # drop --user for a system unit
```

`Type=notify` and `NotifyAccess=all` means the next update will hotswap.

> [!IMPORTANT]
> Builds up to and including v3.23.0-fix.32.0 do not perform the unit migration on units with no `Type=` line, so on those the update always restarts. Once a node is on a build with the fix, the sequence above applies: the next update migrates and restarts, and the one after that hotswaps. If you would rather a node never hotswap, use `urnet-tools restart` after installing an update by hand.

## What you will see

`urnet-tools update` prints the download, the checksum check, the binary swap, then:

```text
triggered zero-downtime HotSwap handoff (SIGUSR2 sent to PID <old>)
provider urnetwork.service handed off (pid <old> -> <new>), waiting for version <tag>...
verified urnetwork.service running <tag> (pid <new>; running image ... matches)
```

A current miner reports an instance ID on its control socket. The updater confirms the handoff only when a new instance reports the takeover. If the old instance still answers, the updater restores the previous binary. If another instance answers, or nothing answers, it keeps the new binary and asks you to check `urnet-tools status`.

If the unit is not eligible you get `hotswap trigger unavailable (...); falling back to service restart` and a normal restart instead. The provider log shows the handoff:

```text
[hotswap] Initiating zero-downtime handoff (live parent PID <old> ...)
[hotswap] Candidate PID <new> passed pre-flight -> announced READY to parent
[hotswap] TAKEOVER received from parent ... -> candidate assuming live traffic
[hotswap] Candidate PID <new> confirmed active takeover (ACK received)!
[hotswap] systemd updated: MAINPID=<new>
[hotswap] Parent PID <old> entering graceful stream drain (max 30s)...
```

## When a handoff aborts

The old process closes its control socket and releases its state store before it sends TAKEOVER, so the candidate can take them over. If the candidate never confirms (the TAKEOVER cannot be sent, the ACK is an error, or no ACK arrives within the timeout), the old process kills the candidate, logs `Aborting handoff; live provider retained.` and undoes what it released. It reopens `provider_state.db`, then rebinds `provider.sock`, in that order, so the first control request after the socket answers again sees the restored state. Before this restore the aborted parent kept serving traffic with no control socket, which on Windows was the handoff's only way to talk to the provider.

If the socket cannot be rebound, the failure is logged as `Failed to restore control socket after aborted handoff` and joined to the handoff error, so `urnet-tools update` reports it instead of showing a handoff that merely did not happen. A provider that is already shutting down does not rebind. If the candidate still holds `provider_state.db` when the parent tries to reopen it, the parent keeps serving and its state writes fail until the candidate exits, and the log says so.

## Lifetime data during a handoff

The old process hands its lifetime counters to the new one before it exits. After the new process takes `provider_state.db`, the draining parent writes small delta files beside it, `lifetime-delta-<id>.json` and `lifetime-clients-delta-<id>.json`. The client file carries only a count. The successor replays each file once and deletes it, so a restart in the middle of a drain cannot lose or double count the traffic. The parent also waits for its slots to fold their final counters before it flushes. Do not remove these files by hand while a handoff is running. See [Lifetime counters](https://github.com/full-bars/sn/wiki/Configuration#-lifetime-counters).

A failed or stuck final flush is waited for. While the new process is running, the wait and the retries have no limit, because that process keeps the node online. Once the new process has ended, for any reason, the old process asks the control socket whether another provider answers. A later process may have taken over, and then the retry stays without a limit. While nothing answers, the retry runs on a 30 second budget, and an answer ends that budget again. Once it is spent, the old process prints one line with the traffic bytes and client records it could not save, tries to write the same line to `events.log`, and exits 1. Just before it gives up, the old process asks once more, while the save is still being retried. The budget also ends a save that is stuck in a disk write. The line then says that the counts cannot be read if the stuck save holds them. The last writes after that share a 10 second limit, so a hung disk cannot hold the exit, and it can keep the line out of `events.log`. A save that panics is reported with its stack and ends the drain with exit 1. Under the installed systemd unit the new process is the main process after the handover, so systemd decides on a restart from how the new process ended, and a new process that exited with status 0 leaves the unit stopped. The exit 1 of the old process restarts a provider where the supervisor watches the old process. The delta files it already wrote stay on disk for the successor that starts.

## Windows

HotSwap is declined on Windows in this release, before any candidate is started. The bundled Windows supervisor waits on the original miner command and returns when it exits cleanly, so after a takeover the new provider would not be supervised: the service could stop while a provider is still running, or leave no provider at all. The CLI preflight reports the decline before it contacts the provider, and the provider refuses the handoff itself with `hot-swap not supported: supervisor adoption is not implemented on Windows in this release, so the running provider stays as it is`. Unix behaviour is unchanged.

## macOS and FreeBSD

HotSwap is declined on macOS and FreeBSD. The update does not start a candidate, so it does not hot swap. It uses a service restart instead.

- **macOS.** The launchd plist keeps the service alive without an abandon-process-group setting. When the old process exits, launchd would kill the successor too, so the update declines the hot swap.
- **FreeBSD.** The rc script runs the provider under `daemon(8)`, which does not track the successor. The update declines the hot swap.

Run `urnet-tools update` as usual. On macOS, the decline message says to restart the provider manually after the update. Check that the provider runs after the update.

## What it costs

Measured on a node with about 1,300 established proxy connections, hotswapping in both directions between two releases:

| Item | Observed |
|---|---|
| Candidate takes over live traffic | about 0.15 s after it starts, before most proxies are up |
| Old process's proxy connections | **dropped from about 1,300 to about 45 within about 1 s** of the handover, then held at that level for the drain |
| Old process lifetime after takeover | about 30 s (the drain), then it exits |
| New process build-up | connections back to 50% of the original after about 16 s, about 85% after about 30 s, a plateau of about 90% (goroutines from about 4,500 at +4 s to about 28,000 at +30 s) |
| Compared with a plain restart | the same ramp: a restart reached the same level in about 28 s. HotSwap saves the 2 to 3 second window with no process, not the ramp |
| Memory | both processes are alive for about 30 s, so peak memory is roughly old plus new |
| Provider log | no gap longer than about 1.3 s across the swap |
| `urnet-tools update` wall time | about 10 s, mostly a fixed 3-second poll while it waits to see the new PID |

> [!WARNING]
> In one of the two directions the **old process re-established about 1,000 connections of its own during its drain**, so for about 30 s both processes held roughly 1,000 connections to the same client identities (about 2,100 established in total). That happened when the process being replaced was itself a previous HotSwap candidate, and did not happen when it had been started normally. The backend keeps one resident per client and a newer instance replaces the older one, so this is at best wasted work and at worst two instances displacing each other; the effect on traffic and earnings has not been measured.

> [!CAUTION]
> Capacity is reduced while the new process builds up, and the larger the proxy list the longer that takes. On a node that cannot fit two provider processes in RAM, prefer `urnet-tools restart` for updates.

## Diagnostics after a swap

Loopback pprof is on by default at `127.0.0.1:6060` (turn it off with `urnet-tools set pprof off`). During a swap the old process holds that port, so the new one retries the bind in the background until the old one exits, then serves pprof. (Before that retry existed, diagnostics disappeared on every other hotswap.)

## Related

- [Troubleshooting: HotSwap declines on an existing node](https://github.com/full-bars/sn/wiki/Troubleshooting#hotswap-declines-on-an-existing-node)
- [Monitoring: `urnet_hotswap_outcomes_total`](https://github.com/full-bars/sn/wiki/Monitoring)
