# Known Flaky Tests

Some checks fail once and pass on a re-run. This page lists them.

A cause marked VERIFIED was reproduced on a test host. A cause marked UNVERIFIED is the best current idea and may be wrong.

## Re-run one test

```sh
go test ./miner/ -run '^TestApplyPprofModeOnOffAndMove$' -count=100
```

`-count=100` repeats the test 100 times, because a flake shows in the repeat and not in one run. Add `-race` to check for shared state between goroutines, and `-cpu=1,2,8` to change the scheduler. `taskset -c 0 go test ...` limits the run to one core, which models a small busy runner.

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
| `TestClientRegistrationBindingSurvivesCredentialHandoffFailure` in `clientauth` | Fails on CI on the build that moves the connect pin. `credential recovery rewrote original binding or skipped exact replay` | UNVERIFIED. 50 repeats pass on `main`, and the failing log shows many HTTP retry attempts inside the connect client, so the pin is the likely cause and not the test. | Open, under the pin bump change. Do not change the test for this failure. |
| `TestClientRegistrationRejectsChangedScopeAndBoundIdentity` in `clientauth` | Fails on the same build. `completed replay changed a bound server identity` | UNVERIFIED, same as the row above. | Open, under the pin bump change. |
| `TestProviderSlotFailedCredentialWriteDoesNotMintAgain` in `clientauth` | Fails on the same build. `registration requests = 1, want 4 replays of one operation` | UNVERIFIED, same as the row above. | Open, under the pin bump change. |
