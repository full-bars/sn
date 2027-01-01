# Project Structure

`full-bars/sn` is a fork of `urfoundation/sn`, the code for the UR Subnet (Bittensor SN25). It builds one provider program, `./cli/miner`, which is also the subnet miner. It also holds the tools that manage that program (`urnet-tools` and `urnet-docker`) and the subnet code: smart contracts, validator software and chain tools. Most operators only need the first part.

This page lists the top-level folders, grouped by what they are for. The sibling pages [README](https://github.com/full-bars/sn#readme) and [FORK_CHANGES](https://github.com/full-bars/sn/blob/main/FORK_CHANGES.md) explain what the fork adds on top of upstream.

## Provider and operator tools

| Path | What it is |
|---|---|
| `cli/miner/` | Entry point of the provider program (`main.go`). The Docker image and the release archives ship this binary as `provider`. |
| `miner/` | The library behind `cli/miner/`: proxy handling, health checks, hot reload, hot swap, metrics and the control socket. It also holds the subnet miner code, the `provider fleet` commands and the mainnet fleet storage preparation (`miner/fleet_storage_unix.go`). Lifetime traffic and unique client counters are in `miner/lifetime_metrics.go`, `miner/lifetime_clients.go` and `miner/lifetime_journal.go`, and the provider-local observed address is published by `miner/provider_observed.go`. |
| `cmd/urnet-tools/` | Entry point of `urnet-tools`, the command line tool that starts, stops, updates and checks a provider. |
| `cmd/urnet-docker/` | Entry point of `urnet-docker`, the same kind of tool for providers that run in Docker containers. |
| `cmd/fake-provider/` | A stand-in provider used by the CI lifecycle tests. |
| `cmd/sp2/` | The SP-2 CRv4 conformance harness: commit-reveal v4 weight checks against a live subtensor chain, plus offline payload tooling. |
| `internal/urnettools/` | The code behind `urnet-tools` and `urnet-docker`, including the proxy heatmap renderers and grouped-cell popup hit testing. `proxy_doctor*.go` holds `proxy doctor`, its platform answers and its held-proxy tests. `extender_secrets.go` holds `extender secrets`. |
| `internal/` (other folders) | Small shared helpers: terminal drawing (`tui`), memory size lookup (`connectx`), crash-safe file writing and paths (`durable*`), and the Windows service and custody code (`winservice`, `wincustody`). |
| `diagnostics/` | Helpers that explain why something failed. |
| `docker/` | Scripts for the container image. `docker/miner/` holds the entrypoint and start scripts that the `Dockerfile` copies in. `docker/scripts/` holds the update, proxy and log helpers, the stable, nightly and JWT start scripts, and their tests. |
| `Dockerfile` | Builds the container image from `cli/miner/`, plus `urnet-tools` and `urnet-docker`. It is published as `:latest`. The `:miner` tag is an alias kept for one release (see [Miner Image](https://github.com/full-bars/sn/wiki/Miner-Image)). |
| `pelican/` | Egg file for the Pelican panel. |
| `monitoring/` | Prometheus and Grafana bundle for watching a fleet (see [Monitoring](https://github.com/full-bars/sn/wiki/Monitoring)). |
| `scripts/` | Installers and uninstallers for Linux, macOS, Windows, FreeBSD and OpenBSD, plus build and release check scripts. `scripts/compute-sn-tag.sh` computes the release tag and `scripts/pre-tag-check.sh` is the gate that runs before a tag. |
| `.github/scripts/` | The CI helpers. They include the installer, systemd, OpenRC, FreeBSD and distro smoke harnesses, the ClamAV scan, the churn soak helpers (`soak-growth.sh`, `soak_settled.py` and `check-churn-reload.py`) and the script that refreshes the Bittensor live numbers. |
| `deploy/` | A systemd unit for the provider, and the policy files for the test and main networks. |
| `fake-release-server/` | A built binary of the fake release server that the installer tests use. Its source is in `scripts/ci/fake-release-server/`. |
| `releases/` | Release notes. Draft the next sn body as `releases/next-<month>.md`, currently `releases/next-2026-12.md`; at tag time use `releases/<tag>.md`, which the release workflow reads. |

> [!NOTE]
> `cmd/provider/` and the `provider/` package were removed in commit `d79c04bf2`, which archived the relay. The provider entry point is now `cli/miner/` and its library is `miner/`. `Dockerfile.miner` was also removed, in commit `0d8c4604c`. `Dockerfile` is now the only image build. If a script or document still builds `./cmd/provider/` or tests `./provider/...`, switch it to the commands under [Build and test](#build-and-test).

### Files inside `miner/`

The package is large. These are the main files of the newer features.

| File in `miner/` | What it does |
|---|---|
| `cli_front.go` | The friendly front of the command line: help, command aliases such as `start`, and short usage errors that name the missing flags. |
| `cli_package_manager.go` | Finds a package-managed install, so `provider update` prints the package manager's command and leaves the binary alone. |
| `cli_degraded_duration.go` | Accepts `proxy remove-dead --degraded=<duration>`. |
| `control_socket.go`, `control_state.go` | The control socket and the saved settings, including the queue of changes made while the provider was stopped. |
| `control_claim_plan.go` | Claims the queue file by renaming it and plans the apply order, so each queued change is applied once. |
| `mem_shed.go` | The memory shed: a running-proxy cap that lowers under heap and host memory pressure. `shadow` (the default) only logs `[proxy][memshed]` lines. |
| `metrics_proxy_series.go`, `metrics_cache.go` | The per-proxy series limit (top earners by default) and the rendered-scrape cache for `/metrics`. |
| `live_transports.go` | Per-kind transport diagnostics and process-wide handshake counts in the control `traffic` reply, read by `urnet-tools top`. |
| `operator_feed.go` | The short in-memory feed of operator actions (trim, set, clear, shutdown) that `urnet-tools top` shows in Events, with secrets left out. |
| `cli_owner_unix.go`, `cli_owner_windows.go`, `cli_owner_other.go` | The state-folder ownership check and the fix command printed when another user owns it. |
| `proxy_identity_prune.go` | Drops the source tag and the H3 launch record of a proxy that left the pool. |
| `proxy_slot_udp.go` | The UDP of one proxy slot: when the proxy is checked, what the slot carries meanwhile and the retry schedule. The check itself is in `proxy_udp_check.go`. |
| `tls_hello.go` | The `tls-hello` setting. |
| `platform_auth.go` | The `platform-auth` setting and the check of the platform's servers. |
| `dns_settings.go` | The `dns-backup` setting: replay at startup and for one-shot commands. |
| `head_status.go`, `head_status_defaults.go` | `provider head-status` and its default chain endpoints. |
| `sn_wait.go` | The estimate of when a claim can open, for `provider claim` and `provider sn-status`. |
| `lifetime_metrics.go`, `lifetime_clients.go`, `lifetime_journal.go` | Lifetime traffic, unique client counts and their handoff between processes. |
| `state_store.go` | The provider's one database for machine state, `provider_state.db`. |
| `onchain/v2_get.go` | Reads of the public payout ledger, with retries. |
| `cpuwindow/` | The CPU split by class (`h3`, `h1`, `tls`, `proxy_dial`, `extender`, `contracts`, `gc`, `idle`, `other`) behind the `cpu_window` control request. |
| `extender_bytes_tally.go`, `extender_tally_corrupt.go` | The bytes each extender port relayed over the miner's lifetime, saved in `extender_bytes_tally.json`, and the move of a damaged file to `.corrupt`. |
| `port_mapping.go` | The router port mapping of the extender (UPnP, NAT-PMP or PCP) and the `Port mapping` row of `provider status` and `provider doctor`. |
| `exit_dns.go`, `miner_findings.go` | The exit DNS check of `provider doctor` and the running miner, and the findings that `provider status` shows. |
| `goroutine_dump.go`, `goroutine_dump_unix.go`, `goroutine_dump_other.go` | The bounded goroutine dump that `SIGUSR1` writes on Unix hosts. |
| `provide_control_default.go`, `provide_control_soak.go` | Who a provider slot serves. The soak variant is a CI build tag and is never shipped. |

In `internal/urnettools/`, the `top` pages are `top_page_flow*.go` (Lanes), `top_page_panel.go` (Gauges), `top_page_system.go` with `top_host.go` (Host) and `top_page_bytes_extender.go` (the extender block of Bytes), and `top_sample_clock.go` dates the graph samples. `pending_overrides_rejected.go` shows the refused queued changes in `status`, and `provider_state_read.go` reads saved settings while the provider is stopped. `walletsign/payee.go` picks the coldkey that pays an epoch.
## Inside `miner/`

This page stays at folder level, except here. `miner/` is one large Go package, so its files group by prefix. The table above names a few of them, and the rest are below.

| Files | What they hold |
|---|---|
| `cli_*.go` | The `provider` command front end: start, stop, status, setup, the service install, the package-manager override and the prompts. |
| `provider_*.go` | One slot's runtime: bringup, callbacks, billing, contract capture, close and launch, diagnostics and host memory. |
| `proxy_*.go` | The proxy pool: file and URL sources, admission, health, trimming, hot reload, per-proxy legs and the capability scan. |
| `p2p_source_policy.go` | The two control keys that guard frames on a direct peer-to-peer lane, and their counters. |
| `proxy_v6_pin_controller.go` | Decides per proxied slot whether its provider runs the IPv6 pin, from the proxy's own TCP verdict. |
| `proxy_udp_egress.go`, `h3_packet_conn.go` | A proxied slot's UDP gate, on the slot's own exit path, and the packet connection behind it. |
| `state_*.go` | The one persistent store for machine state (`provider_state.db`), with its schema, migrations and reconciliation. |
| `control_*.go` | The control socket, the audit record of what it ran, and the snapshot and resource reports. |
| `metrics_*.go` | The metrics listener and the provider, profit, resource and error counters behind `/metrics`. |
| `thrash_*.go` | The swap-thrash watchdog, its cap file and the supervised restart through exit 75. |
| `liveness_*.go` | The stall and self-exit watchdog. |
| `diag_*.go` | The diagnostics bundle and the disk checks behind it. |
| `baseline_*.go` | The baseline recorder: host readings, marks and the sampler that a comparison reads. |
| `hotswap_*.go` | The hot swap handoff, Unix and Windows. |
| `extender_*.go` | The extender role: budget, pacing, head start, handover, refusal tally and status detail. |
| `h3_*.go` | The HTTP/3 mode, its saved setting, the outage shed and the provider policy. |
| `claim_*.go`, `sn_*.go` | The SN25 claim daemons, their credentials and observation, and the chain reads behind `provider sn-status`. |
| `fleet_*.go` | The `provider fleet` commands, the mainnet runtime authority and fleet recovery. |
| `client_jwt_*.go` | The saved client JWT the hot restart hands over. |
| `fleet_auto.go` | The Top 200 auto-signing: the fleet binding check and the wallet pin check before the client key signs. Off with `--no-fleet-auto-sign` or `URNETWORK_FLEET_AUTO_SIGN=0`. |
| `swarm_*.go` | Wallet consent posts for the swarm account. |
| `system_audit*.go` | The startup system audit: host limits, disk and the warnings it prints. |
| `legacy_*.go` | Import of a legacy identity, its proof and its store. |
| `bandwidth/` | Per-flow counters, including the proxied `PacketDial` path. |

The remaining files are the provider runtime itself and its platform shims: `run.go` for the run loop, `auth_*.go` for sign-in backoff, `close_report_*.go` for the close report, `pressure_monitor*.go` for the resource-pressure monitor, `shmlog_*.go` for the RAM log and its trimming, `cmd_direct.go`, `cmd_logs.go` and `cmd_network_id.go` for those `provider` subcommands, and `dup_*.go` for the per-platform `dup2` shim.

## Subnet code

The subnet miner runs from the same code as the provider, so `miner/` and `cli/miner/` are listed above.

| Path | What it is |
|---|---|
| `evm/` | The Solidity contracts (coordinator, settlement, reserve sink) and their tests. |
| `stabi/` | Go bindings generated from the contracts. |
| `validator/`, `cli/validator/` | The subnet validator and its scoring. |
| `cli/` (other folders) | Command line programs: `snclaim` (claim payouts), `payoutroster`, `commitment-oracle` and `trail-probe`. |
| `chain/`, `crv4/`, `evmrpc/`, `ss58/`, `stctl/` | Talking to the Bittensor chain: calls, commit-reveal weights, RPC access, address encoding and a staking helper. |
| `ledger/`, `merkle/`, `payoutartifact/`, `payoutroster/` | Building and checking the per-epoch payout records. |
| `commitmentoracle/` | The commitment oracle for the mainnet. |
| `protocol/` | Shared data types for fleets, claims and evidence. |
| `clientauth/`, `hotkeyauth/`, `hotkeywallet/` | Sign-in and wallet consent with a Bittensor hotkey. |
| `walletsign/` | The local page behind `provider wallet sign` and the status check behind `provider wallet status`. The miner (`miner/wallet_sign_cmd.go`) uses it to sign the network wallet consent. |
| `operatorlist/`, `operators.yml` | The list of network operators and how it is refreshed. |
| `nativefee/` | Checks fee data with an independently pinned verifier. |
| `api/`, `price.yml` | The competition and price settings. |
| `mainnet/` | Mainnet launch code and the launch records. `mainnet/fleet-runtime-authority/` holds the reviewed fleet runtime authority documents, their published SHA-256 values and the read-only `check.py`, and `mainnet/OWNER-CUSTODY-PREPARATION.md` covers owner custody. |
| `sim-testnet/`, `rehearsal/` | The simulated test network and the rehearsal tests. |
| `tools/`, `third_party/`, `testdata/` | Small tools, vendored code and test data. |
| `seed/`, `iterations/` | Design notes: incentives and verifier ideas, and a proposal for top-level miners. |

## Documents

| Path | What it is |
|---|---|
| `README.md` | Start here: install and run a provider, and the subnet overview. |
| `CHANGELOG.md` | What changed in each release. |
| `FORK_CHANGES.md` | What this fork changes compared with upstream. |
| `WHITEPAPER.md`, `VALIDATOR.md` | The subnet specification and the validator check protocol. |
| `SUBTENSOR-COMPATIBILITY.md` | Notes on Subtensor compatibility. |
| `docs/` | The operator guides, including this page. A workflow copies `docs/*.md` to the GitHub wiki. |
| `docs/design/` | Design records and plans, such as the implementation plan and the comparison with other subnets. |
| `docs/archive/` | Older plans and status notes kept for history, such as the version 2 documents. |
| `docs/spec/` | Formal specifications and JSON schemas. |
| `diagrams/` | Diagrams used by the README. |

## Automation

`.github/workflows/` holds the build, release, test, security scan and wiki sync workflows. See [CI and Release Process](https://github.com/full-bars/sn/wiki/CI-and-Release-Process). `.githooks/commit-msg` rejects attribution trailers, so enable it with `git config core.hooksPath .githooks` before you commit here.

## Build and test

Build the provider and the two tools for this machine:

```sh
go build -trimpath -o provider_bin ./cli/miner/
go build -trimpath -o urnet_tools_bin ./cmd/urnet-tools/
go build -trimpath -o urnet_docker_bin ./cmd/urnet-docker/
```

Run the tests with the same scope as CI:

```sh
go test -short -timeout 900s ./miner/... ./internal/urnettools/... ./cli/... ./cmd/...
```

A check that fails once and passes on a re-run is a flaky test. [Known Flaky Tests](https://github.com/full-bars/sn/wiki/Known-Flaky-Tests) lists them, the cause where it is known, and how to re-run one.

Static checks, with the same scope as CI:

```sh
go vet ./miner/... ./cli/... ./cmd/...
gofmt -l miner/ cli/ cmd/ internal/   # prints nothing when clean
```

Build the container image:

```sh
docker build --build-arg TARGETARCH=amd64 --build-arg VERSION=YOUR_TAG -t ghcr.io/full-bars/sn:latest .
```
