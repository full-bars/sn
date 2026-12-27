# Chain Runtime Intake Workflow

Upstream `urfoundation/sn` publishes reviewed chain runtime authority documents under `mainnet/fleet-runtime-authority/runtime-<n>.json` together with `crv4` admission tables and tests. No chain runtime is adopted automatically: an authority document is a reviewed sign-off, so a person must inspect and merge every runtime update.

The scheduled workflow `.github/workflows/runtime-intake.yml` automates detection, digest verification, cherry-picking, tripwire checks, and testing in `full-bars/sn`. It opens one pull request per new runtime for human review and never commits or pushes to `main`.

## How the workflow runs

1. **Schedule and manual trigger.** Runs four times a day (`17 */6 * * *`) and supports `workflow_dispatch` with optional `dry_run` (boolean) and `runtime` (numeric spec version) inputs.
2. **Detect missing runtimes.** Fetches `urfoundation/sn` `main` (public, read-only) and compares `mainnet/fleet-runtime-authority/runtime-*.json` against `origin/main`.
3. **Skip duplicates.** Checks for an existing open pull request on `chore/runtime-<n>-intake` and skips that runtime if one is already open.
4. **Verify SHA-256.** Computes the SHA-256 of upstream `runtime-<n>.json` and compares it with the `Published` table row in upstream `mainnet/fleet-runtime-authority/README.md`. Refuses on any mismatch, missing row, conflicting row, or placeholder `PENDING_SHA256_*` digest (including `runtime_review_sha256` inside the JSON).
5. **Apply runtime commits and run tripwire.** Selects non-merge upstream commits for runtime `<n>` restricted to runtime admission and authority paths (`crv4/`, `mainnet/fleet-runtime-authority/`, `miner/FLEET-MAINNET-RUNTIME.md`, and validator runtime successor tests). Cherry-picks them with `-x` into an isolated worktree, verifies `go.mod` and `go.sum` are untouched, and runs `scripts/sync-tripwire.sh`. Any local `../quic-go` replacement, unpinned `v0.0.0` `quic-go` requirement, or forbidden extender-role commit (`f1f7ed05c6`, `e3cfcb0abb`, `39aecf4f86`, `8126b3cf4d`) fails the run.
6. **Build and test.** Runs `go build ./...`, `go test -count=1 ./crv4/...`, the validator runtime successor tests, the miner direct-slot/extender/fleet-runtime tests, and `mainnet/fleet-runtime-authority/check_test.py`.
7. **Propose one PR per runtime.** Pushes `chore/runtime-<n>-intake` and opens a pull request against `main` with a plain-English body listing the verified SHA-256, upstream head SHA, applied commits, test results, and a reminder that a human reviewer must approve and merge. The `needs-fleet-deploy` and `security` labels are never applied automatically.

## Security and permissions

- Uses only the default `GITHUB_TOKEN` (no extra secrets).
- Privilege separation across two jobs with top-level `permissions: {}`:
  - `prepare-and-test` runs with `contents: read`, `persist-credentials: false`, and no `GH_TOKEN` while building and testing upstream commits, then uploads verified git bundles and PR bodies as a short-lived artifact.
  - `propose-prs` runs with `contents: write` and `pull-requests: write`, re-checks `scripts/sync-tripwire.sh` without executing any upstream code, checks open PRs (failing closed on API errors), pushes `chore/runtime-<n>-intake`, and opens the pull request.
  - `report-failure` runs when either job fails. It has `issues: write` only. It opens an issue with the `ERROR:` lines and the run link, so a runtime that needs a manual port is not only a red run. It does not open a second issue while one with the same title is open.
- Never pushes to `main` or `master`, and never creates tags.
- Manual `workflow_dispatch` inputs are passed through environment variables rather than interpolated directly into shell commands, and `--runtime` is validated as digits only.
- Repository setting requirement: under `Settings > Actions > General > Workflow permissions`, enable **Allow GitHub Actions to create and approve pull requests** so `GITHUB_TOKEN` can open pull requests. Because pushes and pull requests created by `GITHUB_TOKEN` do not trigger other GitHub Actions workflows automatically, run any required status checks on the intake branch manually or via `workflow_dispatch` before merging.

## Local dry-run and fixture tests

Because GitHub Actions billing is off for private repositories, the workflow cannot execute on GitHub Actions runners until billing is enabled. Validate changes locally with the offline fixture suite and dry-run mode:

```bash
# Run deterministic offline fixture tests (no network)
python3 -m unittest -v scripts/test_runtime_intake.py

# Dry-run against a local upstream ref (no push, no PR)
bash scripts/runtime-intake.sh --base-ref origin/main --upstream-ref upstream/main --dry-run
```

## Follow-up for the three provider repositories

`urnetwork-3.23-fix`, `full-bars/meso-miner`, and `urfoundation/meso-miner` import `github.com/urfoundation/sn/crv4` instead of maintaining their own `crv4` admission tables or `mainnet/fleet-runtime-authority/` directory. After a runtime intake PR merges into `full-bars/sn` `main`:

1. Open a pin-bump PR in each of the three provider repositories updating `github.com/urfoundation/sn` to the merged `full-bars/sn` `main` commit (or the corresponding reviewed upstream `urfoundation/sn` commit).
2. Carry the required `replace` directives from `sn`'s `go.mod` when `go mod tidy` resolves transitive `urnetwork/*` module pins (`sdk`, `glog`, `goidenticons`, and commit-pinned `quic-go`), and never introduce a local `replace github.com/urnetwork/quic-go => ../quic-go`.
3. Add or update the provider fleet runtime test (`provider/fleet_runtime_<n>_test.go`) and run `go build ./...` plus the `provider` fleet runtime tests before merge.

See also [Bittensor Fleet](Bittensor-Fleet) and [CI and Release Process](CI-and-Release-Process).
