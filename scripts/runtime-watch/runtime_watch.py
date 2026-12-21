#!/usr/bin/env python3
"""Local Bittensor runtime watcher with Discord webhook alerts.

Polls public Finney JSON-RPC endpoints for state_getRuntimeVersion and checks
the urfoundation/sn fleet-runtime-authority directory via the GitHub contents
API (using ETag/If-None-Match). Sends plain-text alerts to a Discord webhook
read from a mode-0600 file.

Standard library only. Python 3.8+ compatible.
"""

from __future__ import annotations

import argparse
import base64
import hashlib
import json
import os
import re
import stat
import sys
import tempfile
import time
import urllib.error
import urllib.parse
import urllib.request
from typing import Any, Callable, Dict, List, Optional, Sequence, Tuple

EXIT_OK = 0
EXIT_RUNTIME_ERROR = 1
EXIT_CONFIG_ERROR = 2

DEFAULT_RPC_ENDPOINTS = [
    "https://entrypoint-finney.opentensor.ai:443",
    "https://lite.chain.opentensor.ai",
]
DEFAULT_RPC_TIMEOUT = 10.0
DEFAULT_GITHUB_REPO = "urfoundation/sn"
DEFAULT_GITHUB_REF = "main"
DEFAULT_GITHUB_PATH = "mainnet/fleet-runtime-authority"
DEFAULT_GITHUB_API_BASE = "https://api.github.com"
DEFAULT_GITHUB_TIMEOUT = 15.0
DEFAULT_DOCS_MIN_INTERVAL = 3600.0
DEFAULT_DISCORD_TIMEOUT = 15.0
DEFAULT_DISCORD_MAX_RETRIES = 3
DEFAULT_FAILURE_ALERT_THRESHOLD = 6
DEFAULT_USER_AGENT = "runtime-watch/1.0"
MAX_DISCORD_CONTENT = 1900
MAX_RETRY_AFTER_SECONDS = 60.0
MAX_RESPONSE_BYTES = 2 * 1024 * 1024

CHAIN_REMINDER = (
    "the provider fleet commands need the matching authority document "
    "and a release built against it"
)

RUNTIME_DOC_RE = re.compile(r"^runtime-([0-9]+)\.json$")
DISCORD_WEBHOOK_RE = re.compile(
    r"https?://[^/\s]*discord(?:app)?\.com/api(?:/v[0-9]+)?/webhooks/[^\s\"'<>]+",
    re.IGNORECASE,
)


class ConfigError(Exception):
    """Raised for invalid configuration, secret file mode, or state path errors."""


class CheckError(Exception):
    """Raised when a remote check or webhook post fails."""


class SecretRedactor:
    """Redacts known secrets and Discord webhook URLs from text."""

    def __init__(self, secrets: Optional[Sequence[str]] = None) -> None:
        self._secrets = []  # type: List[str]
        if secrets:
            for item in secrets:
                self.add(item)

    def add(self, secret: Optional[str]) -> None:
        if not secret:
            return
        cleaned = secret.strip()
        if not cleaned:
            return
        if cleaned not in self._secrets:
            self._secrets.append(cleaned)
        parsed = urllib.parse.urlsplit(cleaned)
        if parsed.path and "/webhooks/" in parsed.path:
            tail = parsed.path.split("/webhooks/", 1)[1]
            if tail and tail not in self._secrets:
                self._secrets.append(tail)
            parts = [p for p in tail.split("/") if p]
            if len(parts) >= 2 and parts[1] not in self._secrets:
                self._secrets.append(parts[1])

    def redact(self, text: str) -> str:
        result = DISCORD_WEBHOOK_RE.sub("[REDACTED_WEBHOOK]", text)
        for secret in sorted(self._secrets, key=len, reverse=True):
            result = result.replace(secret, "[REDACTED]")
        return result


def default_state_file() -> str:
    xdg = os.environ.get("XDG_STATE_HOME", "").strip()
    base = os.path.expanduser(xdg) if xdg else os.path.expanduser("~/.local/state")
    return os.path.join(base, "runtime-watch", "state.json")


def default_webhook_file() -> str:
    env_path = os.environ.get("RUNTIME_WATCH_WEBHOOK_FILE", "").strip()
    if env_path:
        return os.path.expanduser(env_path)
    return os.path.expanduser("~/.config/runtime-watch/webhook")


def default_config() -> Dict[str, Any]:
    return {
        "rpc_endpoints": list(DEFAULT_RPC_ENDPOINTS),
        "rpc_timeout_seconds": DEFAULT_RPC_TIMEOUT,
        "github_repo": DEFAULT_GITHUB_REPO,
        "github_ref": DEFAULT_GITHUB_REF,
        "github_path": DEFAULT_GITHUB_PATH,
        "github_api_base": DEFAULT_GITHUB_API_BASE,
        "github_token_file": None,
        "github_timeout_seconds": DEFAULT_GITHUB_TIMEOUT,
        "docs_min_interval_seconds": DEFAULT_DOCS_MIN_INTERVAL,
        "state_file": default_state_file(),
        "webhook_file": default_webhook_file(),
        "discord_timeout_seconds": DEFAULT_DISCORD_TIMEOUT,
        "discord_max_retries": DEFAULT_DISCORD_MAX_RETRIES,
        "failure_alert_threshold": DEFAULT_FAILURE_ALERT_THRESHOLD,
        "user_agent": DEFAULT_USER_AGENT,
    }


def load_config(config_path: Optional[str]) -> Dict[str, Any]:
    cfg = default_config()
    if config_path is not None:
        expanded = os.path.expanduser(config_path)
        try:
            with open(expanded, "r", encoding="utf-8") as fh:
                raw = json.load(fh)
        except OSError as exc:
            raise ConfigError(
                "cannot read config file {}: {}".format(expanded, exc)
            ) from exc
        except ValueError as exc:
            raise ConfigError(
                "invalid JSON in config file {}: {}".format(expanded, exc)
            ) from exc
        if not isinstance(raw, dict):
            raise ConfigError("config file {} must contain a JSON object".format(expanded))
        unknown = sorted(set(raw.keys()) - set(cfg.keys()))
        if unknown:
            raise ConfigError("unknown config keys: {}".format(", ".join(unknown)))
        cfg.update(raw)

    env_webhook = os.environ.get("RUNTIME_WATCH_WEBHOOK_FILE", "").strip()
    if env_webhook:
        cfg["webhook_file"] = os.path.expanduser(env_webhook)
    else:
        cfg["webhook_file"] = os.path.expanduser(str(cfg["webhook_file"]))

    cfg["state_file"] = os.path.expanduser(str(cfg["state_file"]))
    if cfg["github_token_file"] is not None:
        token_path = str(cfg["github_token_file"]).strip()
        cfg["github_token_file"] = os.path.expanduser(token_path) if token_path else None

    _validate_config(cfg)
    return cfg


def _validate_config(cfg: Dict[str, Any]) -> None:
    endpoints = cfg.get("rpc_endpoints")
    if (
        not isinstance(endpoints, list)
        or not endpoints
        or not all(isinstance(u, str) and u.strip() for u in endpoints)
    ):
        raise ConfigError("rpc_endpoints must be a non-empty list of URLs")
    cfg["rpc_endpoints"] = [u.strip() for u in endpoints]

    for key in ("rpc_timeout_seconds", "github_timeout_seconds", "discord_timeout_seconds"):
        val = cfg.get(key)
        if isinstance(val, bool) or not isinstance(val, (int, float)) or val <= 0:
            raise ConfigError("{} must be a positive number".format(key))
        cfg[key] = float(val)

    for key in ("discord_max_retries",):
        val = cfg.get(key)
        if isinstance(val, bool) or not isinstance(val, int) or val < 0:
            raise ConfigError("{} must be a non-negative integer".format(key))

    threshold = cfg.get("failure_alert_threshold")
    if isinstance(threshold, bool) or not isinstance(threshold, int) or threshold < 1:
        raise ConfigError("failure_alert_threshold must be an integer >= 1")

    for key in ("github_repo", "github_ref", "github_path", "github_api_base", "user_agent"):
        val = cfg.get(key)
        if not isinstance(val, str) or not val.strip():
            raise ConfigError("{} must be a non-empty string".format(key))
        cfg[key] = val.strip()
    cfg["github_api_base"] = cfg["github_api_base"].rstrip("/")
    cfg["github_path"] = cfg["github_path"].strip("/")


def read_secret_file(path: str, label: str) -> str:
    """Read a secret from a file that must be a regular file with mode 0600."""
    try:
        st = os.stat(path)
    except OSError as exc:
        raise ConfigError("cannot stat {} file {}: {}".format(label, path, exc)) from exc

    if not stat.S_ISREG(st.st_mode):
        raise ConfigError("{} file {} must be a regular file".format(label, path))

    mode = stat.S_IMODE(st.st_mode)
    if mode != 0o600:
        raise ConfigError(
            "{} file {} has mode {:04o}; must be 0600 (run: chmod 600 {})".format(
                label, path, mode, path
            )
        )

    try:
        with open(path, "r", encoding="utf-8") as fh:
            value = fh.read().strip()
    except OSError as exc:
        raise ConfigError("cannot read {} file {}: {}".format(label, path, exc)) from exc

    if not value:
        raise ConfigError("{} file {} is empty".format(label, path))
    return value


def validate_webhook_url(url: str) -> str:
    parsed = urllib.parse.urlsplit(url)
    host = (parsed.hostname or "").lower()
    if parsed.scheme == "https" and host:
        return url
    if parsed.scheme == "http" and host in ("127.0.0.1", "localhost", "::1"):
        return url
    raise ConfigError("webhook URL must use https:// (or http://localhost for local tests)")


def load_webhook_url(path: str, redactor: SecretRedactor) -> str:
    url = read_secret_file(path, "webhook")
    redactor.add(url)
    return validate_webhook_url(url)


def load_github_token(path: Optional[str], redactor: SecretRedactor) -> Optional[str]:
    if not path:
        return None
    token = read_secret_file(path, "github token")
    redactor.add(token)
    return token


def empty_state() -> Dict[str, Any]:
    return {
        "schema_version": 1,
        "initialized": False,
        "last_spec_version": None,
        "last_rpc_endpoint": None,
        "docs_initialized": False,
        "docs_etag": None,
        "docs_checked_at": None,
        "seen_docs": [],
        "checks": {
            "chain": {
                "consecutive_failures": 0,
                "failure_alerted": False,
                "last_error": None,
            },
            "docs": {
                "consecutive_failures": 0,
                "failure_alerted": False,
                "last_error": None,
            },
        },
        "updated_at": None,
    }


def load_state(path: str) -> Dict[str, Any]:
    state = empty_state()
    if not os.path.exists(path):
        return state
    try:
        with open(path, "r", encoding="utf-8") as fh:
            raw = json.load(fh)
    except OSError as exc:
        raise ConfigError("cannot read state file {}: {}".format(path, exc)) from exc
    except ValueError as exc:
        raise ConfigError("invalid JSON in state file {}: {}".format(path, exc)) from exc
    if not isinstance(raw, dict):
        raise ConfigError("state file {} must contain a JSON object".format(path))

    for key in (
        "initialized",
        "last_spec_version",
        "last_rpc_endpoint",
        "docs_initialized",
        "docs_etag",
        "docs_checked_at",
        "updated_at",
    ):
        if key in raw:
            state[key] = raw[key]

    seen_docs = raw.get("seen_docs")
    if isinstance(seen_docs, list):
        state["seen_docs"] = [str(x) for x in seen_docs]

    raw_checks = raw.get("checks")
    if isinstance(raw_checks, dict):
        for name in ("chain", "docs"):
            entry = raw_checks.get(name)
            if isinstance(entry, dict):
                cf = entry.get("consecutive_failures", 0)
                fa = entry.get("failure_alerted", False)
                le = entry.get("last_error")
                state["checks"][name] = {
                    "consecutive_failures": int(cf) if isinstance(cf, int) and not isinstance(cf, bool) else 0,
                    "failure_alerted": bool(fa),
                    "last_error": str(le) if le is not None else None,
                }
    return state


def save_state_atomic(path: str, state: Dict[str, Any], now_fn: Callable[[], float]) -> None:
    parent = os.path.dirname(os.path.abspath(path))
    try:
        os.makedirs(parent, mode=0o700, exist_ok=True)
    except OSError as exc:
        raise ConfigError("cannot create state directory {}: {}".format(parent, exc)) from exc

    state["updated_at"] = int(now_fn())
    payload = json.dumps(state, indent=2, sort_keys=True) + "\n"

    tmp_path = None
    try:
        fd, tmp_path = tempfile.mkstemp(prefix=".state.", suffix=".tmp", dir=parent)
        fd_owned = True
        try:
            os.fchmod(fd, 0o600)
            fh = os.fdopen(fd, "w", encoding="utf-8")
            fd_owned = False
            with fh:
                fh.write(payload)
                fh.flush()
                os.fsync(fh.fileno())
        except Exception:
            if fd_owned:
                try:
                    os.close(fd)
                except OSError:
                    pass
            raise
        os.replace(tmp_path, path)
        tmp_path = None
    except OSError as exc:
        raise ConfigError("cannot write state file {}: {}".format(path, exc)) from exc
    finally:
        if tmp_path is not None:
            try:
                os.unlink(tmp_path)
            except OSError:
                pass


def check_state_dir_writable(state_file: str) -> None:
    parent = os.path.dirname(os.path.abspath(state_file))
    try:
        os.makedirs(parent, mode=0o700, exist_ok=True)
    except OSError as exc:
        raise ConfigError("state directory {} is not creatable: {}".format(parent, exc)) from exc

    tmp_path = None
    try:
        fd, tmp_path = tempfile.mkstemp(prefix=".selftest.", suffix=".tmp", dir=parent)
        os.close(fd)
    except OSError as exc:
        raise ConfigError("state directory {} is not writable: {}".format(parent, exc)) from exc
    finally:
        if tmp_path is not None:
            try:
                os.unlink(tmp_path)
            except OSError:
                pass


def read_limited(resp: Any, limit: int = MAX_RESPONSE_BYTES) -> bytes:
    data = resp.read(limit + 1)
    if len(data) > limit:
        raise CheckError("response exceeded {} byte limit".format(limit))
    return data


def fetch_chain_runtime(
    endpoints: Sequence[str],
    timeout: float,
    user_agent: str,
    redactor: SecretRedactor,
) -> Tuple[int, str]:
    """Query state_getRuntimeVersion across endpoints until one succeeds."""
    errors = []  # type: List[str]
    body = json.dumps(
        {"jsonrpc": "2.0", "id": 1, "method": "state_getRuntimeVersion", "params": []}
    ).encode("utf-8")

    for url in endpoints:
        req = urllib.request.Request(
            url,
            data=body,
            headers={
                "Content-Type": "application/json",
                "User-Agent": user_agent,
            },
            method="POST",
        )
        try:
            with urllib.request.urlopen(req, timeout=timeout) as resp:
                raw = read_limited(resp)
            reply = json.loads(raw.decode("utf-8"))
        except urllib.error.HTTPError as exc:
            try:
                errors.append("{}: HTTP {} {}".format(url, exc.code, redactor.redact(str(exc.reason))))
            finally:
                exc.close()
            continue
        except Exception as exc:
            errors.append("{}: {}".format(url, redactor.redact(str(exc))))
            continue

        if not isinstance(reply, dict):
            errors.append("{}: non-object JSON-RPC reply".format(url))
            continue
        if reply.get("error") is not None:
            errors.append("{}: RPC error {}".format(url, redactor.redact(str(reply["error"]))))
            continue
        result = reply.get("result")
        if not isinstance(result, dict):
            errors.append("{}: missing result object".format(url))
            continue
        spec_version = result.get("specVersion")
        if isinstance(spec_version, bool) or not isinstance(spec_version, int):
            errors.append("{}: invalid specVersion {!r}".format(url, spec_version))
            continue
        return spec_version, url

    raise CheckError("all RPC endpoints failed: {}".format("; ".join(errors)))


def list_runtime_docs(
    cfg: Dict[str, Any],
    etag: Optional[str],
    github_token: Optional[str],
    redactor: SecretRedactor,
) -> Tuple[bool, Optional[str], List[Tuple[int, str]]]:
    """List runtime-<n>.json files in the configured GitHub directory.

    Returns (not_modified, new_etag, [(runtime_num, filename), ...]).
    """
    query = urllib.parse.urlencode({"ref": cfg["github_ref"]})
    url = "{}/repos/{}/contents/{}?{}".format(
        cfg["github_api_base"],
        cfg["github_repo"],
        cfg["github_path"],
        query,
    )
    headers = {
        "Accept": "application/vnd.github+json",
        "User-Agent": cfg["user_agent"],
    }
    if etag:
        headers["If-None-Match"] = etag
    if github_token:
        headers["Authorization"] = "Bearer {}".format(github_token)

    req = urllib.request.Request(url, headers=headers, method="GET")
    try:
        with urllib.request.urlopen(req, timeout=cfg["github_timeout_seconds"]) as resp:
            new_etag = resp.headers.get("ETag")
            raw = read_limited(resp)
    except urllib.error.HTTPError as exc:
        try:
            if exc.code == 304:
                return True, etag, []
            raise CheckError(
                "GitHub contents API failed with HTTP {}: {}".format(
                    exc.code, redactor.redact(str(exc.reason))
                )
            ) from exc
        finally:
            exc.close()
    except Exception as exc:
        raise CheckError(
            "GitHub contents API request failed: {}".format(redactor.redact(str(exc)))
        ) from exc

    try:
        entries = json.loads(raw.decode("utf-8"))
    except ValueError as exc:
        raise CheckError("GitHub contents API returned invalid JSON") from exc

    if not isinstance(entries, list):
        raise CheckError("GitHub contents API did not return a directory listing")

    docs = []  # type: List[Tuple[int, str]]
    for entry in entries:
        if not isinstance(entry, dict):
            continue
        if entry.get("type") != "file":
            continue
        name = entry.get("name")
        if not isinstance(name, str):
            continue
        match = RUNTIME_DOC_RE.match(name)
        if match:
            docs.append((int(match.group(1)), name))

    docs.sort(key=lambda item: (item[0], item[1]))
    return False, new_etag, docs


def fetch_runtime_doc_sha256(
    cfg: Dict[str, Any],
    filename: str,
    github_token: Optional[str],
    redactor: SecretRedactor,
) -> str:
    """Fetch a single runtime document from GitHub contents API and return its SHA-256."""
    query = urllib.parse.urlencode({"ref": cfg["github_ref"]})
    url = "{}/repos/{}/contents/{}/{}?{}".format(
        cfg["github_api_base"],
        cfg["github_repo"],
        cfg["github_path"],
        urllib.parse.quote(filename, safe=""),
        query,
    )
    headers = {
        "Accept": "application/vnd.github.raw+json",
        "User-Agent": cfg["user_agent"],
    }
    if github_token:
        headers["Authorization"] = "Bearer {}".format(github_token)

    req = urllib.request.Request(url, headers=headers, method="GET")
    try:
        with urllib.request.urlopen(req, timeout=cfg["github_timeout_seconds"]) as resp:
            content_type = resp.headers.get("Content-Type", "")
            raw = read_limited(resp)
    except urllib.error.HTTPError as exc:
        try:
            raise CheckError(
                "GitHub fetch for {} failed with HTTP {}: {}".format(
                    filename, exc.code, redactor.redact(str(exc.reason))
                )
            ) from exc
        finally:
            exc.close()
    except Exception as exc:
        raise CheckError(
            "GitHub fetch for {} failed: {}".format(filename, redactor.redact(str(exc)))
        ) from exc

    data = raw
    if "application/vnd.github+json" in content_type:
        try:
            meta = json.loads(raw.decode("utf-8"))
            if isinstance(meta, dict) and meta.get("encoding") == "base64" and isinstance(meta.get("content"), str):
                data = base64.b64decode(meta["content"])
        except Exception as exc:
            raise CheckError("cannot decode base64 content for {}".format(filename)) from exc

    return hashlib.sha256(data).hexdigest()


def truncate_content(content: str, limit: int = MAX_DISCORD_CONTENT) -> str:
    if len(content) <= limit:
        return content
    return content[: limit - 3] + "..."


def parse_retry_after(headers: Any, body: bytes) -> float:
    raw_header = headers.get("Retry-After") if headers is not None else None
    if raw_header is not None:
        try:
            val = float(str(raw_header).strip())
            if val > 0:
                return min(val, MAX_RETRY_AFTER_SECONDS)
        except ValueError:
            pass
    if body:
        try:
            parsed = json.loads(body.decode("utf-8"))
            if isinstance(parsed, dict) and parsed.get("retry_after") is not None:
                val = float(parsed["retry_after"])
                if val > 0:
                    return min(val, MAX_RETRY_AFTER_SECONDS)
        except Exception:
            pass
    return 1.0


def post_discord(
    webhook_url: str,
    content: str,
    timeout: float,
    max_retries: int,
    user_agent: str,
    redactor: SecretRedactor,
    dry_run: bool = False,
    sleep_fn: Callable[[float], None] = time.sleep,
    out_stream: Any = None,
) -> None:
    """Send a plain-text message to Discord, retrying on HTTP 429."""
    safe_content = truncate_content(redactor.redact(content))
    payload = {
        "content": safe_content,
        "allowed_mentions": {"parse": []},
    }
    encoded = json.dumps(payload).encode("utf-8")

    if dry_run:
        target = out_stream if out_stream is not None else sys.stdout
        target.write("[dry-run] Discord message: {}\n".format(safe_content))
        return

    attempts = max_retries + 1
    for attempt in range(attempts):
        req = urllib.request.Request(
            webhook_url,
            data=encoded,
            headers={
                "Content-Type": "application/json",
                "User-Agent": user_agent,
            },
            method="POST",
        )
        try:
            with urllib.request.urlopen(req, timeout=timeout) as resp:
                status = getattr(resp, "status", 200)
                if 200 <= status < 300:
                    return
                raise CheckError("Discord webhook returned unexpected HTTP {}".format(status))
        except urllib.error.HTTPError as exc:
            err_body = b""
            code = exc.code
            headers = exc.headers
            try:
                err_body = exc.read()
            except Exception:
                pass
            finally:
                exc.close()
            if code == 429 and attempt < attempts - 1:
                delay = parse_retry_after(headers, err_body)
                sleep_fn(delay)
                continue
            raise CheckError(
                "Discord webhook failed with HTTP {}".format(code)
            ) from None
        except CheckError:
            raise
        except Exception as exc:
            raise CheckError(
                "Discord webhook request failed: {}".format(redactor.redact(str(exc)))
            ) from None


def format_hello_message(spec_version: int, endpoint: str) -> str:
    return "Watcher started, chain is on runtime {} (endpoint: {}).".format(
        spec_version, endpoint
    )


def format_chain_change_message(old_version: int, new_version: int, endpoint: str) -> str:
    return (
        "Chain runtime changed: {} -> {} (endpoint: {}).\n"
        "Reminder: {}."
    ).format(old_version, new_version, endpoint, CHAIN_REMINDER)


def format_doc_published_message(
    cfg: Dict[str, Any], runtime_num: int, filename: str, sha256_hex: str
) -> str:
    doc_url = "https://github.com/{}/blob/{}/{}/{}".format(
        cfg["github_repo"], cfg["github_ref"], cfg["github_path"], filename
    )
    return (
        "Upstream published runtime document {}: {}\n"
        "SHA-256: {}\n"
        "File: {}\n"
        "Reminder: verify the document against the chain before building a release against it."
    ).format(runtime_num, filename, sha256_hex, doc_url)


def format_failure_message(check_name: str, count: int, error_text: str) -> str:
    return (
        "Watcher alert: {} check has failed {} times in a row.\n"
        "Last error: {}"
    ).format(check_name, count, error_text)


def format_recovery_message(check_name: str, prior_failures: int) -> str:
    return (
        "Watcher recovered: {} check succeeded after {} consecutive failures."
    ).format(check_name, prior_failures)


def _persist(
    state_file: str,
    state: Dict[str, Any],
    dry_run: bool,
    now_fn: Callable[[], float],
) -> None:
    if not dry_run:
        save_state_atomic(state_file, state, now_fn)


def _handle_check_failure(
    check_name: str,
    error_text: str,
    cfg: Dict[str, Any],
    state: Dict[str, Any],
    webhook_url: str,
    redactor: SecretRedactor,
    dry_run: bool,
    sleep_fn: Callable[[float], None],
    now_fn: Callable[[], float],
    out_stream: Any,
    err_stream: Any,
) -> None:
    entry = state["checks"][check_name]
    entry["consecutive_failures"] = int(entry.get("consecutive_failures", 0)) + 1
    entry["last_error"] = redactor.redact(error_text)
    _persist(cfg["state_file"], state, dry_run, now_fn)

    threshold = cfg["failure_alert_threshold"]
    if entry["consecutive_failures"] >= threshold and not entry.get("failure_alerted", False):
        msg = format_failure_message(check_name, entry["consecutive_failures"], entry["last_error"])
        try:
            post_discord(
                webhook_url=webhook_url,
                content=msg,
                timeout=cfg["discord_timeout_seconds"],
                max_retries=cfg["discord_max_retries"],
                user_agent=cfg["user_agent"],
                redactor=redactor,
                dry_run=dry_run,
                sleep_fn=sleep_fn,
                out_stream=out_stream,
            )
            entry["failure_alerted"] = True
            _persist(cfg["state_file"], state, dry_run, now_fn)
        except CheckError as exc:
            err_stream.write("error sending {} failure alert: {}\n".format(check_name, exc))


def _handle_check_recovery(
    check_name: str,
    cfg: Dict[str, Any],
    state: Dict[str, Any],
    webhook_url: str,
    redactor: SecretRedactor,
    dry_run: bool,
    sleep_fn: Callable[[float], None],
    now_fn: Callable[[], float],
    out_stream: Any,
    err_stream: Any,
) -> bool:
    """Clear failure streak and send recovery alert if a failure alert was sent.

    Returns True if recovery handling succeeded, False if Discord post failed.
    """
    entry = state["checks"][check_name]
    if entry.get("failure_alerted", False):
        prior = int(entry.get("consecutive_failures", 0))
        msg = format_recovery_message(check_name, prior)
        try:
            post_discord(
                webhook_url=webhook_url,
                content=msg,
                timeout=cfg["discord_timeout_seconds"],
                max_retries=cfg["discord_max_retries"],
                user_agent=cfg["user_agent"],
                redactor=redactor,
                dry_run=dry_run,
                sleep_fn=sleep_fn,
                out_stream=out_stream,
            )
        except CheckError as exc:
            err_stream.write("error sending {} recovery alert: {}\n".format(check_name, exc))
            return False
        entry["failure_alerted"] = False
        entry["consecutive_failures"] = 0
        entry["last_error"] = None
        _persist(cfg["state_file"], state, dry_run, now_fn)
        return True

    if entry.get("consecutive_failures", 0) != 0 or entry.get("last_error") is not None:
        entry["consecutive_failures"] = 0
        entry["last_error"] = None
        _persist(cfg["state_file"], state, dry_run, now_fn)
    return True


def run_once(
    cfg: Dict[str, Any],
    dry_run: bool = False,
    now_fn: Callable[[], float] = time.time,
    sleep_fn: Callable[[float], None] = time.sleep,
    out_stream: Any = None,
    err_stream: Any = None,
) -> int:
    out = out_stream if out_stream is not None else sys.stdout
    err = err_stream if err_stream is not None else sys.stderr
    redactor = SecretRedactor()

    webhook_url = load_webhook_url(cfg["webhook_file"], redactor)
    github_token = load_github_token(cfg["github_token_file"], redactor)
    state = load_state(cfg["state_file"])

    had_error = False

    # 1. Chain runtime check
    try:
        spec_version, endpoint = fetch_chain_runtime(
            endpoints=cfg["rpc_endpoints"],
            timeout=cfg["rpc_timeout_seconds"],
            user_agent=cfg["user_agent"],
            redactor=redactor,
        )
    except CheckError as exc:
        had_error = True
        err.write("chain check failed: {}\n".format(redactor.redact(str(exc))))
        _handle_check_failure(
            "chain", str(exc), cfg, state, webhook_url, redactor, dry_run, sleep_fn, now_fn, out, err
        )
    else:
        if not _handle_check_recovery(
            "chain", cfg, state, webhook_url, redactor, dry_run, sleep_fn, now_fn, out, err
        ):
            had_error = True

        if not state["initialized"]:
            msg = format_hello_message(spec_version, endpoint)
            try:
                post_discord(
                    webhook_url=webhook_url,
                    content=msg,
                    timeout=cfg["discord_timeout_seconds"],
                    max_retries=cfg["discord_max_retries"],
                    user_agent=cfg["user_agent"],
                    redactor=redactor,
                    dry_run=dry_run,
                    sleep_fn=sleep_fn,
                    out_stream=out,
                )
            except CheckError as exc:
                had_error = True
                err.write("error sending hello alert: {}\n".format(exc))
            else:
                state["initialized"] = True
                state["last_spec_version"] = spec_version
                state["last_rpc_endpoint"] = endpoint
                _persist(cfg["state_file"], state, dry_run, now_fn)
        elif state["last_spec_version"] != spec_version:
            old_version = state["last_spec_version"]
            msg = format_chain_change_message(old_version, spec_version, endpoint)
            try:
                post_discord(
                    webhook_url=webhook_url,
                    content=msg,
                    timeout=cfg["discord_timeout_seconds"],
                    max_retries=cfg["discord_max_retries"],
                    user_agent=cfg["user_agent"],
                    redactor=redactor,
                    dry_run=dry_run,
                    sleep_fn=sleep_fn,
                    out_stream=out,
                )
            except CheckError as exc:
                had_error = True
                err.write("error sending chain runtime alert: {}\n".format(exc))
            else:
                state["last_spec_version"] = spec_version
                state["last_rpc_endpoint"] = endpoint
                _persist(cfg["state_file"], state, dry_run, now_fn)
        else:
            if state["last_rpc_endpoint"] != endpoint:
                state["last_rpc_endpoint"] = endpoint
                _persist(cfg["state_file"], state, dry_run, now_fn)

    # 2. Upstream runtime document check
    # The documents change rarely and GitHub reads are rate limited, so this
    # check runs at most once per docs_min_interval_seconds (default one hour)
    # even when the timer fires every ten minutes for the chain check.
    docs_interval = cfg.get("docs_min_interval_seconds", DEFAULT_DOCS_MIN_INTERVAL)
    last_docs = state.get("docs_checked_at")
    docs_due = (
        not state["docs_initialized"]
        or not isinstance(last_docs, (int, float))
        or isinstance(last_docs, bool)
        or now_fn() - last_docs >= docs_interval
        or now_fn() < last_docs
    )
    if docs_due:
        try:
            not_modified, new_etag, docs = list_runtime_docs(
                cfg=cfg,
                etag=state["docs_etag"] if state["docs_initialized"] else None,
                github_token=github_token,
                redactor=redactor,
            )
        except CheckError as exc:
            had_error = True
            err.write("docs check failed: {}\n".format(redactor.redact(str(exc))))
            _handle_check_failure(
                "docs", str(exc), cfg, state, webhook_url, redactor, dry_run, sleep_fn, now_fn, out, err
            )
        else:
            doc_fetch_error = None  # type: Optional[str]
            if not state["docs_initialized"]:
                state["docs_initialized"] = True
                state["seen_docs"] = [name for _, name in docs]
                state["docs_etag"] = new_etag
                _persist(cfg["state_file"], state, dry_run, now_fn)
            elif not not_modified:
                seen_set = set(state["seen_docs"])
                all_delivered = True
                for runtime_num, filename in docs:
                    if filename in seen_set:
                        continue
                    try:
                        sha256_hex = fetch_runtime_doc_sha256(
                            cfg=cfg,
                            filename=filename,
                            github_token=github_token,
                            redactor=redactor,
                        )
                    except CheckError as exc:
                        had_error = True
                        all_delivered = False
                        doc_fetch_error = str(exc)
                        err.write("error fetching runtime doc {}: {}\n".format(filename, exc))
                        continue

                    msg = format_doc_published_message(cfg, runtime_num, filename, sha256_hex)
                    try:
                        post_discord(
                            webhook_url=webhook_url,
                            content=msg,
                            timeout=cfg["discord_timeout_seconds"],
                            max_retries=cfg["discord_max_retries"],
                            user_agent=cfg["user_agent"],
                            redactor=redactor,
                            dry_run=dry_run,
                            sleep_fn=sleep_fn,
                            out_stream=out,
                        )
                    except CheckError as exc:
                        had_error = True
                        all_delivered = False
                        err.write("error posting alert for runtime doc {}: {}\n".format(filename, exc))
                    else:
                        seen_set.add(filename)
                        state["seen_docs"].append(filename)
                        _persist(cfg["state_file"], state, dry_run, now_fn)

                if all_delivered and new_etag != state["docs_etag"]:
                    state["docs_etag"] = new_etag
                    _persist(cfg["state_file"], state, dry_run, now_fn)

            if doc_fetch_error is not None:
                _handle_check_failure(
                    "docs", doc_fetch_error, cfg, state, webhook_url, redactor, dry_run, sleep_fn, now_fn, out, err
                )
            else:
                if not _handle_check_recovery(
                    "docs", cfg, state, webhook_url, redactor, dry_run, sleep_fn, now_fn, out, err
                ):
                    had_error = True
        state["docs_checked_at"] = int(now_fn())
        _persist(cfg["state_file"], state, dry_run, now_fn)

    return EXIT_RUNTIME_ERROR if had_error else EXIT_OK


def run_self_test(cfg: Dict[str, Any], out_stream: Any = None) -> int:
    out = out_stream if out_stream is not None else sys.stdout
    redactor = SecretRedactor()
    load_webhook_url(cfg["webhook_file"], redactor)
    if cfg["github_token_file"]:
        load_github_token(cfg["github_token_file"], redactor)
    check_state_dir_writable(cfg["state_file"])
    out.write(
        "self-test ok: webhook file mode 0600 verified, state directory writable ({})\n".format(
            os.path.dirname(os.path.abspath(cfg["state_file"]))
        )
    )
    return EXIT_OK


def build_parser() -> argparse.ArgumentParser:
    parser = argparse.ArgumentParser(
        prog="runtime_watch.py",
        description=(
            "Watch Bittensor Finney runtime specVersion and upstream runtime authority "
            "documents, alerting a Discord webhook on changes."
        ),
        epilog=(
            "Exit codes: 0 = ok, 1 = check or Discord delivery failed, "
            "2 = config, usage, secret file mode, or state path error."
        ),
    )
    parser.add_argument(
        "--once",
        action="store_true",
        default=True,
        help="Run one check cycle and exit (default).",
    )
    parser.add_argument(
        "--dry-run",
        action="store_true",
        help="Run checks and print redacted messages without posting to Discord or writing state.",
    )
    parser.add_argument(
        "--config",
        metavar="FILE",
        help="Path to JSON configuration file.",
    )
    parser.add_argument(
        "--self-test",
        action="store_true",
        help="Check webhook file permissions (0600) and state dir writability; send nothing.",
    )
    return parser


def main(
    argv: Optional[Sequence[str]] = None,
    now_fn: Callable[[], float] = time.time,
    sleep_fn: Callable[[float], None] = time.sleep,
    out_stream: Any = None,
    err_stream: Any = None,
) -> int:
    out = out_stream if out_stream is not None else sys.stdout
    err = err_stream if err_stream is not None else sys.stderr
    parser = build_parser()
    args = parser.parse_args(argv)

    try:
        cfg = load_config(args.config)
        if args.self_test:
            return run_self_test(cfg, out_stream=out)
        return run_once(
            cfg,
            dry_run=args.dry_run,
            now_fn=now_fn,
            sleep_fn=sleep_fn,
            out_stream=out,
            err_stream=err,
        )
    except ConfigError as exc:
        err.write("config error: {}\n".format(SecretRedactor().redact(str(exc))))
        return EXIT_CONFIG_ERROR


if __name__ == "__main__":
    sys.exit(main())
