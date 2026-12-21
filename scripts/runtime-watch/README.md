# Local Runtime Watcher

Small local watcher that checks two things on a timer and posts plain-text alerts to a Discord webhook:

1. **Chain runtime**: calls `state_getRuntimeVersion` over public Finney JSON-RPC (`https://entrypoint-finney.opentensor.ai:443`, falling back to `https://lite.chain.opentensor.ai`). On the first run it records the current `specVersion` and sends one startup message. On later runs it alerts whenever `specVersion` changes.
2. **Upstream authority documents**: lists `mainnet/fleet-runtime-authority/` on `urfoundation/sn` (`main`) via the GitHub contents API with `ETag` / `If-None-Match` (1 request returning `304` when nothing changed). When a new `runtime-<n>.json` file appears, it fetches the file, computes its SHA-256, and sends an alert with the hash and file link.

Python 3.8+ standard library only. No third-party packages.

## Webhook file setup

Store the Discord webhook URL in a mode `0600` file (default `~/.config/runtime-watch/webhook`, or set `RUNTIME_WATCH_WEBHOOK_FILE`):

```bash
install -d -m 0700 ~/.config/runtime-watch
umask 077
printf '%s\n' 'https://discord.com/api/webhooks/...' > ~/.config/runtime-watch/webhook
chmod 600 ~/.config/runtime-watch/webhook
```

The program refuses to run if the webhook file (or optional `github_token_file`) is not mode `0600`. The webhook URL is redacted from all logs, errors, and `--dry-run` output.

## Flags

- `--once` (default): run one check cycle and exit.
- `--dry-run`: run checks and print what would be sent (redacted), without posting to Discord or writing state.
- `--config FILE`: load optional JSON config overrides.
- `--self-test`: verify the webhook file is mode `0600` and the state directory is writable; sends nothing and makes no network requests.

## Exit codes

- `0`: success.
- `1`: a remote check (RPC or GitHub) or Discord webhook delivery failed. Failed deliveries are not marked as seen and will retry on the next run.
- `2`: configuration, CLI usage, secret file mode, or state path error (including `--self-test` failure).

## Optional JSON config

Pass `--config ~/.config/runtime-watch/config.json` to override any default:

```json
{
  "rpc_endpoints": [
    "https://entrypoint-finney.opentensor.ai:443",
    "https://lite.chain.opentensor.ai"
  ],
  "rpc_timeout_seconds": 10,
  "github_repo": "urfoundation/sn",
  "github_ref": "main",
  "github_path": "mainnet/fleet-runtime-authority",
  "github_token_file": null,
  "state_file": "~/.local/state/runtime-watch/state.json",
  "webhook_file": "~/.config/runtime-watch/webhook",
  "failure_alert_threshold": 6
}
```

Another public Finney endpoint used in this repo is `https://archive.chain.opentensor.ai`.

## Install with systemd --user

```bash
install -d -m 0755 ~/.local/bin ~/.config/systemd/user
install -m 0755 scripts/runtime-watch/runtime_watch.py ~/.local/bin/runtime_watch.py
install -m 0644 scripts/runtime-watch/runtime-watch.service ~/.config/systemd/user/
install -m 0644 scripts/runtime-watch/runtime-watch.timer ~/.config/systemd/user/

python3 -I ~/.local/bin/runtime_watch.py --self-test
systemctl --user daemon-reload
systemctl --user enable --now runtime-watch.timer
loginctl enable-linger "$USER"
```

Check timer status and logs:

```bash
systemctl --user list-timers runtime-watch.timer
journalctl --user -u runtime-watch.service -n 20 --no-pager
```

## Install with cron

```bash
install -d -m 0755 ~/.local/bin
install -m 0755 scripts/runtime-watch/runtime_watch.py ~/.local/bin/runtime_watch.py
python3 -I ~/.local/bin/runtime_watch.py --self-test
```

Add to `crontab -e`:

```cron
*/10 * * * * /usr/bin/python3 -I $HOME/.local/bin/runtime_watch.py --once
```

## Check intervals

The timer runs the watcher every 10 minutes, and each run checks the chain. The upstream documents are checked at most once per `docs_min_interval_seconds` (default 3600, one hour), so GitHub sees about one request an hour. Set the value in the config file to change it. The first run always checks both.
