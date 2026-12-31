# Durable provider client registration

`provider provide` and `provider auth-provide` retain an immutable versioned
client operation before sending it to `/network/register-client-v1`. If the
server commits and its reply is lost, restart replays the original request and
server identity. It cannot fall back to `/network/auth-client`, rotate a key or
invent a validator identity to get past an error.

This is local provider client custody. It does not prove miner admission,
processed client-key registration, validator membership, native finality,
contract authority, account funding or an actual fee. API authentication still
comes from the configured server and its network principal.

## Operator decisions

- A signed-in device with no provider registration history registers without a
  flag on bare `provide` or noninteractive `start`. A request already recorded
  on disk is recovered using the same operation; it does not authorize another
  automatic identity. Complete loss of local history cannot be distinguished
  from a new device. `--allow-client-registration` also permits explicit new
  client creation. It does not replace a client saved by 3.23-fix: a new slot
  with one registers only after the platform answers that the client does not
  exist. It keeps one job the
  name does not describe: replacing a `.provider.key` that exists but cannot be
  used (the all-zero seed older installs carry, or a wrong-length key) with a
  fresh seed, keeping the old file as a timestamped backup. A missing key over
  retained provider history is refused with or without the flag. Creation never
  clears an operation, first-send anchor, existing-client marker, rejection or
  key-identity mismatch: an identity the server has revoked stays refused,
  because minting there would replace a client the server bound to this
  provider key.
- An ordinary restart with retained key/marker and operation or credential
  needs no creation flag. A persisted request can resume without the flag even
  if it has not received its first reply.
- An older installation with an unmarked `.provider.key` and legacy client
  JWTs requires the separate `--adopt-legacy-provider-key` first-upgrade
  assertion. The operator must have recovered and identified the original seed.
  JWT claims cannot establish its historical link to that key. This option is
  mutually exclusive with new-client permission, allocates no client itself,
  and does not authorize a replacement client: first-upgrade adoption permits
  only existing-client refresh. Automatic legacy-import fallback also does not
  authorize a replacement when a saved identity cannot be used. Publishing a
  missing marker accepts only legacy JWT names and legacy certificate/extender
  side files. In that missing-marker case, any retained versioned operation,
  lock, first-send/existing marker, rejection or unknown provider history makes
  this a recovery case instead of an automatic upgrade.
- v33 used any nonempty raw seed as the provider client key
  (`readProviderClientKeySeed` plus the caller's `0 < len(seed)` check), so a
  retained 32-byte seed is a usable key even when it is the all-zero seed: the
  server already holds the public key it derives, the automatic legacy import
  proves that saved identity, and the key gate opens on the derived marker. The
  run does not refuse it. It is not silent either: the all-zero seed is a
  publicly known key, so anyone can sign as this provider's client identity.
  The run writes a `WARNING` to stderr (the stream that also carries startup
  refusals, because a redirected diagnostic sink can be refused) and the
  operator must rotate deliberately *after* the migration has preserved the
  existing identities: `--allow-client-registration` over a zero or
  wrong-length retained key mints a fresh seed and preserves the replaced file
  as `.provider.key-<UTC timestamp>.bak` before republishing the new marker.
  Only explicit creation rotates; a usable nonzero retained seed is never
  replaced. Without the flag, a wrong length stays malformed and is refused.
- Missing or unsafe key material, a key/marker mismatch, or a missing key marker
  with retained versioned history requires custody recovery. Neither flag
  repairs it. A bare existing seed with no provider history may finish the
  seed-before-marker crash window using those exact bytes.

Keep the key, identity marker, per-slot credentials and all registration side
files together in a private backup. Complete deletion of all local history is
indistinguishable from a fresh directory. Losing every trace for one proxy slot
is likewise indistinguishable locally from a genuinely new slot. Explicit
creation is an operator assertion about new work, not proof that no earlier
allocation exists. Never use it as an automatic lost-key recovery policy.

## Scope and ordering

The canonical scope has `client_role=provider-v1`, the exact endpoint returned
by the SDK, the Ed25519 public key derived from the retained 32-byte seed, and
`client_slot=direct` or `proxy-sha256:` plus the full SHA256 of the effective
proxy `Network + NUL + Address`. The SDK trims a trailing slash and validates
the endpoint; it does not normalize host case or default ports. Credentials,
proxy iteration order, executable version, paths and serving policy do not
select identity. The registration description is the fixed string `provider`.
All chain, deployment, netuid, validator and operator fields are empty/zero.
Historical validator scope encodings omit the additive role/slot fields and
retain their original bytes.

The key owner locks `.provider.key.registration.lock` across all provider
workers. A hot swap parent releases that lock when it sends TAKEOVER, so the candidate
can take it, and takes it back if the handoff aborts. It publishes and fsyncs `.provider.key`, then `.provider.key.identity`,
before any API allocation. An explicit rotation (explicit creation over a zero
or wrong-length retained key) publishes the timestamped backup of the replaced
file first, then the fresh key and its marker. Each independent slot retains its
existing JWT filename, plus `.registration`, `.registration.started`, and when
adopting an existing token, `.registration.existing`. The existing 8-byte proxy
filename suffix is only a path: the full scope digest is authoritative for local
replay. Duplicate effective slots and duplicate credential paths are refused
before workers start. A changed scope at an existing path is refused.

The versioned loader fsyncs the original request and independent first-send
anchor before POST. It validates the response against that request and original
principal, retains the exact client/device binding, then installs the token.
The server's qualified versioned protocol serializes allocation and enforces
per-network operation/scope uniqueness. Legacy allocations do not have that
server registration row; a lost legacy reply cannot be reconstructed here.
The one automatic legacy mint (the client-limit fallback below) therefore
publishes `<credential>.registration.allocation` before its request. A completed
refusal, or a completed mint that installs its custody, removes it. Any other
outcome leaves it, and every later start refuses to create a client for the slot
(`client_allocation_unresolved`) instead of minting a second one, including a
replay of an operation that never bound a client. The operator checks the
network's client list for a client this provider key registered and deletes the
marker only when none exists.
A start with hot restart off is the exception: it asks for a new client by
design, so it neither reads nor writes this marker.

The shared key owner remains held until every device and API callback joins.
Registration stores are opened relative to that owner's directory descriptor;
bootstrap/rejection reads and refresh/logout credential writes use the same
physical custody. Renaming or replacing the state directory stops new work
before it can select replacement files. A completed response cannot write into
a substituted directory. Provider revocation retains a sticky `blocked` marker;
fresh network login does not erase this recovery requirement.
Device setup receives the retained seed and must return the same seed. Its
best-effort certificate/extender writes cannot overwrite the critical client
key. File ownership, private modes, no-follow opens, link refusal and directory
identity checks come from the durable registration store. The supported store
implementation is Linux/Darwin; unsupported platforms fail closed. These checks
do not claim protection from a malicious local owner or complete filesystem
rollback. A directory census is bounded at 4096 entries/members.

Each API attempt has a 300-second ceiling. Only an entirely typed transient
availability cause tree can retry, at one-second intervals under the service
context, with the same retained operation. Completed refusals, unsupported
routes, malformed replies, changed identity and local custody errors stop that
worker. Cancellation retains the error and joins its owners. The CLI keeps the
prior daemon-completion exit policy for a run that served; a run that stopped at
startup admission before any provider served exits with
`providerStartupRefusedExitCode` (1) so a supervisor restarts rather than
reading a refused startup as a clean completion.
Admission failures offer a closed `startup_recovery_required` message with flag
and custody guidance before the existing bounded diagnostic drain. A refusal for
the network's client allowance is not a custody fault: it reports
`client_limit_refused` with the server's own sentence and says the custody is
intact. A provider install declares provide intent, which the server exempts
from that allowance, so when the durable versioned registration is refused with
`client_limit` creation falls back once to the legacy provide-intent mint; the
refused versioned request bound nothing, so the durable operation cannot leave a
second client behind. An
unknown answer to that mint reports `client_allocation_unresolved` with the
marker's recovery, and no later start mints for the slot until the operator
clears it. Both refusal codes are required records: when the diagnostic
destination itself was refused (a stdout redirected to a regular
file cannot promise a bounded write), they, the custody recovery message and the
automatic legacy import's decisions are still written to stderr. Unavailable
output remains best effort and never holds authentication or shutdown.
Live refresh checks stable principal, roles and client/device identity before
persisting. SDK integrity notices cancel only their still-current credential
generation, including protection against stale equal-byte replacement logins.

## Network sign-in renewal

The network JWT in the state directory's `jwt` (written by `provider auth`, or
by the hotkey sign-in of `provide --all-operators --auto-register`) expires 30
days after its sign-in. Providers run on their own client JWTs, which refresh
themselves; the network JWT is read again only to register a client (a new
slot, an interrupted registration) and by the supervisor's hourly hotkey wallet
upkeep. So every `provide` process renews its state directory's network JWT
(`miner/network_token_renewal.go`):

- **When:** at the token's point between 40% and 50% of its lifetime, measured
  from its `iat`, so the scheduled point is never later than its half-life: the
  schedule of the SDK's token refreshes. A token without a usable `iat` is
  renewed at once, because a point measured from the read time would move later
  with every restart. The point is a hash of the token's id (`jti`), else of its
  signature, else of its whole text (an unsigned token without an id, or text
  that is not a JWT), so points are uniform across tokens: every renewal answers
  a token with its own point, providers that renewed together (after an outage
  or a fleet restart) spread out instead of renewing in lockstep, and a
  restarted process takes the same point for the same token. A token read past
  its point is renewed at once, including one whose point passed while its
  process was not running. Within one process, a renewal is never sooner than 5
  minutes after the previous one; the floor is not written to the state
  directory, so a process restarted right after a renewal that answered a token
  already past its point (a clock far ahead of the server's) can renew it once
  more at once. A token without an expiration, or an expired one, is renewed at
  once while the server still accepts it. The floor and a failure's backoff can
  hold an attempt past the half-life; a 30-day token has room for both.
- **How:** `POST /auth/network-refresh` with the network JWT, over the first
  provider's transport (direct, or the first proxy). The renewal must name the
  same network, user, roles and principal, and no client.
- **Write:** `clientauth.RenewNetworkToken`, under the token's registration owner
  lock (`jwt.registration.lock`, the lock a measurement registration takes to
  borrow it), and only while the file still holds the token it renewed. A
  sign-in that replaced the file first wins. The file must be a regular file
  with owner-only permissions and one link, in a directory without symlinked
  components.
- **Failures:** a transient failure retries after 10 s plus jitter doubling to
  15 minutes; another 4xx (a server without the route answers 404) retries after
  a day; a held owner lock retries only the write. A renewal that answers a
  token itself due at once is spaced from 5 minutes, doubling to 7 days.
- **Stops**, until a new sign-in replaces the file: a 401 (`network_sign_in_rejected`),
  a refusal or an answer of another identity, an API key, or a file the custody
  refuses (`network_sign_in_renewal_stopped`). Both diagnostics name the command
  that signs in again. A provider slot whose registration gets a 401 reports
  `network_sign_in_rejected` instead of `startup_recovery_required`.
- **Quarantine** (only an operator child of `provide --all-operators --auto-register`,
  which passes the internal `--quarantine-rejected-sign-in`): a 401 from the renewal
  call itself sets the token aside instead (`clientauth.QuarantineNetworkToken`),
  under the owner lock and only while the file still holds that token, as
  `jwt.rejected-<unixnano>-<n>` with its mode and content; the newest 3 are kept.
  The child reports `network_sign_in_quarantined` with the file and exits with
  status 75, and the supervisor signs in again with the hotkey, rate limited
  (docs/OPERATOR-DISCOVERY.md). The lineage stays until that sign-in replaces it.
  Revoked provider clients stay blocked: provider custody blocks on any marker.

**Rejection markers across renewals.** A rejected client's `.rejected` marker
names the network JWT file by fingerprint (token and modification time), so that
only an explicit sign-in permits recreating the client. A renewal continues the
same sign-in, so it records the fingerprints of the file it replaces and of the
file it writes in the token's lineage, `jwt.lineage`, before renaming the
renewed file into place. A fingerprint marker blocks while the current file and
the marker belong to the lineage; a crash at any step leaves a state that still
blocks. An explicit sign-in (`provider auth`, `provider auth --operator` and
the hotkey sign-in, through `clientauth.WriteNetworkTokenWithContext`) writes a
file outside any lineage and removes the old lineage, which unblocks on purpose.
It does so under the same owner lock as renewal: an unserialized sign-in landing
between a renewal's lineage write and its rename would leave the renewal of the
old sign-in current with no lineage, losing the sign-in and unblocking a revoked
client. It waits up to 45 s for a held lock, then fails with "a running miner or
validator is using <path>; stop it or try again" and writes nothing.
`"blocked"` markers, and every marker in provider directory custody, block
regardless, as before.

## Qualification and remaining scope

Deterministic fixtures use private temporary files, real local HTTP and the real
SDK/daemon authentication path. Barriers cover seed fsync, request/binding
publication, committed lost replies, restart, proxy membership and joined key
ownership. Daemon fixtures stop at the authenticated handoff before constructing
a full serving device; refresh/logout callbacks are exercised separately. No
fixture establishes live API or chain authority. Independent
normal/race and causal qualification must name the exact source and physical
module graph; compiling this candidate alone is not behavioral qualification.

The active no-config measurement validator, nonproduction legacy release branch,
swarm credential consumption and simulation orchestrator are separate consumers.
This provider change does not migrate or qualify them. In particular,
`validator/run.go` still has its legacy allocation seam; the schema3 configured
production validator already uses the separately qualified durable owner.

The physical build must include the versioned registration/integrity SDK APIs.
The reviewed graph pins SDK `516521fb16da46c9f4bff0b58221e1941694f616` and Connect
`b163f9dd9ac374942fe97331f26631248a9c1f81`. SDK `42241118` lacks those interfaces.
No server wire change is introduced by this provider adapter.
