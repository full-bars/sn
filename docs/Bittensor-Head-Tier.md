# Bittensor Head Tier (Optional and Advanced)

> [!IMPORTANT]
> **Most operators should not do this.** Not doing it costs you nothing. A signed network wallet consent (see the [Quick Start](https://github.com/full-bars/sn/wiki/Bittensor-Quick-Start)) lets eligible nodes earn in the pool. If you are not sure you want the head tier, you do not want it.

> [!NOTE]
> Checked against upstream sn `6ba0e1fc`, server `e25b2419`, connect `4493953f` and sdk `a3048a4e` (2026-11-28), and against [upstream's notices](https://github.com/urfoundation/sn/tree/main/mainnet/notices/). The numbers on this page come from the approved mainnet policy ([`deploy/mainnet/policy-v1.yml`](https://github.com/urfoundation/sn/blob/main/deploy/mainnet/policy-v1.yml) in sn) and those notices. Upstream still changes this area often, so read [Current status](#current-status) before you spend anything.

## Should I even consider it?

Answer all five. One "no" means stay in the pool.

1. Do you control **many** public IP ranges that are distinct (different /29 for IPv4, different /48 for IPv6), stable and not shared with anyone else?
2. Are you willing to burn TAO for a seat you can lose, with no refund?
3. Can you keep seed files on your own computer and never on a node?
4. Can you re-sign every member's binding about every 3 months?
5. Does [Current status](#current-status) allow it for the build you run?

## What it is

Subnet 25 has 256 seats (called UIDs). URnetwork's whole pool uses one seat, and upstream review notes record SN25 at 256 of 256 UIDs. Up to 200 more seats are for "head fleets" (the "Top 200", `maximum_head_fleets: 200` in the policy).

A fleet is one hotkey plus a list of your node identities bound to it. Validators measure how many **different public IP ranges** your bound nodes really served traffic through. The ranges are /29 for IPv4 and /48 for IPv6 (`egress_ipv4_prefix: 29`, `egress_ipv6_prefix: 48`). A range claimed by two fleets is split equally between them. How much traffic you carry does not matter. How many different ranges you cover does.

A fleet is paid directly by the network to its hotkey, every tempo (about 72 minutes). There is no claim step. A node earns in only one tier at a time:

- A bound node leaves the pool payout.
- If the fleet loses its seat, or a binding expires, its nodes can return to the pool. A binding active at either epoch boundary can exclude a node from that epoch’s pool payout.

## Who it is for

Operators with **many distinct, stable public IP ranges** that are not shared with other fleets and do not rotate. Upstream puts it this way: a single residential provider scores about 1 range, so the head tier is in practice for operators of many routable IPs. Shared or rotating proxy exits are a poor fit: a shared range is split, and a rotating one does not stay yours.

## What it costs and requires

The live figures below are read from the chains by CI, so this page does not carry hand-maintained numbers. The bullets after the table explain what each figure means.

<!-- BEGIN SN25 LIVE NUMBERS (generated) -->
_Live values · last changed 2026-12-31 07:51 UTC · checked hourly_

| | Value |
|---|---|
| Fleet seat registration burn | 0.000513 TAO (~$0.08) |
| Burn floor | 0.0005 TAO |
| Seats in use | 256 of 256 |
| Registration open | yes |
| Immunity after registering | 21,600 blocks (~3.0 days) |
| Tempo | 360 blocks (~72 minutes) |
| Gas price, chain 964 | 5.0 gwei |
| One node binding | 245,301 gas, about 0.001227 TAO (~$0.19) |
| Commitment oracle address | matches the coordinator oracle(), balance 0.1197 TAO |
| Coordinator | not paused |
<!-- END SN25 LIVE NUMBERS (generated) -->

- **A registration burn.** Your fleet coldkey burns TAO to register the fleet hotkey's seat. The amount is live. `fleet register` reads it, prints it, and refuses above the limit you set with `--burn_limit_rao`. It only plans until you add `--apply`.
- **You can lose the seat.** Nothing reserves a place for head fleets. When the subnet is full, a new registration can remove the lowest-emission eligible seat that is past its immunity period. The live table above carries the current seat count and immunity length. A lost seat means the burn is gone.
- **Gas for each node you bind.** `fleet bind` sends one EVM transaction per node through a relayer key you fund. The other route is `fleet sign`, which signs locally and needs no relayer, and then you submit on the ur.io "Top 200" page. The server side of that page exists. It is not confirmed that the page itself is live for operators.
- **Re-signing.** A binding lasts at most 12 epochs (`maximum_validity_epochs: 12`, about 3 months). Changes take effect from the next epoch.
- **Several keys**, all as files on your own computer:
  - a fleet coldkey seed (sr25519). It pays the burn. Keep it off every node.
  - a fleet hotkey seed (sr25519).
  - one **different** Ed25519 client key per bound node.
  - an EVM relayer key, only if you use `fleet bind` or `fleet revoke`.
- **A durable-volume declaration** for mainnet writes (see step 2).
- **Linux or macOS** for any command that reads a seed file. Seed files must be private files (mode `0600`).

## Prerequisites checklist

1. The network wallet consent is signed (with an `sn` `provider` that has `wallet sign`, or a 3.23-fix or meso-miner one; see the [Quick Start](https://github.com/full-bars/sn/wiki/Bittensor-Quick-Start)). It covers every node you do not bind, except a node with its own per-provider consent, which wins for that node.
2. A coldkey with enough TAO for the live burn, and a separate hotkey seed file.
3. Nodes with stable, distinct egress IP ranges.
4. One unique client key per bound node (see the blockers below).
5. The mainnet runtime authority file and its approved hash (see the blockers below).

## Order of steps

The `fleet` commands below are in the sn `provider` program, which the release download and the container image (`ghcr.io/full-bars/sn:latest`) both carry. The 3.23-fix and meso-miner builds carry the same fleet commands, including `fleet init`. The old `bind-head` and `unbind-head` commands belonged to the archived relay and no longer exist; use `fleet bind`. Run fleet commands on your own computer, not on a mining node. Seed files must be private files (mode `0600`) and never go on a mining node.

0. **Keep the network consent signed.** It covers every node you do not bind, except a node with its own per-provider consent, which wins for that node.

1. **Write the manifest.** This is the fleet file. Create it with `provider fleet init`, or write it by hand. The fields are the schema `urnetwork-fleet-manifest-v1`, chain 964 (mainnet), subnet 25, the coordinator address, the fleet id, the hotkey, a nonzero generation, and the members (`client_id` plus `client_key`, each used once). `provider fleet init` writes only the manifest to stdout, so `provider fleet init ... > fleet.json` saves a usable file, and the commitment hash and member count go to stderr. Then check it:
   ```bash
   provider fleet manifest --manifest=<path>
   ```
   It prints the canonical form, its commitment hash and the member count. Your file must match the canonical form byte for byte. Do not edit a manifest in place later: changing members means a new generation and a new publish.

2. **Prepare the storage.** Mainnet writes need a durable-volume declaration, and `provider fleet storage` prepares the two journals and the declaration on this machine:
   ```bash
   provider fleet storage request --mount_path=<mount point> --filesystem_uuid=<uuid> --filesystem_type=<type> \
     --former-writers-stopped --no-previous-owner-state --evidence="what you checked"
   provider fleet storage plan --request=<path> --request-sha256=sha256:<digest>
   provider fleet storage apply --plan=<path> --plan-sha256=sha256:<digest>
   ```
   The apply output gives the declaration path and its sha256. Those are the `--durable-volumes` and `--durable-volumes-sha256` values in every later command. Run this once, before the first write. The full procedure is in [Preparing storage for mainnet writes](https://github.com/full-bars/sn/blob/main/miner/FLEET-MAINNET-RUNTIME.md#preparing-storage-for-mainnet-writes).

3. **Register the seat.** Run it first as a plan, then again with `--apply`:
   ```bash
   provider fleet register --manifest=<path> --hotkey_seed_file=<path> --coldkey_seed_file=<path> --substrate=<ws_url> \
     --burn_limit_rao=<n> [--fee_limit_rao=<n>] \
     --mainnet-runtime-authority=<path> --mainnet-runtime-authority-sha256=<hex> \
     --durable-volumes=<path> --durable-volumes-sha256=sha256:<64 hex>
   ```
   The plan prints the live burn, your balances, the enforced limit and the quoted fee, and broadcasts nothing. The runtime-authority pair (`--mainnet-runtime-authority`, `--mainnet-runtime-authority-sha256`) and the durable-volume pair are needed for every mainnet write (`register`, `publish`, `bind`, `revoke`) and for mainnet `status`. Without the durable-volume pair a mainnet write stops early with `explicit durable-volume declaration and hash are required`.

4. **Publish the commitment.** This always writes. There is no plan mode:
   ```bash
   provider fleet publish --manifest=<path> --substrate=<ws_url> --hotkey_seed_file=<path> [mainnet flags as above]
   ```
   Publish again whenever the manifest generation changes.

5. **Bind each node.** Either send it yourself (`--dry-run` stops before sending):
   ```bash
   provider fleet bind --manifest=<path> --client_id=<hex> --client_seed_file=<path> --hotkey_seed_file=<path> \
     --valid_from_epoch=<e> --valid_to_epoch=<e> --rpc=<rpc_url> --relayer_key_file=<path> [--dry-run] [mainnet flags]
   ```
   Or sign locally and submit on the Top 200 page:
   ```bash
   provider fleet sign --manifest=<path> --client_id=<hex> --client_seed_file=<path> --hotkey_seed_file=<path> \
     --valid_from_epoch=<e> --valid_to_epoch=<e>
   ```
   The window from `valid_from_epoch` to `valid_to_epoch` can be at most 12 epochs.

6. **Check it.** This only reads:
   ```bash
   provider fleet status --manifest=<path> --client_id=<hex> --substrate=<ws_url> --rpc=<rpc_url> [mainnet flags]
   ```
   For a plain answer instead of chain fields, run the same check in words:
   ```bash
   provider head-status --manifest=<path> --client_id=<hex> [mainnet flags]
   ```
   Pass the node's `--client_id` to check that node's binding. If you omit it, the command uses the identity on the machine where it runs. On mainnet, pass the reviewed runtime authority document and its hash. The command reports the node's head-tier status, seat, commitment and binding window, then gives one next step. If the binding belongs to another generation or seat, the command reports `Head tier: no` even when the binding starts later. See the [fleet command reference](https://github.com/full-bars/sn/wiki/Bittensor-Fleet#head-status) for endpoint errors and the next steps.

7. **Rebind before the recorded `valid_to_epoch`,** with a few days of margin. `provider head-status` prints the epochs left before renewal, so run it now and then. Put the date in your calendar when you bind. After a binding expires, the node can return to the pool when it is eligible.

Full flag details are in the miner README (`miner/README.md`) and `provider --help`.

## Leaving the head tier

Revoke each member at a future epoch:

```bash
provider fleet revoke --manifest=<path> --client_id=<hex> --client_seed_file=<path> --effective_epoch=<e> \
  --rpc=<rpc_url> --relayer_key_file=<path> [--dry-run] [mainnet flags]
```

Or let the binding run out at its `valid_to_epoch`. The node can return to the pool when it is eligible. A binding active at either epoch boundary can exclude it from that epoch’s pool payout. A per-provider consent takes precedence over the network consent. The burn is not refunded.

## What can go wrong

| Symptom | Cause | What to do |
|---|---|---|
| Your seat is gone after you paid the burn | A newer registration removed the lowest-emission eligible seat | Nothing recovers the burn. Your nodes are back in the pool. |
| `bind` reverts with `StaleCommitment()` | The commitment oracle has not copied your commitment to chain 964 yet. It does this by itself once the commitment is final. | Wait a few minutes and bind again. Do not try to mirror it by hand. |
| `register`, `publish` or `bind` refuses and names the document's runtime next to the chain's runtime | The authority document given is for another runtime | Fetch the document for the runtime the message names, check its SHA-256, and pass it. |
| The refusal says this build does not support the chain's runtime | The document matches the chain, but the build is older than the runtime | Install a newer provider build. A different document will not help. |
| A new device cannot bind to an old fleet | The commitment is older than 14 days (100,800 blocks) | Run `fleet publish` again. |
| `fleet status` says the commitment is untagged | It was published before the `urfleet1` format (2026-10-15) | Run `fleet publish` again. Old mirrored fleets stopped binding at about block 9,360,673. |
| The manifest is refused | A client key or client id is used twice, or the file is not in canonical form | Give each member its own key, and copy the form `fleet manifest` prints. |
| Your score is lower than your range count | Another fleet claims some of the same ranges, so they are split | Use ranges only you control. |
| A node dropped out of the head | Its 12-epoch window lapsed | Bind it again. It can return to the pool when eligible. |

## Timing

- **Register close to the epoch.** A seat with no emission can be taken by a new registration once its immunity ends, about 3 days after it registers. A binding starts no earlier than the next epoch. So register in the 3 days before the epoch your binding starts, and leave time to publish, wait for the mirror and bind before that epoch's first block. A binding that lands later waits for the next epoch.
- **Publish again after 14 days.** A commitment older than 100,800 blocks (14 days) cannot bind new devices. Publish again for that, and whenever you add devices.
- **Bind at most 7 devices.** The validator measures a fleet on its devices in the measured cohort, and at most 7 devices of each fleet get ahead into that cohort. A bound device the validator does not measure earns nothing at all.
- **Epoch 8's late window has closed.** A binding signed with `--valid_from_epoch 9` that landed by block 9,615,060 (2026-11-29 20:40 UTC) counted for epoch 8 from the block it landed in. The window ran from epoch 8's first block, 9,600,028, and a device bound in it earned no epoch 8 pool share. `provider fleet status` reports the epoch a binding counts from.
- **Capture the flag (first epoch not set yet).** From the first capture the flag epoch, the head's share of provider emission follows the capture the flag split. The [2026-12-01 notice](https://github.com/urfoundation/sn/blob/main/mainnet/notices/2026-12-01-epoch-7-root-and-epoch-8-zero-price.md) says that epoch will be announced once its pool is registered on chain. Earlier notices said epoch 8. Rewards are paid in alpha, whose value changes and can fall. See [`mainnet/notices/2026-11-11-capture-the-flag.md`](https://github.com/urfoundation/sn/blob/main/mainnet/notices/2026-11-11-capture-the-flag.md).

## Current status

> [!WARNING]
> As of upstream sn `6ba0e1fc` (2026-11-28):
> - **Binding is open.** Upstream opened Top 200 binding on 2026-11-17 ([`mainnet/notices/2026-11-17-top200-binding-open.md`](https://github.com/urfoundation/sn/blob/main/mainnet/notices/2026-11-17-top200-binding-open.md)). The commitment oracle now copies each final commitment to chain 964 by itself.
> - **Runtime authority documents.** Mainnet writes need the reviewed fleet runtime authority document for the chain's runtime. Upstream publishes them in [`mainnet/fleet-runtime-authority/`](https://github.com/urfoundation/sn/tree/main/mainnet/fleet-runtime-authority/). Finney enacted runtime 602 at block 9,781,144 (2026-12-22); upstream published `runtime-602.json` with SHA-256 `6e68768296018c75a16f9ad10a5f2bc7932fff502ec3ba6a4da2825199020b20`. Use the document for the current chain runtime. Check the hash before you use it. A new runtime needs a document for that runtime; if your build predates the runtime, install a newer build, because a new document alone will not help.
> - **This fork carries the storage command and reviewed authority documents through runtime 602.** `provider fleet storage request|plan|apply` prepares the durable-volume declaration. `mainnet/fleet-runtime-authority/runtime-602.json` is the reviewed document for runtime 602 with the SHA-256 above (`runtime-600.json` and earlier documents stay published for historical chain states). This build admits runtimes 508 (`SubnetInfoRuntimeApi` version 4), 509, 600, 601 and 602 (`SubnetInfoRuntimeApi` version 5). Check your build before you rely on these features. Mainnet fleet writes and `fleet status` require an authority document that matches the current runtime. `fleet manifest` reads offline.
> - **One client per provider install.** The provider keeps one `.provider.key` per state directory, and every proxy slot on it signs with that key, so one install can bind one member. A box that needs more members runs one install per member, each with its own `URNETWORK_STATE_DIR`. Per-slot keys are a design idea, not built.
> - **Proxy slots count like any provider.** Upstream withdrew its [2026-11-19 notice](https://github.com/urfoundation/sn/blob/main/mainnet/notices/2026-11-19-proxy-slots-show-no-unit.md) on 2026-11-21 ([`mainnet/notices/2026-11-21-proxy-slots-count-again.md`](https://github.com/urfoundation/sn/blob/main/mainnet/notices/2026-11-21-proxy-slots-count-again.md)).

If any of this is a problem for you, stay in the pool. You lose nothing.
