# Known Flaky Tests

Some checks fail once and pass on a re-run. This page lists them.

A cause marked VERIFIED was reproduced on a test host. A cause marked UNVERIFIED is the best current idea and may be wrong.

## Re-run one test

```sh
go test ./miner/ -run '^TestApplyPprofModeOnOffAndMove$' -count=100
```

`-count=100` repeats the test 100 times, because a flake shows in the repeat and not in one run. Add `-race` to check for shared state between goroutines, and `-cpu=1,2,8` to change the scheduler. `taskset -c 0 go test ...` limits the run to one core, which models a small busy runner.

## Tests that fail under the race detector

The miner race job in CI selects tests whose names match `Test.*(Proxy|Budget|Concurrent|State)`. The state-directory proxy test below matches that filter. The other tests in this section fall outside that race job. The first five tests passed three runs in a row without `-race` on WSL2 on 2026-12-09.

| Test in `miner` | Command that shows it | What you see | Cause |
| --- | --- | --- | --- |
| `TestResourceConfigWarningsCostDoesNotGrowWithThePool` | `go test ./miner/ -race -run '^TestResourceConfigWarningsCostDoesNotGrowWithThePool$' -count=100` | `warnings allocate per proxy` or `allocations per check`, in every run | VERIFIED. The test counts memory allocations against a fixed limit, and the race detector build exceeds it. The same 100 runs pass without `-race`. |
| `TestProviderBringUpCapsPerSlotControlWarnings` | `go test ./miner/ -race -run '^TestProviderBringUpCapsPerSlotControlWarnings$' -count=100` | `WARNING: DATA RACE`, about once in 100 runs | VERIFIED, test only. The cleanup restores the log writer while a bring-up goroutine of the test still writes to it. |
| `TestIncidentCaptureDoesNotWaitOnAStuckNote` and `TestIncidentCaptureAbandonsAStuckWriter` | `go test ./miner/ -race -run '^TestIncidentCapture' -count=3` | `WARNING: DATA RACE` | VERIFIED, test only. The cleanup restores the capture settings while the abandoned writer goroutine still reads them. |
| `TestContainerExecStopsBeforeTeardownWhenALateRefusalIsUnjournaled` | `go test ./miner/ -race -run '^TestContainerExecStopsBeforeTeardown' -count=3` | `WARNING: DATA RACE` | VERIFIED, test only. The cleanup restores the retry interval while the goroutine that retries the journal still reads it. |
| `TestLegacyImportUnreachableApiStopsHammering` | On main `15067d032f`, run `go test -race ./miner -run '^TestLegacyImportUnreachableApiStopsHammering$' -count=8`. On release head `e5467e68c8`, use `-count=6`. | It failed 4 of 8 runs on main and 3 of 6 on the release head. The log showed `refresh_unavailable` while the test expected `left for the next start (api_unreachable)`. A CI rerun passed. | The cause is UNVERIFIED. A fix is planned on its own branch after the release. |
| `TestContainerExecAbortsWhenTeardownRefusalCannotBeJournaled` | Run `go test -race ./miner -run '^TestContainerExecAbortsWhenTeardownRefusalCannotBeJournaled$' -count=10` to repeat the test in isolation. | The recorded runs include a data race in `miner/extender_refusal_pending.go`. It failed once in a whole-package run, once in 5 isolated reruns on the release follow-up tree and in none of 5 isolated reruns on main. | As in the late-refusal test above, a background goroutine reads a test override while cleanup restores it. Here the override is the journal rename function. The exact trigger is UNVERIFIED. |

## Tests that fail under load

| Test in `miner` | Command | What you see | Cause |
| --- | --- | --- | --- |
| `TestProfilingServesEndpoints` | `go test ./miner/ -run '^TestProfilingServesEndpoints$' -count=3` | Failed in a run of the whole package, and passes alone | UNVERIFIED. Load on the host is the likely cause. The test asks for a free port, so a fixed port clash is unlikely. |
| `TestMinerStateDirectoryProxyCommandsStaySelected` | Run `go test -race -timeout 500s ./miner -run 'Proxy\|UDP\|HeadStatus\|Slot\|Fleet'` for the broader group. Run `go test -race ./miner -run '^TestMinerStateDirectoryProxyCommandsStaySelected$' -count=3` for the isolated test. | It failed once in the loaded 500 s run and passed 3 of 3 runs alone. | The cause is UNVERIFIED. |

## Run the suite with a private TMPDIR

`TestProductionBootstrapCommittedProtectedStatePath` in `validator` fails with `protected physical control committed prefix state has an unprotected or differently owned ancestor` when `TMPDIR` is a shared directory such as `/tmp`. This is by design: the test proves that the state path check refuses a root under a world writable parent. Give the run a private directory:

```sh
mkdir -p "$HOME/private-run" && chmod 700 "$HOME/private-run" && TMPDIR="$HOME/private-run" go test ./validator/
```

CI sets a private `TMPDIR` for the test jobs, so this only bites a local run.

## The list

| Test | What you see | Cause | Status |
| --- | --- | --- | --- |
| `TestApplyPprofModeOnOffAndMove` in `miner` | `the diagnostics listener did not bind` after 10s | VERIFIED, fixed port. The last step asks for the default diagnostics port 127.0.0.1:6060. The code falls back to a free port only after its 90s retry window ends, and the test waits 10s. Another process on the host that holds 6060 makes the test fail every time. | Fixed in `0b6ae5ff17`. The retry window is a variable now and the test sets it to zero, so the fallback runs at once. |
| `TestProductionAuthenticationRunReleaseInvalidApiKeepsObservation` in `validator` | The test sat for 8m33s, then the package hit its 10m timeout and the whole test shard failed | UNVERIFIED. The release run stalled inside the connect platform transport: repeated h3 dials to a closed port and workers waiting on the h3 gate. It does not reproduce on a test host, where the test takes about 10s. | Open. The run now has a 2 minute bound, so a stall fails this test only and the rest of the shard still runs (`8cf3d2854b`). |
| `miner durable registration (provide --allow-client-registration)` job in `windows-lifecycle.yml` | The job fails after 240s with `credential present: True, record present: False`, while the provider serves traffic | VERIFIED, shared account state. When the network refuses the versioned client creation for its client allowance, registration falls back to the legacy provide-intent mint. That fallback removes `.provider.jwt.registration` and publishes `.provider.jwt.registration.existing`, which is also a completed registration. The job waited for the first file only. | Fixed in `49c1dcb0c3`. The job accepts either custody file and prints the one it saw. |
| `TestClientRegistrationBindingSurvivesCredentialHandoffFailure`, `TestClientRegistrationRejectsChangedScopeAndBoundIdentity` and `TestProviderSlotFailedCredentialWriteDoesNotMintAgain` in `clientauth` | Failed on the build that moved the connect and sdk pins | VERIFIED, test assumption. The new sdk answers a retry of a completed registration from its stored reply and sends no second request. The tests expected a second request. | Fixed in `17dc4b40c5`. |
