# Egress Security Policy

The egress security (DPI) policy ships inside the **connect library** this
provider links (`github.com/full-bars/connect`, pinned at `d1d05e3c9149` in `go.mod`). There
is no forked copy in this repo. Layered checks run in order on egress (and the
CFAA source check on ingress); the first layer that decides wins. Verdicts
(`ip_security.go`): **allow**, **drop**, or **incident** (drop + reported).

**0. SMTP policy (`ip_smtp_policy.go`)**: runs ahead of the destination rules. Port 25 is
local-only; 465 must open with a TLS ClientHello; 587 allows only bounded
negotiation until STARTTLS → ClientHello. Alternate submission ports 2465,
2525, 2587 and 3535 take the same rules and share the connection count. Each
owner is limited to 60 mail connections per hour, counted when a SYN opens a
connection and retained across a reset. Per-flow state is bounded at 1024
flows and expired markers are swept before a new flow is refused; violations
reset and count.

**1. Destination rules (`ip_security_public.go`, `ip_security_local.go`)**: only
public unicast destinations pass. In the provider role the destination must also
be not local to the provider host: the public IPv4 address of each interface as
that address alone (plus its interface subnet when that subnet is `/28` or
narrower), the `/56` around each public IPv6 interface address (never narrower
than its `/64`, and a wider interface prefix is kept as reported down to `/48`),
the public addresses the platform observes for this host and the addresses in
`URNETWORK_PUBLIC_IP` (an IPv4 one as itself, an IPv6 one as its `/56`), and the service anycast addresses (`192.0.0.9`, `192.0.0.10`,
`2001:1::1`, `2001:1::2`, `2001:1::3`). A local destination is a `drop` with
reason `provider-local`, and the consumer is not reported for abuse. Until the
first interface read succeeds the guard allows every other public destination,
because the consumer did nothing wrong; the anycast and published addresses are
local from the start. Same-network (`ProvideMode_Network`) traffic bypasses the
destination rules. Refusals by the other layers still report as incidents.

These widths are narrower than upstream's rule, and they are a temporary choice
while the long term design is undecided. Do not take upstream's wider rule in a
sync.

The rule is applied twice: when the packet arrives, and again at the NAT socket
(`ip_security_nat_dial.go`), because a host address can change in between. The
extender role judges its forward dials with the same rule through the dialer's
control (`ip_security_dial.go`), so a forwarded name that resolves to this host or
at a non-public address is refused before a socket connects.

**2. CFAA endpoint reputation (`ip_security_cfaa.go`)**: packed, sorted,
non-overlapping blocklist of abused IP ranges, generated at build time from
threat feeds (pinned build: 46,407 IPv4 + 637 IPv6 prefixes). Telegram call
endpoints and resolvers are subtracted from every feed. Blocked destinations
are refused on the egress hot path and on ingress.

**3. DMCA stateful inspection (`ip_security_dmca.go`)**: drops BitTorrent on
all ports: BEP 3 peer-wire/HTTP tracker, BEP 5 DHT (KRPC), BEP 15 UDP tracker,
BEP 29 uTP. Plaintext signature → incident; entropy heuristic on encrypted
payloads backstops obfuscated BitTorrent (MSE/PE over TCP, uTP over UDP).

**4. Web-standard matcher (`ip_security_webstandard.go`)**: clean-room RFC
recognizers for TLS (RFC 8446/5246), DTLS (6347/9147), QUIC (9000/9369), STUN
(5389) exempt legitimate encrypted traffic from the entropy heuristic.

The policy is compiled into the library and is **not tunable at runtime**: it
cannot be misconfigured away. Fork divergences are recorded in FORK_CHANGES.md.
