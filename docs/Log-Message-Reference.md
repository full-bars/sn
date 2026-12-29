# Log Message Reference

This page lists the log line prefixes the provider emits. Prefixes mirror the subsystem that produced the line. Emoji marks the high-value frequent lines.

## Standard prefixes

| Prefix | Meaning |
|--------|---------|
| `[api-token]` | API bearer refresh: scheduled refresh, retry, rejection. Carries `client=<id>` |
| `[audit]` | System auditor warnings: host limits below recommended values |
| `[auth]` | Login and token authentication events |
| `[billable_rate]` | Billable transfer rate sampling |
| `[control]` | Control-socket command handling, applied values, rejected values |
| `[direct]` | Direct providing (no proxy) status |
| `[earn]` | Per-minute earning windows: billable_1m, billable_5m, billable_15m, billable_60m |
| `[encryption]` | Packet encryption subsystem events |
| `[family]` | Control connection address family: a demotion, its removal, or a clear after a network change |
| `[gossip]` | Extender mesh: node startup identity, peer connections, applied records |
| `[health]` | Health heartbeat: uptime, profile, heap, sys, connections |
| `[hot-restart]` | Hot-restart enablement and trigger events |
| `[hotswap]` | Zero-downtime binary reload handoff: candidate, promos, takeovers |
| `[hourly-maintenance]` | Hourly maintenance tasks |
| `[identity]` | Identity outcome tally at startup (minted, replaced, adopted, revoked), and the self-heal lines for a saved login kept, paused or replaced |
| `[import]` | Legacy import proof store: rejection, revocation, withdrawal, re-proof |
| `[init]` | Startup initialization phases |
| `[jwt]` | JWT lifecycle: mint, refresh, expiry warnings |
| `[jwt-store]` | Client JWT store: persist, prune, reload |
| `[lifetime]` | All-time counter summary and lifetime store warnings |
| `[mem]` | Memory pressure monitor |
| `[metrics]` | Prometheus metrics endpoint events |
| `[no-direct]` | Direct providing disabled notices |
| `[pace]` | Warmup pace monitor: progress toward fleet up |
| `[persist]` | State persistence warnings |
| `[pool]` | Message pool size and resize events |
| `[pqe]` | Post-quantum encryption events |
| `[profile]` | Tuning profile application |
| `[provider]` | Provider identity and version lines |
| `[proxy]` | Proxy lifecycle: add, remove, health, reload |
| `[proxy-quality]` | Proxy quality grading events |
| `[proxy][cleanup]` | Proxy cleanup pass: automatic removal, degraded threshold, proxy lock and state write warnings |
| `[relay]` | Relay connection events |
| `[report]` | Leftover bandwidth report posts. The hub that received them was removed, so you should not see these on a normal setup. |
| `[security]` | Provider-local guard observations: a refused interface address read, its recovery, and the platform-observed address count at V(1) |
| `[session]` | Identity session events |
| `[profit]` | Profit heartbeat: earning yes/no, clients, rate, billable bytes today and this session's peak rates |
| `[startup]` | Startup phase markers, the Ready summary, and the extender head-start line |
| `[state]` | State store: settings and stage recording, store refused or unavailable, recovery backup removal |
| `[status]` | Status server events |
| `[systemd]` | systemd integration events |
| `[thrashcap]` | Swap-thrash cap: cleared on recovery, relaxed in stages, persistence warnings |
| `[traffic]` | Data-plane traffic: rx/tx rates, clients |

## Verbosity

`-v` is V(1) and `-vv` is V(2). Lines at those levels are trace detail and are absent by default.

- `[s]event=sequence_exit reason=ack_lifetime ...` is V(1). An ack-lifetime expiry is the ordinary outcome for a destination with no route, and a start with hundreds of unreachable identities printed one full line per identity at default verbosity. Every other `sequence_exit` reason stays at info, and the ack-lifetime line keeps every field, so `-v` reproduces the old output exactly.

## Lines added or changed in this release

- **Contract close reports.** `[contract]close reports the platform has not acknowledged hold <n> bytes, at least <limit>: no new contract requests until they retire` means the provider paused new contract requests. `[contract]close reports hold <n> bytes, under <limit>: contract requests resume` ends the pause.
- **Encryption sessions.** `[tls]<tag> retired idle session for peer <id> as <role> c=<true|false> for capacity` means the encryption session table was full, so the provider closed an idle session to admit a new peer. It prints at log level 1 or higher.
- **TLS ClientHello.** `⚙️ [control] applied tls_hello=<on|off> (was <on|off>), new TLS connections change and open connections keep their hello` reports the setting at provider startup and after a live set or clear. `on` selects Chrome and `off` selects Go.
- **Backup DoH servers.** `⚙️ [control] applied dns_backup=<on|off> (was <on|off>)` reports the setting at provider startup and after a live set or clear. `off` turns the backup DoH servers off before the next lookup.
- **Queued overrides.** A change made while the provider is stopped waits in `pending_overrides.json`. The provider applies each queued change once, across crashes, restarts, hot swaps and concurrent socket writes. It renames the queue to `pending_overrides.claimed.<seq>.<id>`, saves the values and a receipt for that file together, then removes the file. The guarantee covers a process crash at any point and does not cover a power loss. After a power loss that undoes the removal of a claimed file, the file can come back without its receipt. The provider replays nothing from it and stops applying queued changes at that file, and the log names it. Remove that file to continue. A new claim takes a sequence one past every number in use: the high-water mark, the receipts, the on-disk names and the superseded-key records. A stale key record then cannot mark a newer claim dead. The lines below are in the order a batch meets them.
  - `[control] claimed pending_overrides.json as <claimed file>` marks the rename. `[control] claimed <queue file> as <claimed file> but could not sync <dir>: <error>` means the directory sync after the rename failed. The batch is still claimed and the next drain applies it.
  - `⚙️ [control] applied <n> queued override(s) from <claimed file>: <key=value, cleared key>` names each setting the batch changed. The start takes these from the claimed file, which is then removed.
  - `[control] rejected queued override (key="<key>" op="<set|clear>"): <reason>. Kept in pending_overrides.rejected.json` is one line per refused op. The provider checks a queued op with the same grammar the socket uses, so an unknown key, an unknown op or a value over 4 KiB is refused with that reason (`value too large (max 4096 bytes)` is the cap). The op is also appended to `pending_overrides.rejected.json` for `urnet-tools status` to show, and the reason is cut at 200 bytes on a character boundary. The archive also cuts a value past 4 KiB, a key past 256 bytes and an op name past 32 bytes, and marks the cut with `...`.
  - `[control] keeping the claimed override files whose refusals are not archived yet: <error>` means the provider probed `pending_overrides.rejected.json` before it applied any batch of the drain and cannot use it. The line prints once for the process, whatever the number of kept files and drains. Every batch with a refusal is committed and kept, `[control] applied queued overrides but kept the claimed queue file <path>: its refusals are not archived yet, and its receipt stops a replay` follows for each one, and a later drain retries the archive and removes the file. `[control] could not archive the refused overrides from <file> (<error>); committing the batch and keeping the claimed file until the refusals are archived` is the same decision when the probe passed and this one write failed, and `[control] keeping the claimed queue file <path>: its refusals are not archived yet: <error>` repeats that failure once per start.
  - `[control] applied queued overrides but could not remove the claimed queue file <path>; its receipt stops a replay and the next merge removes it: <error>` and `[control] could not remove the claimed queue file <path> whose receipt is already persisted: <error>` mean the cleanup failed after the values were saved. `[control] removed the claimed queue file <path>, already applied` is the later cleanup. `[control] removed the claimed queue file <path> but could not sync <dir>: <error>` means the directory sync after the delete failed. The values are saved, and the provider never applies that file a second time. If a power loss brings the file back, the provider either removes it or stops the queue at it.
  - `[control] applied <n> queued override(s) in memory but failed to persist, rolled the values back and left the claimed queue file <path> in place to retry next start: <error>` means the save failed. Nothing took effect and the claimed file waits for the next drain.
  - `[control] failed to claim pending_overrides.json, leaving it in place to retry next start: <error>` means the rename did not happen. The changes stay in the queue. At most 8 claimed files that are not yet applied can exist, and past that limit this line carries `<n> unapplied claimed queue files are already live in <dir>, at the bound of 8`.
  - `[control] failed to acquire pending_overrides.json lock, skipping merge: <error>` means the provider could not take the client's lock (normally a permission problem on the state dir). The queue stays for the next start.
  - `[control] control socket listening <duration> after the queue merge` records the whole startup span. The clock starts just before the startup merge and stops once the socket is bound and the second queue read and its live effects have run. An op written to the queue before that second read is applied there the way the socket's own `set` or `clear` does. A live key lands then and a restart-only key is stored for the next start.
  - A socket `set`, `clear` or `proxy audit on|off` first drains the queue under the same lock and keeps the lock through its own save. A queued op is always older than the value the command acknowledges. `[control] <key> supersedes <n> unapplied queued override(s) for the same key` and `[control] dropped the queued override(s) for the key(s) this change writes from pending_overrides.json: the socket value is newer` say that an older queued value for the changed key was discarded. `[control] skipped queued override (key="<key>" op="<set|clear>") from <claimed file>: a later socket write changed the same key` is the same decision when that batch is applied later.
  - `❌ [control] set <key>=<value> refused: the control queue <queue file> in state directory <dir> cannot settle this change: the claimed override files cannot be listed, so nothing older can be proven gone: <error>` (the same shape with `clear <key>` or `audit <action>`) means the provider could not list the claim directory. Without that listing it cannot prove that no older unapplied claim would replay over this write, so it refuses this one change and saves nothing. Check the permissions on the state directory and the open file limit of the provider process. The provider retries the listing once before it refuses. Read commands keep answering.
  - `[control] could not restore the queued overrides in <queue file> after a failed change: <error>` and `[control] could not clear <queue file> after a failed change: <error>` appear when the socket command's own save failed and the provider could not put the queue back as it was. A failed command normally leaves the queued value in place. After one of these two lines the provider could not put the queue back, so the queued value for the changed key may be gone. Read `pending_overrides.json` and queue again any change that is missing.
  - A claimed file the provider cannot apply does not refuse a command and does not stop the provider. `[control] <reason>, leaving <file> in place for inspection` means the file could not be proven new, or the fresh queue is malformed (`<reason>` then reads `pending_overrides.json is malformed: <error>`). The provider applies the batches before it, applies nothing newer, and a socket command still lands. `[control] <error>, leaving <file> in place; it is not a batch this provider can apply` means the file is provably malformed, so the queue behind it still applies. `[control] ignoring <name> in <dir>: its name is not a claimed queue file, and it holds no batch this provider can apply` names a stray file with the claim prefix. Each of these three prints once per start.
  - `⚠️ [control] queued <set|clear> <key>: live apply failed, takes effect on restart: <error>` means the stored setting could not be adopted live. `⚠️ [control] carrier live apply failed: <error>` means the extender role could not be replaced after a carrier key changed.
  - `[control] not appending to pending_overrides.rejected.json: it is not readable as a list of rejected overrides: <error>` means that file was left untouched for inspection. `[control] not appending to pending_overrides.rejected.json: the archive cannot be read: <error>` means the same for an archive that cannot be read. In both cases the claimed file stays on disk and the other queued values still apply.
  - `[control] failed to encode pending_overrides.rejected.json: <error>`, `[control] failed to write pending_overrides.rejected.json: <error>` and `[control] failed to replace pending_overrides.rejected.json: <error>` mean the archive could not be updated. Check the free space and permissions of the state directory. The claimed file stays until a later drain archives the refusals.
  - `[control] keeping the claimed queue file <path>: it is already applied but cannot be read to archive its refusals: <error>` means the values are saved but the file cannot be read again. Check its permissions. The line prints once per start.
  - `[control] failed to create <dir> dir, skipping merge: <error>` means the state directory is missing and could not be created, so the queue was not read.
- **Control socket bind.** The provider keeps trying to bind `provider.sock` while another process holds it, and it checks the bound socket every 30 seconds. These lines show each step:
  - `⚠️ [control] control socket <path> already has a live listener (control socket has a live listener); is another provider instance running?; urnet-tools cannot reach this provider yet, trying again every 1s` appears at start, then about once a minute while the other process still holds the socket. The old provider is usually still shutting down after a restart. Wait a minute. If the line stays after the old process should be gone, run `urnet-tools providers --all` as root to find a second provider of the same user.
  - `⚠️ [control] failed to bind the control socket, trying again every 1s: <error>` appears for a bind failure after start, then about once a minute. The error names the step that failed, such as `control socket listen`, `control socket chmod` or `control socket ACL`. Check the owner and permissions of the state directory and the free disk space.
  - `⚠️ [control] socket <path> does not answer, binding it again` appears each time the 30 second check finds the bound socket silent or its file gone. The bind follows. If the line repeats, another process keeps removing or replacing `provider.sock`.
  - `[control] control socket bound after <n> failed attempts` appears when a bind succeeds after one or more failures. `<n>` counts the failed attempts since the last success, and a start that found a live holder counts as the first. The socket is up, so no action is needed.

  After a bind that happens after start, the provider applies the queued changes again, the same as at start. The `control socket listening <duration> after the queue merge` line only times the startup bind, so it does not appear after a later bind.
- **OOM cap switched on.** After `urnet-tools set oom-cap on`, one of three lines says what the mode means for this pool. `[oomcap] mode on: automatic cap <n> (oomcap) would shed about <m> of <k> running proxies on the next desired-set read if this mode is still in force` names the cap and the cost. `[oomcap] mode on: automatic cap <n> (<source>) is standing, but the operator trim cap is the effective limit` means your own trim cap is tighter. `[oomcap] mode on: no automatic cap is standing, so the pool is not trimmed by it until an OOM kill sets one` means nothing changes now. Set `oom-cap shadow` if the shed count is not what you want.
- **OOM cap forgotten.** `[oomcap] cleared the automatic start cap <n> -> none (the kill switch forgets the standing cap)` prints when `oom-cap off` takes effect, including an `off` that was queued while the provider was stopped. `[oomcap] warn: could not clear the automatic cap <n> (<error>); it stays in place and is not enforced while the mode is off` means the cap file could not be written.
- **Memory shed.** `[proxy][memshed] shed: cap <n> (parking <m> of <k> running), heap at the limit with the host short of memory` marks a shed step. `[proxy][memshed] regrow: cap <n>, heap and host are calm` marks a step back up. The other kinds carry their reason: `[proxy][memshed] blocked: the last step freed less than 30 percent of the expected memory, so the memory is elsewhere`, `[proxy][memshed] floor: the cap would go below the floor of 50 proxies`, `[proxy][memshed] budget: a day of shedding reached 30 percent of the starting pool`, and `[proxy][memshed] expire: the cap reached its 24 hour hold`. In `shadow` mode, the default, each line carries `(shadow, nothing parked)` after the kind word and no proxy is parked. In `off` mode the shed writes no lines. In `on` mode a shed, regrow, or expire reloads the pool.
- **State folder refused at startup.** The provider prints `provider startup refused: <error>` to stderr, then, when the state folder belongs to another user or other users can change it, `The state folder <dir> belongs to another user or can be changed by other users, so the provider won't keep its keys there. Make it private to the user that runs the provider, then start it again: <command>`. The command is a mode change when the provider user owns the folder and an ownership change when another user owns it. Run the printed command, then start the provider again.
- **Lifetime summary.** `♾️⚖️ [lifetime] all-time (<since>): post-quantum=<n> classical=<n> tls-only=<n> contracts_acquired=<n> proxies_recovered=<n> lost=<n> billable_total=<bytes>` prints at most once per earn interval, and only when one of those counters moved. `post-quantum` and `classical` count end-to-end sessions. `tls-only` counts peers that were served without end-to-end encryption, once per visit, after the peer goes quiet. The parenthesized field says when the totals began, for example `since 2026-12-03 10:00 PST`; an approximated start adds `, start approximate, totals include earlier history`, and a store that never recorded one reads `since unknown`. The store warnings are `⚠️ [lifetime] corrupt lifetime metrics record in provider_state.db; degrading to zero: <error>`, `⚠️ [lifetime] corrupt legacy lifetime file <path>; degrading to zero: <error>`, `⚠️ [lifetime] lifetime store unavailable; continuing in memory: <error>`, `⚠️ [lifetime] unique-client store unavailable; continuing in memory: <error>`, and the unique-client pair `⚠️ [lifetime] corrupt unique-client metadata in provider_state.db; degrading to zero: <error>` and `⚠️ [lifetime] skipped <n> corrupt unique-client entry(ies) in provider_state.db`. A store that degrades to zero keeps serving; fix the file or restore a good copy with the provider stopped.
- **Old client records.** `[lifetime] removed the per client records an earlier build kept; only the count is saved` prints when the miner deletes records that an earlier build saved. `[lifetime] removed a client handoff file that this build does not apply: <file>` prints when it deletes a handoff file that may name clients. `⚠️ [lifetime] a client handoff file could not be removed (will retry): <error>` means that delete failed. Check the permissions of the state directory if it repeats.
- **Control connection family.** `[family]demote family=<4|6> strikes=<n> for=<duration>` marks a demotion; the wait starts at 5 minutes and doubles on each further strike up to 6 hours. `[family]undemote family=<n> (contradicted)` means later evidence removed it, and `[family]clear (network changed)` means a network change dropped everything learned. A demotion narrows the API and connect dials to the other family for its duration.
- **Provider-local read refusal and recovery.** `[security]provider local addresses unreadable, public destinations are allowed until a read succeeds: <error>` prints once while the platform refuses the interface address read, and the guard allows public destinations meanwhile. `[security]provider local addresses readable again, the provider local rule is enforced` prints once when the read succeeds after such a period. Neither line names an address. A refused read that follows a good one prints `[security]provider local addresses unreadable, keeping the last read: <error>` instead, and the last good snapshot stays in force.
- **Provider-local refusals are silent.** A refused packet writes no log line. The guard's platform-observed addresses print a count only at V(1): `[security] <client tag> observed addresses count=<n>`. The reason string is not written anywhere in this line; the provider diagnostics a client reads carry the blocked packet and byte counts and the policy generation instead. A refusal is a drop and is not reported as abuse.
- **IPv6 pin of a proxied slot.** `🌐 [ipv6] proxy:<host>:<port>: IPv6 pin on (the proxy reaches the platform over IPv6)` is printed when a slot joins the pinned set, and `🌐 [ipv6] proxy:<host>:<port>: IPv6 pin off` when it leaves. Both print at default verbosity. A pin that keeps failing in service prints `🌐 [ipv6] proxy:<host>:<port>: 3 IPv6 dials failed through the proxy while it carried IPv4; recording no`. The probe detail is V(2): `[ipv6] proxy:<host>:<port>: probe yes (v4 control yes, v6 yes)`. The pin dials through the slot's proxy, so it runs on a host that has no IPv6 of its own.
- **Control-plane tally.** One line per wave replaces one warning per slot: `⚠️ [control] 465 of 465 identities authenticated but not control-connected after 1m; oldest 3m12s; sample: 203.0.113.9:1081, 198.51.100.4:1081`. It prints when the not-connected count changes and repeats an unchanged count at most every five minutes, so a single stuck slot cannot print for the life of the process. `oldest` is the longest wait of a slot that authenticated and has not dialed, not the process's uptime. The sample names each proxy address once: several slots can sit behind one address, and a per-identity sample spent its slots repeating that address and hid how broad the problem was.
- **Identity outcomes are counted, not printed per slot.** The startup summary gains a clause only when an identity was decided in this start: `; identity: 12 minted new, 3 minted replacement, 4 adopted, 0 revoked`. A start that reused every saved identity prints exactly the line it printed before, so nothing new appears on a healthy host. When the platform rejects the identities the pool presented past `max(3, 5% of them)`, one warning follows: `⚠️ [identity] 37 of 500 saved identities were replaced or refused this start (threshold 25); check first that the state directory is the one holding the identities (wrong mount, a restore older than the identities, permissions), then whether the platform is refusing identities that used to work`. The decision is made when the last slot resolves, never at the first heartbeat: a rate over the slots that happened to come up first is not a rate over the pool. A start that finds no saved identity at all raises no warning, because a first start mints every identity by design; that case is visible as `0 reused, N new` in the same summary. Per-slot detail — which slot, which outcome, the reason, the time — is appended to the `identity_events` record in `provider_state.db` (bounded at 2000) rather than to the log. A host running with hot restart off mints every identity by contract on every start, so that path writes no per-slot event: there the tally's `0 reused, N new` is the count.
- **Startup summary.** After the first heartbeat interval: `[startup] 500 slots: 465 auth ok, 31 pending, 4 failed (500 reused, 0 new); control-connected 232`.
- **UDP relay refusal.** `[proxy][udp] slot=proxy:192.0.2.10:1081 udp relay unavailable (...); h3 and client udp disabled for this slot, tcp only; action: check proxy credentials`.
- **Client UDP refused.** `[proxy][udp] slot=proxy:192.0.2.10:1081 client udp refused: no-relay (12 since the last line for this proxy)`. A proxied identity carries its clients' UDP through the proxy's UDP relay, one association per flow. The reason is `no-relay`, `exit-mismatch`, `ipv6 destination` or `association failed`. A refused flow is an error, never a socket on the host, and the line is rate limited per slot and reason.
- **A proxy slot carries UDP.** `[proxy][udp] slot=proxy:192.0.2.10:1081 udp goes through the proxy (SOCKS5 UDP ASSOCIATE)` prints when the slot starts carrying its exit's UDP through the proxy, and the diagnostics record `proxy_udp_enabled` follows it.
- **A proxy slot is TCP only.** `[proxy][udp] slot=proxy:192.0.2.10:1081 tcp only, no udp: <cause> (the proxy is checked again in 10s)` prints when a failed check or a dropped association opens the circuit, with the cause and when the slot asks again. The cause is a SOCKS5 reply, one of the slot's own reasons or a failure class such as `check failed`. A raw dial error is never printed, because it can quote the proxy address. A slot whose proxy has a recent failed check, kept by the running process, serves TCP while it waits for a new UDP result. The diagnostics record `proxy_udp_tcp_only` follows it. A slot without such a verdict carries flows optimistically until its first check answers, up to a small cap of unproven flows, and closes every association of the slot when the circuit opens. There is no permanent refusal: a refusal that names the command is asked again after about 30 minutes, doubling to three hours.
- **Proxy drain on removal.** A removed proxy that still has clients logs `[proxy] draining <addr> (N active clients)`, keeps serving those clients, and logs `[proxy] drain complete: <addr>` when the last client leaves before it is cancelled. There is no drain deadline. A removed proxy with no clients is cancelled at once with no drain line.
- **Reload outcome.** The summary line gained a `skipped` count: `✅ [proxy] reload complete: added 2, removed 0, rotated 0, unchanged 480, lost 0, skipped 3`. A reload that cannot trust its input aborts instead: `[proxy] reload failed: reload aborted, running set left as-is: proxy file /home/you/proxies.txt contained no valid proxies (expected one host:port:user:pass per line) (retrying in 2s)`. The same abort covers an unreadable `proxy_url.json` (`read proxy_url.json: ...`) and a proxy file that is briefly empty or mid-write. A failed reload keeps its trigger pending and the wait doubles from 2 seconds up to 5 minutes, resetting when a new trigger is written, so a completed file is picked up on the next retry. Only a second identity at an address already served in this run is permanent: it prints `[proxy] reload refused: <cause> (not retrying until the proxies change)` once and is not retried until the proxies change.
- **Partial file ingest.** `[proxy] warning: /home/you/proxies.txt: loaded 480 proxies, skipped 3 malformed lines`. The per-line message no longer prints the source line: `[proxy] error: proxy 203.0.113.5:1080 (user=present, password=absent) missing credentials`, followed by the required `ip:port:user:pass` format and `skipping`. An unsupported URL-list scheme is reported the same way: `[proxy][url] unsupported scheme "http" (only socks5 is supported); skipping http://203.0.113.5:8080 (user=present, password=present)`.
- **Cached identity refused.** `🔥 [hot-restart] <key>: stored client <id> disagrees with custody client <id>, minting through custody` and `🔥 [hot-restart] <key>: stored JWT client_id "<id>" disagrees with store client_id "<id>", minting fresh`. When the minted credential cannot be written to the store, the slot fails with `failed to persist minted client JWT for <key>` after the existing `⚠️ [jwt-store] failed to persist client JWT` warning, rather than running unrecorded.
- **Aborted handoff.** `❌ [hotswap] Failed to restore control socket after aborted handoff: ...` follows an `Aborting handoff; live provider retained.` line when the parent could not rebind `provider.sock`.
- **Final flush retries.** `⚠️ [hotswap] Final lifetime flush failed; keeping parent alive and retrying: <error>` repeats while the draining parent cannot save its final lifetime counters. `⚠️ [hotswap] Candidate process exited during the final lifetime flush.` marks the new process ending. From then on `⚠️ [hotswap] Nothing answers the control socket; retrying the final lifetime flush for 30s.` starts the 30 second budget, and `⚠️ [hotswap] Another process answers the control socket again; retrying without a limit.` ends it.
- **Final flush gives up.** Past the 30 second budget the parent prints one line to the console, tries to write the same line to `events.log` and exits 1. A hung disk can keep the line out of `events.log`. This restarts a provider where the supervisor watches the old process. Under the installed systemd unit the new process is the main process after the handover, so its exit status decides instead. The line reads: `FATAL: no serving candidate and the final lifetime handoff flush failed for 30s; giving up with <n> billable bytes, <m> moved bytes and <k> client records not saved; exiting non-zero for supervisor restart`. It carries counts only, never a client or proxy identity. When a stuck save holds the counts, the line is `FATAL: no serving candidate and the final lifetime handoff flush did not finish within 30s; giving up, and the unsaved counts cannot be read while the save holds them; exiting non-zero for supervisor restart`. `⚠️ [hotswap] The last writes did not finish within 10s; exiting anyway.` follows when the disk hangs. A process that answers the control socket keeps the retry unbounded instead.
- **Other handoff save lines.** `⚠️ [hotswap] Failed to flush lifetime state before releasing provider_state.db: <error>` means the old process could not save its counters before it gave the store to the new one. The handoff continues. `⚠️ [hotswap] Candidate process exited during the final flush retries!` means the new process ended while the old one was still saving. `⚠️ [hotswap] Slot teardown did not finish within <duration>; the final flush may miss its last traffic` means a slot was slow to stop before an in-place handoff. `❌ [hotswap] Final lifetime flush failed before in-place exec: <error>` means the save failed after teardown, so the process exits 1 for the supervisor to restart. Check the disk if any of these repeat.
- **Gossip startup.** `[gossip] peer=<peer id> network=<network host> role=<member|extender> listen_addrs=N operator_addrs=N started`.
- **Attributable token lines.** Every `[api-token]` line carries `client=<id>` parsed from the bearer, for example `[api-token] client=019f7191… jwt refresh failed. Will retry in 96.17s. err = http request attempts exhausted`. A legacy bearer without the claim prints no tag rather than a fabricated one.
- **Extender head start.** `[startup] extender head start 3.2s: activated v4 and v6, releasing proxies`. The line is printed once when the hold ends. The other endings are `attempt failed`, `no attempt yet` (the 20 second cap), `shutting down`, and `extender role off`, each followed by `releasing proxies`. A skipped hold prints `[startup] extender head start skipped: <reason>` with one of: `no direct slot`, `direct transport off`, `the hotswap candidate must authenticate at once`, `no proxy slots to hold`, `legacy import adopted N identities`, or a message saying the state store took the measured time to open (over 10 seconds). A slow store or a legacy adoption skips the hold on purpose, so the proxies are not delayed by startup work that is already slow.
- **The direct slot uses launch index 0.** When the launch list includes the direct slot, the proxies follow at index 1 and above in configured order. When startup omits the direct slot, the first proxy uses index 0. Compare slot numbers within the same launch configuration.
- **Shutdown timeout.** A shutdown whose workers do not drain within about 35 seconds writes `[provider] shutdown incomplete: goroutine dump follows`, then the goroutine dump, and the process exits 1 after a five-second watchdog. A run in network-sign-in quarantine keeps exit 75. See [Troubleshooting](https://github.com/full-bars/sn/wiki/Troubleshooting) for the restart behaviour.
- **SIGUSR1 goroutine dump.** `kill -USR1 <pid>` writes `==== goroutine dump (SIGUSR1) <time> ====`, the goroutines grouped by identical stack with counts, and `==== end goroutine dump ====` to the miner's standard error. A dump over 1 MiB is cut and ends with `==== end goroutine dump (truncated) ====`. The miner keeps running.
- **Direct connection down.** `❤️ [health] Direct connection is down: <reason>` prints on each health heartbeat while the direct connection is down.
- **Traffic velocity.** `📈 [traffic] velocity: <n>x → rx=<rate> tx=<rate> (was rx=<rate> tx=<rate>)` prints when the rate rises or falls more than three times, at most once in 5 minutes. A fall ends with `traffic dropping`.
- **Private extender.** `🌉 [extender] private mode (<n> shared secret(s) from <source>): public activation and discovery are skipped` prints at startup when secrets are set. The sdk role prints `[extender]provide private mode: public activation and discovery are skipped` when it starts in private mode: it runs no activation loop, joins no gossip node and refuses the gossip and feed services. `🌉 [extender] applied private extender override (<n> address(es) from <source>)` prints when the direct slot uses a private extender. A change to either setting takes effect after a provider restart.
- **Proxy health report.** The counters read `Transitions since process start: recovered <n> | lost <n>`, and the last column is `HOLD UNTIL`. Byte units read `KiB`, `MiB` and `GiB`.
- **Health line.** `❤️ [health][proxies] up=… dead=… degraded=… connecting=… parked=… held=… members=… target=… floor=… dips=… verdict=… scope=…` counts only the proxies the pool runs. A parked proxy is counted under `parked` and not under `degraded`, and the duplicate `down` field is gone. The field meanings are in [Monitoring](https://github.com/full-bars/sn/wiki/Monitoring#reading-the-pool-health-line).
- **Thrash cap recovery.** `[thrashcap] automatic start cap N cleared (recovered)` when the cap clears on recovery, and `[thrashcap] relaxed automatic start cap A -> B` for each stage in between. A failed write of the cap state prints `[thrashcap] warn: could not persist cleared cap state: <error>` or `[thrashcap] warn: could not persist relaxed cap state: <error>`.
- **Proxy cleanup.** `[proxy][cleanup] automatically removed N dead/inactive/degraded proxies (scope=…, degraded_threshold=…)` runs only when `degraded_cleanup_threshold` is set. An unparseable or negative threshold prints `[proxy][cleanup] warning: unparseable or negative degraded_cleanup_threshold "<value>", leaving degraded eviction off`. A pass that cannot take the proxy lock or read `proxy.state` prints a `[proxy][cleanup] warning: ...` line and stops; a failed write of the down clocks prints the same kind of warning.
- **State store and settings.** `[state] store refused: <error>` means the store is newer than this build and was not opened. `[state] store unavailable: <error>` means it could not be opened. `[state] imported <key> but could not remove <path>: <error>` means the value reached the store but the old settings file could not be removed, so that file is still on disk. `[state] could not remove the recovery backup of <path>` means the backup was left behind; `[state] removed the recovery backup of <path> but could not sync its directory` means removal succeeded but its directory sync failed. `[state] settings stage not recorded: <error>` means the settings stage could not be written to the store. `[state] error counts stay on their file: <error>` means the error counters could not move into the store and stay on their file.
- **Import proof store.** `⚠️ [import] proof rejection recorded for slot without prior stored proof: <key> (<reason>)` records a rejection that had no earlier proof to revoke. `⚠️ [import] failed to withdraw stored proof on auth logout for <file>` and `⚠️ [import] could not withdraw a rejected stored proof for <key>` mean a proof that should have been withdrawn is still in the proof store. `⚠️ [import] immediate existing identity re-proof failed for <key>` means the identity was not re-proved right after its stored proof was revoked.
- **Metrics flush.** `[metrics] shutdown error flush failed: <error>` means the persisted error counters were not written at shutdown. `[metrics] counters stay on their file: <error>` means the counters could not move off their file. `[metrics] final counter flush failed, pending counts may be lost: <error>` means the last save at shutdown failed. `[metrics] counter catch-up during reconciliation: <error>` means a periodic read of the counters another process saved failed, and it runs again on the next tick.
- **Identity eviction.** `⚠️ [jwt-store] failed to evict rejected identity for <key>: <error>` means the store refused to delete a rejected identity. The next rejection tries again.
- **Identity self-heal.** `saved login renewal deferred (...), keeping saved identity` and `saved login confirmation deferred (...), keeping saved identity` mean the miner kept the saved login and retries with backoff up to 10 minutes. `new client requests paused for <duration> after a platform refusal` means a refusal hold is active for every slot. `[identity] <key>: registered a new client identity` means a stored replacement succeeded. `[identity] <key>: the platform rejected this client identity; the slot waits for its turn to register a new one` means the slot is parked for a paced replacement. The metric `urnet_identity_recovery_total` counts events by `event` (`confirmed`, `deferred`, `attempted`, `replaced` and `rejected`).
- **Hotswap carrier release.** `⚡ [hotswap] released the extender carrier ports for the successor` is printed when a handoff gives the extender's listen ports to the new process.
- **Client limit refused.** A diagnostics line with `"domain":"authentication","event":"client_limit_refused"` means the network refused a new provider client because its client limit is reached. Its `guidance` field carries the server's sentence when the server sent one. Remove an unused device or disconnect a client, then start the provider again.
- **Client allocation unresolved.** `"event":"client_allocation_unresolved"` means an earlier request for a client never got an answer, so the provider will not create a second one. Check the network's client list. Delete the `.registration.allocation` file beside the credential only when no client exists.
- **Registration backoff.** `"event":"retry_wait"` carries the wait before the next try in `retry_ms`. The wait starts between half a second and one second and doubles up to five minutes. A longer `Retry-After` from the server raises it, up to one hour.
- **UDP state records.** `"domain":"proxy","event":"proxy_udp_enabled"` and `"event":"proxy_udp_tcp_only"` follow the two `[proxy][udp]` slot lines above.
- **Replacement progress.** `[identity] replacing rejected identities: <n> rejected, <n> replaced, <n> remaining` prints once a minute while a client identity is being replaced, and when the count changes. It adds `, about <time> left` when a replacement can run. It says `paused because identity-self-heal is off` or `paused until a new sign-in (run the auth command)` when one cannot.
- **Plain notes on known errors.** The first time a known error shows, a note in parentheses is added after its line. No line is removed or reworded. The notes cover a peer that hung up during setup, a dial paused after repeated failures, a peer blocked by the node filter, a certificate that did not match its listing, and a slot that already has its own identity.
- **Notes summary.** `[notes] known errors since the last total: 3x hung up during setup, 2x blocked by our filter` prints every 10 minutes. It counts each known error since the last summary. It prints nothing when no known error appeared.
- **Quiet level on.** `⚙️ [control] log level quiet: per-request and per-contract lines are hidden. Errors and state changes stay. [health][backend] sums up every <interval>.` prints when `quiet` is set live or at start.
- **DNS backup setting unreadable.** `⚠️ [control] dns_backup setting could not be read: <error>; in force: <on|off>` means the stored value could not be read. The provider uses the value shown.
- **Top 200 fleet binding.** Each line starts with `provider <n>`, the provider number. Examples: `signed its Top 200 fleet binding, generation <n>`, `sent its saved Top 200 fleet binding again, generation <n>`, and `signs no Top 200 fleet binding (<code>): <message>`. A refusal adds `The reset is: provider fleet reset` when that reset applies. The line prints once per change, not on every check.
- **Run ended without a stop request.** A line with `stopped without a stop request; exiting 1 so the service restarts it` goes to stderr. The log also gets `SHUTDOWN: the run ended without a stop request; exiting 1`. A requested stop still exits 0.
- **Release signature.** `release signature verified` prints from `urnet-tools update` when the signature of the release was checked. See [RELEASE_SIGNATURES.md](https://github.com/full-bars/sn/blob/main/docs/RELEASE_SIGNATURES.md).
- **Retention log.** The provider has a `proxy_retention.log` writer, but this release writes no rows to it. The pinned connect does not yet send the retention events. `proxy_health.log` keeps only health transitions.

## Quiet log level and `[health][backend]`

The default log level is `normal`. `urnet-tools set log-level quiet` hides the lines that fill most of a large log, and the change is live. `urnet-tools set log-level normal` brings them back. `URNETWORK_LOG_LEVEL` sets the startup default, and a saved setting wins over the variable.

We do not recommend `quiet` while you are troubleshooting. It hides lines that can help find the problem. Run `urnet-tools set log-level normal` first.

| Hidden line | Where you find the same facts in quiet mode |
| :--- | :--- |
| `[net][s]select: <dialer> dur=<ms>` (a request that worked) | `[health][backend]` summary every 5 minutes: proxies that talk to the backend, requests `ok` and `errors`. A `[health][backend]` warning when a proxy has no good request. |
| `[contract] acquired` | Summary `contracts opened=N (bytes)`. |
| `[contract] closed` | Summary `closed=N acked=bytes`. |
| `contract set <id>` | Summary `opened=N`. |
| `pool[...] tag=N ...` | No replacement: the lines are V(1) and absent by default anyway. |

Errors, warnings and state changes are never hidden.

```
❤️ [health][backend] last 5m: 1990 of 2007 proxies talk to the backend normally, 3 failing, 12 idle (no requests, not a failure), 2 transport down, 0 starting, 0 held, 0 with few errors; requests ok=5120 errors=14; contracts opened=1200 (1.20 GB) closed=1180 acked=310.00 MB denied=4; traffic rx=2.10 GB tx=1.90 GB; failing: proxy[5] (203.0.113.10:1080) for 12m: HTTP 401 Unauthorized
⚠️ [health][backend] 40 proxies have no good backend request (causes: 40x Timeout): proxy[1] (...) for 5m: ...; and 35 more
✅ [health][backend] 40 reach the backend again: proxy[1] (...); and 35 more
```

A slot is failing when it has 3 errors with no success between them and the first is 5 minutes old or more. An idle slot that makes no request is never failing. A request with no answer, an HTTP 401, 403, 429 or 5xx counts as an error.

The summary is written at the `quiet` level only. The failing and recovery lines show at both levels. At `quiet` a line is written as soon as a check sees the change, up to one line of each kind every 30 seconds. At `normal` the lines are coalesced to at most one warning and one recovery line every 5 minutes: the warning names the slots that are still failing, with the full age of the failure, and a slot that fails and recovers between two lines is not named. `[health][backend]` lines also go to the important log.

## Command output

These lines come from commands you run. They are not in the provider log.

- **A claim that is not open yet.** `provider claim` prints `claim for epoch <n> is not open yet.`, then `The epoch finalizes at block <block>, about 2 days after it ends.` and `That is about <date> UTC. About <duration> from now.`, before the platform's refusal. Run it again after that date. The date is an estimate at 12 seconds a block. With `--epoch`, or when no RPC endpoint answers, only the finalize sentence prints.
- **No finished epoch.** `No epoch has finished yet, so there is nothing to claim.`
- **`sn-status` claim date and coldkey.** `provider sn-status` prints `Claimable From: about <date> UTC` for the current epoch's payout. `urnet-tools sn-status` does not print that line. `Coldkey source:` says where the coldkey came from: `<scope> consent, <epochs>, in effect for epoch <n>` (or `not in effect`), `previous epoch claim, epoch <n>`, or `login-proof, not paid`. A login-proof wallet is not paid, so sign the consent with `provider wallet sign`.
- **`head-status` reports the seat, commitment and binding.** `Head tier: no` covers a binding for another manifest generation or another seat, even when its window starts later. If `Next:` names a newer binding, get the current manifest and rerun the command. If it names a seat mismatch, publish a manifest with a higher generation and bind again.
- **`head-status` reports errors on stderr.** With `--json`, it also writes an error object to stdout. If an endpoint variable `holds no usable endpoint`, set it to a comma-separated list or unset it to use the public list. A value containing only spaces also triggers this error. If the command says `head-status could not read the chain`, read the error for the endpoint or runtime failure.
- **Rejected overrides in `urnet-tools status`.** `⚠ <n> queued override(s) rejected at startup; see <path>` lists the changes the provider refused. Read the reason, then send the change again with a valid value.
- **Package-managed install.** `provider update` prints `Not updated here: the package manager that installed this miner updates it.` and the command to run. The automatic update prints `automatic update: skipped, its package manager updates this miner (<command>)`.

## Extender lines

- **Budget opens again.** `[extender] the activation budget allows a post now, enabling the extender role` means the session can try activation again after the budget hold.
- **State fallback.** `[state] settings stay on their files, the store is not open: <error>` means settings remain on their existing files because the store could not open. Check the error and state directory.
- **Proof revoked.** `⚠️ [import] stored proof for <slot> was revoked; re-proving existing identity immediately` means the miner is checking the existing identity again.

The extender role has its own small vocabulary, and the difference between "bound a port" and "accepted by the network" is the whole of it.

- `[extender] bound transport=tcp port=443 carrier=tcp`, `[extender] bound transport=udp port=443 carrier=quic` and `[extender] bound transport=udp port=4053 carrier=dns` are printed by the carrier layer as each one binds. They report a socket inside this process. They do not report that the port is reachable from outside, and they do not report that the network accepted the host.
- `[extender] bind failed transport=<tcp or udp> port=<port> carrier=<carrier> error=<reason>` means that one carrier did not bind. A failed UDP carrier costs only that carrier; a failed TCP carrier leaves the role off for this process while the provider keeps providing.
- `[extender] activate v4 refused carriers=<list> api=<address> ... retry_after=<duration> error=<reason>` is the network's answer; the same line with `v6` is the answer for IPv6. The text after `error=` is the network's own wording for the test that failed, so read it as the diagnosis rather than as a local error. The usual cause is that the network could not reach TCP 443 on the public address.
- `[extender] activate v4 failed carriers=<list> api=<address> ... attempts=<n> error=<cause>` is an activation post that failed; `v6` is the same line for IPv6. The `error=` field lists the cause each attempt kept, for example a dial, TLS, QUIC or DNS error, or a deadline.
- `[extender]activate hello err = <error>` reports a failure of the periodic hello check.
- `🌉⚠️ [extender] corrupt tally <path>: <error>` means the saved byte tally `extender_bytes_tally.json` could not be parsed. The miner moves the file aside to `<path>.corrupt` and starts a new tally. `could not preserve corrupt tally <path>: <error>` means the move failed, so the damaged file stays in place.
- `🌉⚠️ [extender] could not save the byte tally to <path>: <error>` means the lifetime byte tally was not written. The totals stay in memory and the next save tries again.
- `[extender] activation refused; next attempt in <duration>` is the hold that a refusal earns: ten minutes, doubling on each further refusal up to one hour. During the hold the provider still provides; it does not listen or try to activate.
- `[extender] activation failed without a refusal (v4 activated=%t, v6 activated=%t); the next attempt is not held` is a failure that never reached the network, such as a dns failure, a dial timeout or a reset. It is deliberately not treated as a refusal and earns no hold, so a flaky path does not spend the account's activation budget.
- `[extender] activation held: <n> of <m> posts in the last hour, next in <duration>` is the rate limit rather than a refusal: the account may post a bounded number of activations per hour, and this attempt was held before it was sent.
- `[extender] activation failed on <family>; the leftover post funds one retry` says the previous attempt left one post unused, so one more try follows without waiting for the hourly window.
- `[extender] extender role off: <reason>` means the role did not start in this process at all. The reason names which precondition failed: an unavailable activation budget, an unavailable refusal barrier, or a hotswap candidate that took the provider state. A role that never started prints no `bound` carrier line either, so look for this line first when the carrier lines are missing entirely.
- `[extender] refuse stage=<stage> carrier=<carrier> <details> (rate-limited)` is printed at most once a minute per refusal stage when the extender refuses an inbound request, naming the carrier (`tcp-443`, `udp-443`, `udp-4053`, `udp-53`) and the stage (`admission source`, `admission subnet`, `protocol`, `auth`, `version`, `country`, `service`, `destination`, `destination authorization`, `destination dial`).
- `[extender] stats 1m: <carrier> served=<n> refused=<n> (<stage>=<n>, ...) | ...` is printed once a minute when any carrier served or refused a request in that minute.
- The machine-readable form is the diagnostics event: `{"schema":"urnetwork-provider-diagnostics-v1","domain":"extender","event":"observed",...}` carrying `activated_v4`, `activated_v6`, `activation_refused` and `revoked`. It is the only place that records an acceptance as a value rather than as the absence of a refusal.

## Fleet command output

`provider fleet` writes its documents to stdout and its hints to stderr, so a document can be redirected on its own.

- **`fleet init` stdout is the manifest alone.** `provider fleet init ... > fleet.json` saves a file that every `--manifest` command accepts. The two facts about the manifest go to stderr: `commitment_sha256: 0x<64 hex>` and `members: <n>`.
- **`fleet status` counts line.** The last line states the settlement epoch the binding counts from, in one of five forms. The line carries two leading spaces, which each example below shows:
  - `  counts_from_epoch: none, the client has no binding`
  - `  counts_from_epoch: <epoch>`
  - `  counts_from_epoch: <epoch>, it did not land in the epoch 8 late-binding window (blocks 9600028 to 9615060)`
  - `  counts_from_epoch: <first epoch>, only if the client has no other binding in force for epoch 8 (it landed in block <block>, inside the epoch 8 late-binding window, blocks 9600028 to 9615060)`
  - `  counts_from_epoch: <epoch>, or 8 if it landed in blocks 9600028 to 9615060 (the epoch 8 late-binding window) and only if the client has no other binding in force for epoch 8; its FleetBound event was not read: <error>`
  The fourth form is the late-binding answer: the binding landed inside the window, so epoch 8 counts only while no other binding was in force for that epoch. The window has closed.
- **A refusal starts with the mark.** Every `provider fleet` refusal prints `✗ <message>` to stderr and exits 1, whatever stderr is. A refusal that joins several causes can print more lines after the first. A terminal shows the mark in red. Before this release a refusal from a script or a remote shell arrived as a Go panic with a stack trace and exit 2.

## Fleet storage

`provider fleet storage request`, `plan` and `apply` prepare the local journals a mainnet fleet write needs. They read no seed, open no network, and write nothing outside the state directory. Each step writes one JSON document to stdout and a hint block to stderr.

The JSON from `request` and from `plan` is a reference to the file that step wrote, on one line:

```json
{"path":"/home/you/.urnetwork/fleet-custody/preparation-request.json","sha256":"sha256:<64 hex>"}
```

The JSON from `apply` is the result, on one line:

```json
{"schema":"urnetwork-fleet-storage-result-v1","plan":{"path":"<path>","sha256":"sha256:<64 hex>"},"declaration":{"path":"<path>","sha256":"sha256:<64 hex>"},"roots":["<recovery root>","<native root>"]}
```

The hint blocks name the next command with its exact path and digest:

```text
Wrote a request for <recovery root> and <native root>. Read it, then:
  provider fleet storage plan --request=<request path> --request-sha256=<digest>

Planned without changing the journal directories. Read <custody directory>, then:
  provider fleet storage apply --plan=<plan path> --plan-sha256=<digest>

Prepared. On every fleet register, publish, bind and revoke, pass:
  --durable-volumes=<declaration path> --durable-volumes-sha256=<digest>
and keep URNETWORK_STATE_DIR=<state directory>. Keep everything in <custody directory>, and never restore these directories from a backup.
```

A path prints unquoted when it holds only letters, digits and `_ . / ~ -`, and single quoted otherwise, so a pasted hint runs as printed.

### What a fleet storage refusal means

Every refusal starts with `✗ <message>` on stderr and exits 1. A refusal that joins several causes can add lines after the first. The message names the file or fact to fix.

The input-check messages in the last two groups come from the shared check that `plan` and `apply` both run. When `plan` emits one, it appends its own recovery sentence: `. Apply the plan the request produced or, before any apply has run, remove <custody directory> and start over`. The examples show the message before that sentence.

**The request states something only you can state:**

- `fleet storage request needs both --former-writers-stopped and --no-previous-owner-state: only you can state them` means one of the two flags is missing. Both are required, and no local check can stand in for them.
- `--evidence must say what you checked, in at most 8192 bytes` means `--evidence` is missing, empty, or over 8 KiB.
- `--mount_path "<value>" must be the absolute mount point` means the value is relative, or holds `.` or `..`.
- `the state directory <directory> is not below --mount_path <mount point>. Run this with URNETWORK_STATE_DIR set to its physical path below that mount, and use the same value on every fleet write. On macOS the data volume is /System/Volumes/Data, so that is /System/Volumes/Data<state directory>` means the two values describe different filesystems. On macOS set the state directory to its path under the data volume.
- `the state directory <directory> must already exist as a real directory: mkdir -m 700 it, or set URNETWORK_STATE_DIR` means the directory is absent, or a link, or not a directory.
- `<directory> must be a private directory: chmod 700, or use another URNETWORK_STATE_DIR` means its mode is not 0700. The command never changes a mode.
- `<directory> already holds files, so it can't be prepared as new. A mainnet journal must continue where it is, and testnet records can stay: for those, use another URNETWORK_STATE_DIR` means one of the two journal directories is in use. A journal that holds history can only continue in place, so prepare a new state directory of your own or point at the one holding it.
- `a request already exists. To use it: provider fleet storage plan --request=<path> --request-sha256=<digest>. To start over, before any apply has run, remove <custody directory>` means step 1 already ran here. Use the request it wrote, or remove `fleet-custody` and start again.
- `<path> already exists with other contents` means a published name holds different bytes. Nothing is replaced, so remove the whole custody directory before any apply and start again.
- `fleet storage report was not fully delivered: <error>` means stdout could not take the whole document, as when it was closed early. Run the same command again to recover the result. `request` answers with the retained request path and digest, `plan` prints the same reference it retained, and `apply` rebuilds its result from the same plan. None of the three steps keeps a copy of its own stdout.

**A pinned input is checked, and both journals are checked before either is prepared:**

- `<path> is not a regular file`, `<path> is larger than 1048576 bytes`, `<path>: give the absolute path`, `<path>: bytes differ from the accepted sha256: digest`, `<path> is not a <schema> file`, `<path> has trailing input` all mean the file named on the command line is not the one the previous step printed. Pass the path and digest exactly as printed.
- `this prepares <request root>, but fleet writes here open <root>: use the URNETWORK_STATE_DIR the request was made with` means a different state directory is in force. Set `URNETWORK_STATE_DIR` to the value used for the request and keep it on every fleet write.
- `<root> holds only a <kind> journal, as its one owner` means the request names another journal format for that directory. Use the request this state directory produced.
- `the request for <root> names <path>, where the request command writes <path>: use the request it wrote` means the request names a custody path outside the fixed set. A request that names the combined declaration or the other journal's file would plan cleanly and then fail after the first journal was prepared, so it is refused up front.
- `<root> reserves <bytes> bytes and <inodes> inodes, below the fleet floors of 134217728 bytes and 16384 inodes` means the request asks for less room than a mainnet write admits. A zero reserve is refused by the same check. Use the request this command wrote, which carries the floors.
- `former-writer fence for <root>: <path> is <n> bytes and the member apply reads at most 65536 of them, so that apply would refuse this fence after the other root is enrolled. The request command writes that fence` means the fence file grew past the library's 64 KiB read bound. Restore the fence the request wrote.
- `former-writer fence for <root>: <path> must name this root and purpose, record that the former writers stopped, record no previous owner state and carry what was checked. The request command writes that fence` means the fence no longer matches the directory it fences, or lost its statement or evidence. Restore it from the request.
- `<path> is not a fresh preparation plan`, `<path> was planned from another request`, `<path> does not carry the accepted request`, `<path> does not carry a complete plan identity`, `<path> plans <n> owners, and the request names <n>`, `<path> plans an owner scope the request does not name`, `<path> source paths are duplicated: <path> is named twice` all mean the plan is not the one the request produced. Run `plan` again with the request the command printed.
- `<path> does not record <directory> as its root`, `<directory> does not record <path>, where <path> is written`, `<path> must name exactly its one prepared root`, `<path> names another filesystem than <path>` all mean a plan or a member declaration belongs to a different root or filesystem. Prepare both journals in one state directory on one filesystem.
- `the plan for <root> is <n> bytes with its trailing newline, and its request admits <n>` means the plan outgrew the bound its request set. Nothing was retained for that journal, so run `plan` again.
- `fleet storage plan for <root>: <error>`, `fleet storage apply for <root>: <error>`, `fleet storage for <root>: <error>` and `the declaration does not admit <root>: <error>` carry the shared planner's own refusal for that one journal. Read the cause it appends.

**A directory changed since it was planned:**

- `<path> is not empty and <control journal> records no progress from this plan, so this plan can't prepare it as new: a fresh journal directory holds only what a member apply of this plan writes into it` means a file appeared in a journal directory after the plan was made. Remove the file. A directory that holds a journal cannot be prepared as new at all.
- `<path> already exists and <control journal> records no progress from this plan, so this plan can't prepare <root> as new: a member apply writes that file only after it enrolls` means a marker, a lease or a per-journal declaration appeared at its fixed name after the plan. Remove it.
- `<path> changed since it was planned, so this plan can't be applied to it. If only its mode changed, chmod 700 it. Before any apply has run, you can also remove <custody directory> and start over` means a directory's identity differs from the one the plan recorded, which happens when it was replaced. If the mode is the only difference, `chmod 700` restores it.
- `<path> changed since it was planned, so this plan can't be applied to it` and `<path> can't be opened as a directory: <error>` say the same for a directory inside a journal. A replaced directory cannot be put back, so prepare a new state directory.
- `the control journal for <root>: <error>` means the plan's progress record could not be read. It is the file a resume continues from, so report it rather than removing it.
- `<path> was planned and can't be observed now: <error>` means a planned directory is gone. Start again in a new state directory.
- `<path> already exists, and <request root> holds no declaration from this plan's apply: a combined declaration is only written after both roots are prepared, and no apply has run yet. Remove <path> and run the same command again` means a file sits at the combined declaration path with nothing behind it. No apply has run, so remove only that file and repeat the command.
- `<path> already exists, and <request root> holds no declaration from this plan's apply: a combined declaration is only written after both roots are prepared. An apply has already run, so don't start over. If you didn't remove a file from <custody directory>, remove only <path> and run the same command again` means the same, after an apply has started. Do not remove the journals.
- `<path> names no request` means the plan file is not a plan this command produced. Pass the plan path and digest exactly as `plan` printed them.
- `fleet storage preparation requires the qualified Linux or macOS physical-custody profile` means this build runs on another platform. Run the steps on Linux or macOS.

The same messages, with the steps that avoid them, are on [Fleet Storage](https://github.com/full-bars/sn/wiki/Fleet-Storage).

## Exit codes

All nonzero exit codes write `FATAL [exit N]: ...` to stderr and the shm log.

| Code | Meaning |
|------|---------|
| 0 | Clean shutdown |
| 1 | Generic failure. Also a startup refusal, no slot authenticated, a shutdown drain timeout, or a CLI error |
| 2 | Hot-swap child pre-flight failure, CLI usage error, or a panic |
| 3 | The device needs setup (sign in or register). The Windows service and the shipped unit's `RestartPreventExitStatus=3` stop restarting on it |
| 10-17 | Auth failures: no home (10), login request failed (11), credentials rejected (12), account verification required (13), auth code request failed (14), auth code rejected or reused (15), state dir creation failed (16), JWT write failed (17) |
| 20 | Proxy file could not be read |
| 21 | Proxy file contained no valid entries |
| 40 | Ramlog file not found (is `URNETWORK_RAMLOGS=1` set?) |
| 50-56 | Proxy refresh failures: state file missing, provider not running, warmup threshold, proxy lock, source read, trigger path, trigger write |
| 60-62 | Proxy remove-dead failures: provider not running, dead-confirmation threshold, source update |
| 70-74, 76, 83 | One-shot proxy subcommands, per command: add-source (70 no URL, 71 lock, 72 read, 73 write), trim (70 state, 71 trim cap clear, 72 trim cap write), direct (72 toggle), remove-source (74 write, 76 read, 83 lock) |
| 75 | Planned restart or rejected network sign-in, provider runtime only. systemd, the container start script and `provide --all-operators` read it |
| 77 | `proxy clear` could not clear the proxy stores |
| 78 | JWT expired or invalid; startup scripts intercept this code to re-authenticate |
| 79 | Authentication stopped after 30 failed logins over at least 2 hours; fix the credentials and restart. The shipped units set `RestartPreventExitStatus=79`, so systemd does not restart it |
| 80-82 | Proxy paste failures: input file, temp file, executable path |

## Following RAM logs

`urnet-tools logs` follows a host RAM log across a trim. The Docker log follower can still replay retained lines after a trim; repeated lines are not necessarily new events.

## Log files

- Standard output: the provider logs to stdout and systemd journal (or Docker logs).
- Shm log: `/dev/shm/urnetwork.log` when `URNETWORK_RAMLOGS=1` is set. Read it with `urnet-tools logs`.
- Important events mirror to `/dev/shm/urnetwork-important.log` when ramlogs are enabled.
- The important buffer lives in the state directory on disk, or in `/dev/shm/urnetwork-important.log` when the provider has no state directory. A handoff or a rotation can replace or remove the file while the old process still writes to it. The provider follows the active path and prints `[ramlogs] log file at <path> was replaced or removed; reopened`, at most once every five minutes. It refuses a replacement that is a symlink, is not a regular file, belongs to another user or has permissions beyond `0600`. When it cannot reopen or trim a log file, it prints `[ramlogs] warning: cannot maintain <path>: <error>`, repeated at most every five minutes, and leaves the file as it is.

## Proxy capability scan

`[proxy][scan] started: N proxies, M workers` marks the start of a manual capability refresh. The completion line reports its reason, checked count and duration. Reasons include complete, deadline, deferred, partial, cancelled and panic. A deferred scan means resource pressure kept it paused through its wait window. A recovered-from-panic line identifies a check, pause or scan panic that the worker contained.

## Client limit totals


The important log also counts these closes, once a minute when there are any: `[client-limit] platform closes: last_minute=<n> process_total=<n>`. `events.log` has the same line.
