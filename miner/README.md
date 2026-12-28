# BringYour Provider Binary

This package is the miner library. The `provider` program that uses it is in `cli/miner/`. To install a miner, use the [main README](../README.md).

Production claim daemon and swarm recovery require exclusive retained
[claim queue ownership](CLAIM-QUEUE-OWNERSHIP.md).

```
Usage:
    provider auth ([<auth_code>] | --user_auth=<user_auth> [--password=<password>])
    provider provide [--port=<port>]
        [--api_url=<api_url>]
        [--connect_url=<connect_url>]
```

`provider help all` prints every command and flag.

## Build and Run Locally

From the repository root:

```
go build -o provider ./cli/miner
./provider setup
```

## Community Build

BringYour hosts a build on DockerHub ([bringyour/community-provider](https://hub.docker.com/repository/docker/bringyour/community-provider/general)). You can set up Warp to follow this image so that when an image is pushed to block `g4`, your hosts will update to the new image and run the new code. Using the community build with Warp is completely optional, but it can be an easy way to keep your provider up to date with the latest. BringYour tests the builds on blocks `beta`, `g1`, `g2`, and `g3`. Of course you can follow those blocks also if you want to run more cutting edge code.

The community build is the stock provider. It does not contain the changes in this repository. You will need to build and install `warpctl` on the target host.

## Pre-built binaries

The provider binaries on the [releases page](https://github.com/full-bars/sn/releases) are not signed. You will need to add a signing exemption for various platforms, to allow the binary to be run.

**macOS**

```
xattr -d com.apple.quarantine provider
```


## Package-manager installs

A package manager that installed this binary also updates it: a Homebrew
formula or keg, a `.deb` or `.rpm` package behind apt or dnf, a Windows package
manager, or a distribution or third-party package that repackages this
release. `provider update` and the background service's automatic update never
replace such a binary. They print the package manager's command instead, and
`provider status`, `provider doctor` and the update report name it.

A package marks its binary with `<prefix>/share/urnetwork-provider/managed-by`,
where `<prefix>` is the parent of the binary's directory (`/usr` for
`/usr/bin/urnetwork-provider`, the Homebrew keg, Chocolatey's package folder).
Its first non-empty line is the update command, which is printed and never run.
A winget install needs no file: the miner recognizes its folder,
`...\WinGet\Packages\URnetwork.Provider_...`. A binary with neither the file
nor the winget folder, such as the official installer's, updates itself as
before.

## Mining every listed operator

`provider provide --all-operators` mines every operator in the operator list
published at <https://ur.xyz/operators.yml>. It runs one provider process per
operator and follows the list as it changes. The list is refetched every hour;
`--operators-refresh=<duration>` changes that and `--operators-url=<url>`
follows another list. The last good copy is kept as `operators.yml` in the
provider state directory (`~/.urnetwork`, or `URNETWORK_STATE_DIR`), so mining
continues while ur.xyz is unreachable.

Each operator has its own state directory, `operators/<domain>/` below the
provider state directory, with its own `jwt`, provider key and client JWT. A
network saved with `choose_network` does not apply. `--all-operators` refuses
`--api_url`, `--connect_url`, `--provider-jwt`, `--wallet` and its consent
flags, `--adopt-legacy-provider-key`, `--test-egress-source-ip`, and the
capture and close-report flags, which stay single-operator.

The one-line auto mode signs in to every operator with your Bittensor hotkey,
as a TAO wallet. The first sign-in creates the hotkey's network on that
operator. No chain transaction is involved:

```
provider provide --all-operators --auto-register --hotkey_seed_file=<path>
```

The seed file holds the hotkey's 32-byte sr25519 seed, raw or as 64 hex
characters, in a private file that the miner never creates. In auto mode every
provider registers its new provider client by itself.

Or authenticate operators yourself, with an auth code, a user and password, or
the hotkey:

```
provider operators                                    # the list, and which operators await auth
provider auth --operator=<domain> <auth_code>
provider auth --operator=<domain> --user_auth=<user_auth>
provider auth --operator=<domain> --hotkey_seed_file=<path>
provider provide --all-operators
```

An operator authenticated with `provider auth --operator` has no provider
client yet. Its first run registers one, with no flag. The old
`--allow-client-registration` flag is still accepted. An operator without a jwt gets no provider: the miner logs
`operator <domain> is awaiting auth: provider auth --operator=<domain>` and
checks again every five minutes.

- `--max-memory` is divided evenly between the providers. A provider restarts
  when its share changes.
- A proxy file (`provider proxy add`) in the provider state directory is copied
  into each operator's directory when its provider starts.
- A proxy slot carries its exit's UDP through its proxy's UDP relay (SOCKS5 UDP
  ASSOCIATE, one association per flow). The slot checks its proxy at start,
  spread by a small jitter, and carries flows optimistically until the answer,
  up to a small cap of unproven flows. A proxy that refuses, whose relay is
  silent, or whose association drops makes the slot TCP only, never UDP from
  this host, and the slot asks again after 10 seconds, doubling to 30 minutes;
  a refusal that names the command is asked again after about 30 minutes,
  doubling to three hours. There is no permanent refusal, and a restart starts
  the schedule again. The slot logs what it carries: `[proxy][udp]
  slot=proxy:<host>:<port> udp goes through the proxy` or `... tcp only, no
  udp: <cause> (the proxy is checked again in <wait>)`.
- A provider that exits restarts after 30 seconds, doubling up to 10 minutes.
- A delisted operator's provider gets SIGTERM, then SIGKILL after 60 seconds.
  Its directory is kept.
- SIGINT and SIGTERM stop every provider.
- `--port` serves the status of every operator. The providers themselves run
  without a status port.
- With `--all-operators`, the first provider process to take TCP 443 serves the
  extender for the host. The role is on by default. `urnet-tools extender off`
  stops it live and saves the choice; `urnet-tools extender on` starts it again
  when direct providing and the activation budget allow it. Other slots keep
  providing.


## Hotkey payout across operators

One coldkey signature pays the miner on every operator. The coldkey and the
hotkey both sign one global consent that maps the hotkey to the coldkey. It is
kept as a chain under `hotkey-wallet/` in the provider state directory. Each
authenticated operator then stores the chain, and the hotkey alone signs a
delegation of the miner's network there to the chain's head. The coldkey never
signs per operator.

```
provider wallet hotkey challenge <coldkey_ss58> --hotkey_seed_file=<path>    # prints the statement to sign, and saves it
provider wallet hotkey set <coldkey_ss58> --hotkey_seed_file=<path> --message-file=<the file it names> --signature=0x<128 hex chars>
provider wallet hotkey set <coldkey_ss58> --hotkey_seed_file=<path> --coldkey_seed_file=<path>    # or sign here
provider wallet hotkey status
```

`set` appends the generation, then stores the chain and the delegation at every
authenticated operator and reports each one. A failing operator never stops the
others. Setting the same `--message` and `--signature` again resends the chain,
and `provide --all-operators --hotkey_seed_file=<path>` keeps every
authenticated operator delegated at start and every hour. A later generation
changes the coldkey or the epochs. The first generation names the subnet that
the authenticated operators state, and they must agree. Each states its chain
id, genesis hash and netuid in `GET /sn/epoch`, which changes nothing at the
operator. Only an operator that predates the genesis hash there is asked for a
network consent challenge instead, which is read and never signed.

Epochs, unless `--wallet-from-epoch` and `--wallet-through-epoch` choose them:
generation 1 earns from epoch 0, and a later generation from the operators'
current epoch plus 1. Each delegation starts at the operator's current epoch
plus 2, past its prospective boundary. Every interval covers 65,536 epochs.

An operator pays a provider by precedence: the provider's own wallet consent
(`provider wallet set`), then a network consent, then the hotkey delegation.


## Top 200 from the app

A network can claim a Top 200 spot from the URnetwork app with one tap, and its
providers need no command for it. While the server says binding is closed, a provider
only reads its network's payout consent and asks about once a week whether it has
anything to do. While binding is open it asks a few times a day, at random times.

The server chooses the devices that add score, one per IP prefix, up to 7 for a
fleet. The rest stay in the pool. A chosen provider signs its binding by itself, with
no command, using the client key it already holds. The fleet's hotkey is never on the
host, and nobody at the host has to do anything.

A provider signs only a binding that names its own client id and client key, carries
a valid hotkey signature, and names a hotkey authorized by a signature from the
network's coldkey. It pins that coldkey the first time it sees the network's payout
consent, and pins the hotkey the first time it sees one authorized. Only a salted
Argon2id hash of the payout wallet is stored, and the plain address is never logged,
displayed, or accepted as a flag or environment value. A changed coldkey or hotkey
stops it signing, and it says why in its log. It saves what it receives and signs
under `fleet-binding/` in the provider state directory, so a restart in the middle
sends the same signature again rather than signing twice. Keep that directory with the
rest of the provider's state.

An optional payout wallet check can stop a first consent from being trusted. The
address is read from a hidden prompt or stdin, never as a command argument, and only
its salted hash is saved under `fleet-binding/payout-wallet.json`:

```
urnet-tools fleet wallet status
urnet-tools fleet wallet set
urnet-tools fleet wallet check
urnet-tools fleet wallet clear
```

One check in the base state directory covers every `--all-operators` child on the
host. `URNETWORK_FLEET_WALLET_CHECK_DIR` carries that directory path only. Slots of
one running provider share one payout wallet pin under the same network id: a new
slot refuses a wallet that differs from a sibling slot's saved pin, and pins saved
under another network id are ignored. Signing also requires hot restart to stay on.
If it is turned off while the provider runs, new bindings are not signed.

```
provider start --no-fleet-auto-sign   # never ask for a binding, never sign one
provider fleet leave                  # back in the pool from the next epoch
provider fleet reset                  # accept a changed coldkey or hotkey, or rejoin after leaving
```

`URNETWORK_FLEET_AUTO_SIGN=0` is the same as `--no-fleet-auto-sign`. A background
service keeps it when `provider service install` runs with it, a container takes it
with `-e`, and every operator of `--all-operators` follows it.

`provider fleet leave` signs a revocation with the client key and sends it through
URnetwork's relay, for every proxy slot and every operator on the host. URnetwork does
not touch and is not responsible for any user funds. It needs no manifest, RPC endpoint
or relayer key. If some devices fail, such as behind a proxy that's down, run it again
and it finishes them. A provider that left signs nothing more until
`provider fleet reset`. Run both as the user the provider runs as, while it runs or not.

`provider fleet reset` also clears the payout wallet and hotkey pins in saved state
files of the current network whose proxy or credential is no longer configured. Their
signed binding history and leave state are kept. A file of another network is left
alone. State text that was read and does not parse is moved aside with a message. A
file that cannot be read now, and a state of a newer schema, are reported and left in
place.

Proxy slots on one host share a client key under separate client ids. Each signs only
for its own id. A fleet's manifest can't name one key twice, so at most one slot of a
host is chosen.

A host that loses its state directory, such as a container with no volume, gets a new
key and can't revoke its old binding, which runs to its end. It comes back as a new
device.

Operators who hold their own hotkey keep using `provider fleet sign` and
`provider fleet bind`. The server sends a device work only for a hotkey its network's
coldkey authorized, so those devices never sign anything by themselves.
[`docs/TOP200-ONE-TAP.md`](../docs/TOP200-ONE-TAP.md) has the details, and the route
for a network whose coldkey is in a wallet.

## Subnet payout wallet (Bittensor coldkey)

`provider wallet set` authenticates the retained provider credential and obtains
the prospective earning-wallet statement from `POST /sn/wallet/consent`.
The coldkey signs its exact provider, deployment, predecessor and earning
interval before `POST /sn/wallet` accepts it. The default credential is
`.provider.jwt` in the provider state directory; `--provider-jwt=<path>` selects
another retained provider slot. A network bootstrap credential cannot substitute
for a provider. The CLI proves the coldkey one of two ways.

Headless, with the coldkey seed on the host:

```
provider wallet set <coldkey_ss58> --coldkey_seed_file=/path/to/coldkey.seed
provider provide --wallet=<coldkey_ss58> --coldkey_seed_file=/path/to/coldkey.seed
```

The seed file holds the 32-byte sr25519 mini secret, raw or as 64 hex chars
(optional `0x`), in a private file (`0600`, owned, no symlinked path
components) that the CLI never creates. The keypair is derived the way
`subkey`, polkadot-js and `btcli` derive it, and the set is refused unless
the seed derives `<coldkey_ss58>`. The CLI verifies the prospective statement,
signs it locally and posts the provider ID, address, original message and
signature; the seed never leaves the host. `provide --wallet` performs this
optional action after its actual direct or proxy slot authenticates; a wallet
failure is reported while traffic provisioning continues.

Signed elsewhere (btcli, a hardware wallet, a browser extension):

```
provider wallet challenge <coldkey_ss58>     # prints the message to sign, and saves it
provider wallet set <coldkey_ss58> --message-file=<the file it names> --signature=0x<128 hex chars>
```

Use the command printed by `wallet challenge`: it preserves the selected
credential and API URL. The challenge prints the message between marker lines,
as the exact bytes it will submit, plus the same bytes as hex for a signing
tool that takes hex. It also saves the message beside the selected credential
(`<credential>.wallet-challenge.txt`), and `--message-file` reads it back, so
no shell carries the message: Windows PowerShell 5.1 drops the double quotes of
an argument and cmd.exe does not take single quotes, and either changes the
message on the way. `--message-file` removes CRLF line endings and a final line
break that an editor adds. In `--message` a literal `\n` stands for a line
break. The bytes to sign are the UTF-8 statement exactly as printed, with the
sr25519 key in the `"substrate"` signing context; a Polkadot extension
`signRaw` of type `"bytes"`, which wraps them in `<Bytes>...</Bytes>`, is
accepted too. The signature is the 64-byte sr25519 signature as hex (`0x`
optional). The challenge has a bounded lifetime of at most five minutes from
issuance, so sign and submit within that window. A consent signed elsewhere
that is refused on this host says which check refused it: the signature does
not verify for the coldkey over the message, the message changed on the way,
or it was issued for another coldkey or provider. A refusal retains and sends
nothing.

Fresh provider consent always requires a signature. Its default interval starts
at the next earning epoch and covers 65,536 epochs. The paired
`--wallet-from-epoch=<epoch> --wallet-through-epoch=<epoch>` flags select an exact
shorter interval. The Server's prospective boundary remains authoritative.

Before sending, the command retains the signed original in the private sibling
directory `<provider-jwt-path>.wallet-consent/history.json`. Keep this directory
with the selected credential. A retry replays the exact nonce and signature,
even after the seed is unmounted; a pending original cannot be replaced by a
new challenge. Each retry reconciles the current Server response. The printed
original, hash and generation support independent earning-roster review; the
local journal is not a complete global wallet history or roster approval.

`--legacy-network-wallet` explicitly retains the older network login-proof
projection path. That projection does not establish a release earning-wallet
consent. Existing payment obligations retain their original destinations.

Claims also use the selected provider credential. Missing credentials or original
provider contributions remain not ready. `provider claim --legacy-coldkey=<ss58>`
explicitly selects committed legacy proof bytes with a network credential;
it does not infer historical ownership from the current network wallet. It is
available only for retained network-only epochs without a provider artifact.
The claim daemon accepts the equivalent `legacy_coldkey` configuration field.
Its `jwt_file` selects the provider token otherwise. Token reload and refresh
preserve the original provider identity; the daemon never rewrites that file.
Already signed queue entries can reconcile without a provider token, while new
proof reads and signing remain held until a usable credential is available.
