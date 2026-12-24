# Capture diagnostics from a running provider

Capture a live provider before restarting it to preserve evidence of high memory or CPU use. For initial setup, see [Installation](https://github.com/full-bars/sn/wiki/Installation).

## Capture a bundle

1. Sign in as the user that runs the provider. On a multi-provider host, use the intended provider's own account without sudo.
2. Check the provider with `urnet-tools status`.
3. Run:

```sh
urnet-tools diag
```

4. Wait for the command to print the bundle directory. The provider keeps serving during the capture.
5. Read `summary.txt` in that directory first.

By default the capture is light and finishes in seconds. It takes grouped goroutine stacks, a heap profile as of the last garbage collection and text evidence. It does not force a garbage collection and takes no CPU profile.

```sh
urnet-tools diag --profile
```

Add `--profile` only when you need the deep capture. It forces one garbage collection before the heap profile and takes a 30 second CPU profile. On a large provider that costs real CPU.

| File | What it is |
| :--- | :--- |
| `summary.txt` | Health verdict, proxy counts, top error reasons, host facts and memory figures |
| `vitals.txt` | The last 24 hours of memory, open files, load and goroutines |
| `heap.pb.gz` | Heap profile. Open with `go tool pprof -sample_index=inuse_space heap.pb.gz` |
| `goroutine.txt` | Goroutine stacks, grouped with a count per stack |
| `cpu.pb.gz` | Only with `--profile` |
| `logs.txt` | Last 3000 log lines, from at most the last 8 MiB of a log file, credentials removed |
| `settings.txt` | Effective settings with their source, credentials removed |
| `metrics.txt` | One Prometheus metrics snapshot |
| `tool-notes.txt` | Where the tool collected its log lines |

The provider samples its vitals every 10 seconds and keeps about 24 hours of one-minute figures in `<state dir>/vitals/`, using at most about 2 MiB.

The bundle is under the provider's state directory in `diag/`. A capture needs at least 512 MiB free on that filesystem. The provider keeps at most five complete bundles. Before each capture, it removes older complete bundles to make room, and it does this before it checks free space. Copy any bundle you need to keep to a private place before you capture again.

The profiles can contain session tokens. Treat the entire bundle as a secret and do not post it publicly.

## Share a copy

```sh
urnet-tools diag --share
```

This also writes `<UTC timestamp>-share.tar.gz` next to the bundle. Tokens, keys, passwords (including proxy user names and passwords), webhook URLs and client ids are removed. This server's own addresses and host name are replaced with stand-ins. Proxy addresses stay visible. The heap profile, CPU profile and goroutine stacks are left out, because process memory cannot be scrubbed safely.

`urnet-docker diag` works the same inside a container.

## When the provider does not answer

If the control socket does not answer, or the provider is not running, `urnet-tools diag` collects what it can reach itself into `<state dir>/diag/<UTC timestamp>-stuck/`: recent logs, host facts, saved vitals and saved settings. The summary says what is missing. No signal is sent and nothing is restarted.

## Running it with sudo

The bundle belongs to the account that owns the state directory. A `sudo urnet-tools diag` therefore collects only what that account may read itself:

- It follows no symlink in the state directory or on a log path.
- It skips a log file that only root can read. The journal is still read.
- It writes only to a bundle in `<state dir>/diag`. If that directory is a symlink, a stuck-provider bundle goes to the working directory, and the output says why.

If your `provider.log`, or the state directory itself, is a symlink, run `diag` as the provider user.

## What you see and what to do when it fails

Run `urnet-tools diag` as the user that runs the provider. With `--profile` the capture takes about 40 seconds. On success, it prints `Diagnostic bundle:` followed by a path, then the memory use, the goroutine count and the file names. Read `summary.txt` in that directory first.

| Message | What to do |
| :--- | :--- |
| `not allowed to open the control socket` | The socket is owner-only. Run the command as the provider user or with `sudo`. |
| `did not answer its control socket` | You get a stuck-provider bundle. Check `urnet-tools status`. |
| `too old to know diag` | Run `urnet-tools update`, then `urnet-tools hotswap`, then run `diag` again. |
| `not enough free space` | Free space on the state filesystem, then run `diag` again. |
