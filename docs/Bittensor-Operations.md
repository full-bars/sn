# Bittensor Subnet 25: Overview for Operators (sn fork)

> [!TIP]
> **Most operators can stop at the [Quick Start](https://github.com/full-bars/sn/wiki/Bittensor-Quick-Start).** You sign one message from your own computer and your nodes keep running as they are. Everything below is background, or for people who want more.

> [!NOTE]
> Checked against upstream sn `6ba0e1fc`, server `e25b2419`, connect `4493953f` and sdk `a3048a4e` (2026-11-28), and against [upstream's notices](https://github.com/urfoundation/sn/tree/main/mainnet/notices/). Upstream is still changing the Bittensor side quickly. If a command prints something different from this page, trust the command.

## The short version

- URnetwork is **Subnet 25 (SN25)** on Bittensor. Your nodes can earn the SN25 token (alpha, branded $UR) on top of normal URnetwork earnings.
- You get paid by signing **one** consent with your Bittensor wallet (your coldkey). It covers nodes on your URnetwork account, now and later. A per-provider consent takes precedence for its node.
- **Every sn build from release `v2026.10.21-1077735390-meso` can sign**: the release `provider` download and the container image (`:latest`, and its `:miner` alias) have `provider wallet sign` and `wallet status`. Older builds do not (`provider --help` will not list them); update, or sign with a 3.23-fix or meso-miner `provider`. Sign on your own computer, not inside a container. The consent covers your whole account whichever line the nodes run. Steps are in the [Quick Start](https://github.com/full-bars/sn/wiki/Bittensor-Quick-Start).
- Check where you stand with `provider wallet status`, run with that same `provider`. Words you do not know are in the [Glossary](https://github.com/full-bars/sn/wiki/Bittensor-Glossary).

## Pool or head: which one am I?

| | Pool tier (almost everyone) | Head tier (optional, advanced) |
|---|---|---|
| What it is | Your nodes earn inside URnetwork's shared pool. | You get your own seat (UID) on the subnet. |
| What you do | Sign the consent once. | A long setup with keys, a fleet file, a burn and per-node binding. See [Head Tier](https://github.com/full-bars/sn/wiki/Bittensor-Head-Tier). |
| How you are scored | By eligible completed usage. Validators use usage and measured quality to weight operator pools. | By how many different IP ranges (/29 IPv4, /48 IPv6) your nodes served traffic through. |
| How you are paid | Eligible earnings accrue by epoch (about 7 days). After settlement, a claim moves them to your wallet. | Paid directly to your hotkey every tempo (about 72 minutes). No claim. |
| Where the money waits | In the settlement vault contract (`STSettlementVault` for v1, `STSettlementVault2` for v2). | Nowhere. It is paid by the network. |
| Up-front cost | None. | A registration burn plus gas, and you can lose the seat. |
| Earnings promise | None is promised. A share that rounds to zero pays nothing. | None is promised. The seat can be lost. |

A node earns in only one tier at a time. A binding to a live head UID that is active at either epoch boundary excludes the node from that epoch’s pool payout. If the head seat is lost, the node can return to the pool.

Run `provider head-status --manifest=<path>` with the mainnet runtime authority flags to check the node's current head-tier status. The `Next:` line asks you to get the current manifest and rerun the command when the chain holds a newer binding. If it names a seat mismatch, publish a manifest with a higher generation and bind again. See [head-status in the fleet guide](https://github.com/full-bars/sn/wiki/Bittensor-Fleet#head-status).

## Claims, explained simply

Your pool earnings are credited to your coldkey. A **claim** is a small blockchain transaction that moves the credit into your wallet.

- Anyone can send the claim. The money always goes to your coldkey.
- **Optional.** You can wait until the balance is worth the gas fee.
- **Settlement v2** pays from epoch 4 onward. Epoch 3 committed no payout root. The recovered v1 funds were added to epoch 8 funding on December 3. Epoch 3's 4,132.72 α goes to providers by their epoch 3 usage. Epoch 1's 3,482.26 α is paid by epoch 8 usage. See the [recovery notice](https://github.com/urfoundation/sn/blob/main/mainnet/notices/2026-10-31-epoch-3-payout-recovery.md). In v2, credit **never expires**.
- Before v2 (settlement v1, the earliest epochs), a claim stays open for 8 epochs plus 1 epoch of grace, and an expired claim is carried for the same operator (`claim_ttl_epochs`, `claim_grace_epochs` and `expired_claim_action` in upstream's [`deploy/mainnet/policy-v1.yml`](https://github.com/urfoundation/sn/blob/main/deploy/mainnet/policy-v1.yml)). What carrying means for one operator's payout is not documented here.
- The SDK the apps are built on can sync pool claims (sdk `23b3c7dd`, `SnPoolClaimSync`). Whether the app you have shows a claim button is **not confirmed**.
- Command-line claims exist for people who want automation. They need an EVM key with TAO for gas. See [Claiming by hand](#claiming-by-hand-advanced). Claim daemons are in the same `provider` the release and the container image carry.

## Signing the consent (reference)

The Quick Start has the steps. In short, with a current sn `provider` (or a 3.23-fix or meso-miner one) on your own computer:

```bash
provider auth                            # prompts; paste the code at the prompt
provider wallet sign <coldkey_ss58>    # opens a local page for your wallet extension
provider wallet status                 # confirm
```

Releases: <https://github.com/full-bars/sn/releases>.

Options on that binary:

- `provider wallet sign <coldkey_ss58> [--port=<port>] [--no-open]`. Supply the coldkey address.
- `provider wallet challenge <coldkey_ss58>` prints a per-provider consent message for offline signing and saves it beside the selected credential. Submit it with `provider wallet set <coldkey_ss58> --message-file=<the file it names> --signature=<hex>`: no shell carries the message, so Windows PowerShell and cmd.exe cannot change it. `--message="<text>" --signature=<hex>` still works, but the message must arrive exactly as printed. These commands use the selected provider credential, so they do not create an account-wide network consent.
- `provider wallet set <coldkey_ss58> --coldkey_seed_file=<path>` signs a per-provider consent from a seed file. Use it only on your own computer, never on a node.
- `--wallet-from-epoch=<e> --wallet-through-epoch=<e>` pick an exact window. The tool refuses a shortened window or a start more than two epochs ahead unless you set `URNETWORK_WALLET_ALLOW_ODD_INTERVAL=1`. These checks cannot prevent every gap. The window spans at most 65,536 epochs. A newer consent must start at a later epoch than the one it replaces.

### What this fork's own commands do

| Command | Result |
|---|---|
| `provider wallet set <coldkey>` (sn release binary) | A signed provider consent needs a seed file or a message and signature. The explicit legacy mode sends an unsigned network request. |
| `provider wallet set <coldkey> --legacy-network-wallet` | Old unsigned request. A login proof, **not paid**. |
| `provider provide --wallet=<coldkey>` | Attempts a provider wallet setup at startup. A signed consent needs proof options. A failure is logged and the provider keeps providing. |
| `provider wallet hotkey challenge|set|status` | Hotkey delegation for a hotkey-owned account, including one serving multiple operators. |
| `provider wallet set <coldkey> --coldkey_seed_file=<path>` | A signed consent for **one node's client** only. It wins over the account-wide consent for that node. |
| `bind-head`, `unbind-head` (removed) | The older head path (`--hotkey`, `--registrant`, `--contract`). It belonged to the archived relay and the release `provider` no longer has it. Use `provider fleet bind`. |

Docker users: you do not change the container command for this. A run using `--wallet=<coldkey>` for a per-provider consent is separate from account-wide network consent.

## bind-head and unbind-head (removed)

`bind-head` and `unbind-head` were the head-tier commands from before the `provider fleet` group. They lived in the relay, which is archived (git tag `archive/provider-relay-2026-10-24`), and the release `provider` is now built from the miner and does not have them. Use `provider fleet bind` and `provider fleet revoke`.

## Other pages, only if you need them

- [Head Tier](https://github.com/full-bars/sn/wiki/Bittensor-Head-Tier): the advanced head-tier path. The fleet commands are in the release `provider` and the container image.
- Hotkey delegation, multi-operator mode (`provide --all-operators`) and claim daemons are in the `provider` that the release and the container image (`ghcr.io/full-bars/sn:latest`, see [Miner Image](https://github.com/full-bars/sn/wiki/Miner-Image)) both carry. Most operators do not need them.

## Claiming by hand (advanced)

You do not need this if you use the app button or wait. `provider claim` logs in with the token of a client that served traffic, because only such a client has a payout. Pass exactly one of:

| Flag | Credential |
|---|---|
| `--store-client=<key>` | One identity from `~/.urnetwork/.client_jwts.json`. The key is a proxy address or `direct`. |
| `--provider-jwt=<path>` | A client token in a file. |
| `--legacy-coldkey=<coldkey_ss58>` | The network token plus this coldkey. Only for an epoch without a provider artifact. |

To print the claim calldata without sending anything (safe, keeps keys off the node):

```bash
provider claim --store-client=direct --epoch=<epoch>
```

To submit it yourself, add `--rpc=<rpc_url> --key_file=<path>`. Add `--dry-run` to check without sending. `snclaim` is a separate low-level binary that takes the calldata (`snclaim --help` lists its commands, including `v2 status`, `v2 claim` and `v2 check`).

When the epoch is not final yet, `provider claim` says so in plain words. It names the epoch, its finalize block and the date that block is expected at 12 seconds a block, then the time from now. The block number is exact and the date is an estimate. Run the command again after that time. With `--epoch`, or when no RPC endpoint answers, it prints only that the epoch finalizes about 2 days after it ends and gives no block or date.

## The status dashboard (`sn-status`)

Optional. It is a read-only summary:

```bash
provider sn-status
provider sn-status --json
```

It shows the coldkey from your wallet consent, so it appears before the first payout. The `Coldkey source` line says where the coldkey came from and whether the consent is in effect for the current epoch. A wallet marked `login-proof, not paid` only proves the account, so sign the consent with `provider wallet sign`. `provider wallet status` lists every consent.

When the epoch route publishes a settlement rpc url, `sn-status` also dates the current epoch's payout: under `Subnet Epoch` it prints `Claimable From: about <date>`. The block numbers are exact and the date is an estimate at 12 seconds a block. If that read fails, the line is left out and nothing else changes.

> [!NOTE]
> The "Global Rank" and tier lines on this screen are the URnetwork **bandwidth leaderboard**. They are **not** head-tier eligibility and have nothing to do with the Top 200 seats. Ignore them for Bittensor purposes. 

## Operator notices to know about (as of 2026-11-13)

The network operator publishes [dated notices](https://github.com/urfoundation/sn/tree/main/mainnet/notices/). These are the ones that touch a provider or miner. The rules are the operator's and can change, so read the notice before you rely on a date or a number here.

- **Providers without UDP or IPv6 are offered for the traffic they carry (2026-11-13).** With the operator's next server release and the next app releases, a provider whose checks failed only over HTTP/3 (UDP) is offered for TCP traffic. A provider whose connections prove IPv6 but whose checks failed only over IPv6 is offered for IPv4 traffic. Scoring, weights and payouts do not change. A provider that regains UDP or IPv6 is offered for it again within 8 hours. You do not need to change a setting. If your host blocks UDP, fix the network and update to the latest release, because some older builds do not route UDP. [Notice](https://github.com/urfoundation/sn/blob/main/mainnet/notices/2026-11-13-providers-without-udp-or-ipv6.md).
- **Extender pool from epoch 9 (announced 2026-11-12).** The pool starts with epoch 9, around 2026-12-04. Earlier notices said epoch 8, and a notice of 2026-12-01 corrected that. From epoch 9, the part of each contract's usage that no provider earns counts for extenders, up to half of a pool. Rewards are paid in alpha, whose value changes and can fall. At the end of an epoch an extender needs to be in the active pool, to have at least one address that passes the five-minute challenge, to have a payout wallet, to stay outside a top-level miner's fleet and to stay off the operator's own networks. Earlier notices said epochs 6 and 7 run in shadow first, and the 2026-12-01 notice does not restate that. This release adds no support for the pool. [Notice](https://github.com/urfoundation/sn/blob/main/mainnet/notices/2026-11-12-extender-pool.md) and [December 1 correction](https://github.com/urfoundation/sn/blob/main/mainnet/notices/2026-12-01-epoch-7-root-and-epoch-8-zero-price.md).
- **Extenders earn only on contracts they can relay (2026-11-12).** Since the operator's 2026-11-12 server release, an extender is a contract hop only when it can have relayed that contract. Contracts created before that release keep their hops. [Notice](https://github.com/urfoundation/sn/blob/main/mainnet/notices/2026-11-12-extender-relay-share.md) and [WebRTC follow-up](https://github.com/urfoundation/sn/blob/main/mainnet/notices/2026-11-16-webrtc-extender-relay-share.md).
- **Capture the flag (announced 2026-11-11).** Its first epoch is not set yet. The 2026-12-01 notice says it will be announced once its pool is registered on chain. Each of 249 countries gets ten slots per epoch, five for providers and five for extenders. Entry needs being online, passing checks, being in the country for at least half the epoch and being active at the end of the epoch. Winners are paid to the existing provider-pool payout wallet. [Notice](https://github.com/urfoundation/sn/blob/main/mainnet/notices/2026-11-11-capture-the-flag.md) and [December 1 update](https://github.com/urfoundation/sn/blob/main/mainnet/notices/2026-12-01-epoch-7-root-and-epoch-8-zero-price.md).

## FAQ

### Do I have to do anything?
Run `provider wallet status` (every sn build from `v2026.10.21-1077735390-meso` has it). If it shows a network consent in effect, you are done. If not, sign once from your own computer. See the [Quick Start](https://github.com/full-bars/sn/wiki/Bittensor-Quick-Start). Nothing else is required, and your nodes keep providing either way.

### I linked my wallet on the website or in the app. Am I paid?
Not necessarily. The older "connect wallet" link is only a login proof, and payouts do not use it. A signed consent is what counts. Confirm with `provider wallet status`. If it says `NOT a consent`, sign once.

### Why did my browser wallet not pop up?
The legacy network-wallet request sends an address without signed consent. Payouts do not use that request. Use `provider wallet sign`, which does open your wallet.

### What can the signature do?
It covers nodes on your URnetwork account, except where a per-provider consent takes precedence. Your recovery phrase never leaves the wallet extension, which shows exactly what it signs. The signature cannot move your funds. It decides which wallet gets paid.

### Do I need a UID to earn?
No. Pool operators have no UID. Only head fleets hold a seat.

### Do I need a hotkey?
Not unless you do the head tier or sign in with a hotkey.

### Do I need to renew the consent?
No. It lasts 65,536 epochs. Sign again only to change the wallet.

### What happens to claims while a claim daemon is stopped?
Nothing already signed is lost: signed entries are saved and finished after a restart. Unsigned settlement-v1 claims are different, because they stay subject to claimability and expiry rules while the daemon is stopped, so claim them inside their window.

### Is the head tier worth it?
For most operators, no. See [Head Tier](https://github.com/full-bars/sn/wiki/Bittensor-Head-Tier) for what it takes and its current status. It needs `provider fleet ...`, which the sn release `provider` and the container image have, as do 3.23-fix and meso-miner builds.

## Safety rules

1. Never put a token or seed in a command line where `ps` can show it.
2. Keep `~/.urnetwork/jwt` and any key files at mode `0600`.
3. Give each container its own volume so state does not get mixed up.
4. Seed files (coldkey, hotkey, client keys) belong on your own computer, never on a mining node. The tool never creates them for you.
