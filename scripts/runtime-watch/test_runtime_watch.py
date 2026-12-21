#!/usr/bin/env python3
"""Deterministic unit tests for runtime_watch.py using localhost HTTP fixtures."""

from __future__ import annotations

import base64
import hashlib
import http.server
import io
import json
import os
import stat
import sys
import tempfile
import threading
import unittest
import unittest.mock
import urllib.parse
from typing import Any, Dict, List, Optional, Tuple

SCRIPT_DIR = os.path.dirname(os.path.abspath(__file__))
if SCRIPT_DIR not in sys.path:
    sys.path.insert(0, SCRIPT_DIR)

import runtime_watch as rw  # noqa: E402


class _MockServer:
    """Thread-backed localhost HTTP server with programmable handler."""

    def __init__(self, handler_fn: Any) -> None:
        self._handler_fn = handler_fn

        class Handler(http.server.BaseHTTPRequestHandler):
            def do_GET(self_inner) -> None:
                self._dispatch(self_inner, "GET")

            def do_POST(self_inner) -> None:
                self._dispatch(self_inner, "POST")

            def log_message(self_inner, fmt: str, *args: Any) -> None:
                return

        self._httpd = http.server.ThreadingHTTPServer(("127.0.0.1", 0), Handler)
        self.port = self._httpd.server_address[1]
        self.url = "http://127.0.0.1:{}".format(self.port)
        self._thread = threading.Thread(
            target=self._httpd.serve_forever, kwargs={"poll_interval": 0.02}, daemon=True
        )
        self._thread.start()

    def _dispatch(self, req: http.server.BaseHTTPRequestHandler, method: str) -> None:
        length = int(req.headers.get("Content-Length", "0") or "0")
        body = req.rfile.read(length) if length > 0 else b""
        headers = {k.lower(): v for k, v in req.headers.items()}
        status, resp_headers, resp_body = self._handler_fn(method, req.path, headers, body)
        req.send_response(status)
        for key, val in resp_headers.items():
            req.send_header(key, val)
        req.send_header("Content-Length", str(len(resp_body)))
        req.end_headers()
        if resp_body:
            req.wfile.write(resp_body)

    def close(self) -> None:
        self._httpd.shutdown()
        self._httpd.server_close()
        self._thread.join(timeout=5)


class RuntimeWatchTests(unittest.TestCase):
    def setUp(self) -> None:
        env_patch = unittest.mock.patch.dict(
            os.environ,
            {
                "no_proxy": "127.0.0.1,localhost",
                "NO_PROXY": "127.0.0.1,localhost",
            },
            clear=False,
        )
        env_patch.start()
        self.addCleanup(env_patch.stop)
        for var in (
            "RUNTIME_WATCH_WEBHOOK_FILE",
            "XDG_STATE_HOME",
            "http_proxy",
            "https_proxy",
            "HTTP_PROXY",
            "HTTPS_PROXY",
            "all_proxy",
            "ALL_PROXY",
        ):
            os.environ.pop(var, None)

        self.tmpdir = tempfile.TemporaryDirectory()
        self.root = self.tmpdir.name
        self.state_file = os.path.join(self.root, "state", "state.json")
        self.webhook_file = os.path.join(self.root, "webhook")
        self.config_file = os.path.join(self.root, "config.json")
        self.clock = [1700000000.0]
        self.sleeps = []  # type: List[float]
        self.servers = []  # type: List[_MockServer]

        self.rpc_primary_state = {"mode": "ok", "specVersion": 507}  # type: Dict[str, Any]
        self.rpc_fallback_state = {"mode": "ok", "specVersion": 507}  # type: Dict[str, Any]
        self.gh_state = {
            "etag": '"etag-v1"',
            "files": {
                "runtime-507.json": b'{"runtime_version":{"specVersion":507}}\n',
                "catalog-501-502.json": b'{"schema":"catalog"}\n',
                "README.md": b"# docs\n",
            },
            "fail_list": False,
            "fail_fetch": False,
            "base64_mode": False,
            "requests": [],
            "last_auth": None,
        }  # type: Dict[str, Any]
        self.discord_state = {
            "mode": "ok",
            "responses": [],
            "messages": [],
            "paths": [],
            "raw_payloads": [],
        }  # type: Dict[str, Any]

        self.rpc_primary = self._start_server(self._make_rpc_handler(self.rpc_primary_state))
        self.rpc_fallback = self._start_server(self._make_rpc_handler(self.rpc_fallback_state))
        self.gh_server = self._start_server(self._handle_github)
        self.discord_server = self._start_server(self._handle_discord)

        self.webhook_secret_token = "super-secret-webhook-token-xyz987"
        self.webhook_url = "{}/api/webhooks/123456789/{}".format(
            self.discord_server.url, self.webhook_secret_token
        )
        self._write_secret(self.webhook_file, self.webhook_url, 0o600)

        self._write_config(
            {
                "rpc_endpoints": [self.rpc_primary.url, self.rpc_fallback.url],
                "rpc_timeout_seconds": 5,
                "github_repo": "urfoundation/sn",
                "github_ref": "main",
                "github_path": "mainnet/fleet-runtime-authority",
                "github_api_base": self.gh_server.url,
                "github_timeout_seconds": 5,
                "state_file": self.state_file,
                "webhook_file": self.webhook_file,
                "discord_timeout_seconds": 5,
                "discord_max_retries": 3,
                "failure_alert_threshold": 3,
            }
        )

    def tearDown(self) -> None:
        for srv in self.servers:
            srv.close()
        self.tmpdir.cleanup()

    def _start_server(self, fn: Any) -> _MockServer:
        srv = _MockServer(fn)
        self.servers.append(srv)
        return srv

    def _now(self) -> float:
        self.clock[0] += 600.0
        return self.clock[0]

    def _sleep(self, sec: float) -> None:
        self.sleeps.append(sec)

    def _write_secret(self, path: str, content: str, mode: int) -> None:
        with open(path, "w", encoding="utf-8") as fh:
            fh.write(content + "\n")
        os.chmod(path, mode)

    def _write_config(self, data: Dict[str, Any]) -> None:
        data = dict(data)
        # Most tests run the watcher back to back and expect every run to check
        # the documents; the interval gets its own test below.
        data.setdefault("docs_min_interval_seconds", 0)
        with open(self.config_file, "w", encoding="utf-8") as fh:
            json.dump(data, fh)

    def _make_rpc_handler(self, state: Dict[str, Any]) -> Any:
        def handler(
            method: str, path: str, headers: Dict[str, str], body: bytes
        ) -> Tuple[int, Dict[str, str], bytes]:
            if state["mode"] == "http500":
                return 500, {"Content-Type": "text/plain"}, b"boom"
            if state["mode"] == "rpc_error":
                payload = json.dumps({"jsonrpc": "2.0", "id": 1, "error": {"code": -32000, "message": "err"}})
                return 200, {"Content-Type": "application/json"}, payload.encode("utf-8")
            req = json.loads(body.decode("utf-8"))
            if req.get("method") != "state_getRuntimeVersion":
                return 400, {"Content-Type": "text/plain"}, b"bad method"
            payload = json.dumps(
                {
                    "jsonrpc": "2.0",
                    "id": req.get("id", 1),
                    "result": {"specName": "node-subtensor", "specVersion": state["specVersion"]},
                }
            )
            return 200, {"Content-Type": "application/json"}, payload.encode("utf-8")

        return handler

    def _handle_github(
        self, method: str, path: str, headers: Dict[str, str], body: bytes
    ) -> Tuple[int, Dict[str, str], bytes]:
        parsed = urllib.parse.urlsplit(path)
        self.gh_state["requests"].append((method, path, headers.get("if-none-match")))
        self.gh_state["last_auth"] = headers.get("authorization")

        base = "/repos/urfoundation/sn/contents/mainnet/fleet-runtime-authority"
        if parsed.path == base:
            if self.gh_state["fail_list"]:
                return 503, {"Content-Type": "application/json"}, b'{"message":"unavailable"}'
            if headers.get("if-none-match") == self.gh_state["etag"]:
                return 304, {"ETag": self.gh_state["etag"]}, b""
            listing = [{"name": name, "type": "file"} for name in sorted(self.gh_state["files"].keys())]
            return (
                200,
                {"Content-Type": "application/json", "ETag": self.gh_state["etag"]},
                json.dumps(listing).encode("utf-8"),
            )

        prefix = base + "/"
        if parsed.path.startswith(prefix):
            if self.gh_state["fail_fetch"]:
                return 503, {"Content-Type": "application/json"}, b'{"message":"fetch error"}'
            name = urllib.parse.unquote(parsed.path[len(prefix) :])
            if name not in self.gh_state["files"]:
                return 404, {"Content-Type": "application/json"}, b'{"message":"not found"}'
            raw_bytes = self.gh_state["files"][name]
            if self.gh_state["base64_mode"]:
                meta = {
                    "name": name,
                    "encoding": "base64",
                    "content": base64.b64encode(raw_bytes).decode("ascii"),
                }
                return (
                    200,
                    {"Content-Type": "application/vnd.github+json"},
                    json.dumps(meta).encode("utf-8"),
                )
            return 200, {"Content-Type": "application/octet-stream"}, raw_bytes

        return 404, {"Content-Type": "text/plain"}, b"unknown path"

    def _handle_discord(
        self, method: str, path: str, headers: Dict[str, str], body: bytes
    ) -> Tuple[int, Dict[str, str], bytes]:
        if self.discord_state["responses"]:
            status, resp_headers, resp_body = self.discord_state["responses"].pop(0)
            if 200 <= status < 300:
                payload = json.loads(body.decode("utf-8"))
                self.discord_state["raw_payloads"].append(payload)
                self.discord_state["messages"].append(payload["content"])
                self.discord_state["paths"].append(path)
            return status, resp_headers, resp_body

        if self.discord_state["mode"] == "http500":
            return 500, {"Content-Type": "text/plain"}, b"discord down"

        payload = json.loads(body.decode("utf-8"))
        self.discord_state["raw_payloads"].append(payload)
        self.discord_state["messages"].append(payload["content"])
        self.discord_state["paths"].append(path)
        return 204, {}, b""

    def _run(self, extra_args: Optional[List[str]] = None) -> Tuple[int, str, str]:
        out = io.StringIO()
        err = io.StringIO()
        argv = ["--config", self.config_file]
        if extra_args:
            argv.extend(extra_args)
        rc = rw.main(argv, now_fn=self._now, sleep_fn=self._sleep, out_stream=out, err_stream=err)
        return rc, out.getvalue(), err.getvalue()

    def test_defaults(self) -> None:
        cfg = rw.default_config()
        self.assertEqual(
            cfg["rpc_endpoints"],
            [
                "https://entrypoint-finney.opentensor.ai:443",
                "https://lite.chain.opentensor.ai",
            ],
        )
        self.assertEqual(cfg["failure_alert_threshold"], 6)
        self.assertEqual(cfg["github_repo"], "urfoundation/sn")
        self.assertEqual(cfg["github_path"], "mainnet/fleet-runtime-authority")

    def test_first_run_hello_and_etag_304_steady_state(self) -> None:
        rc, out, err = self._run(["--once"])
        self.assertEqual(rc, rw.EXIT_OK, err)
        self.assertEqual(len(self.discord_state["messages"]), 1)
        self.assertIn("Watcher started, chain is on runtime 507", self.discord_state["messages"][0])
        self.assertEqual(
            self.discord_state["raw_payloads"][0]["allowed_mentions"], {"parse": []}
        )
        self.assertEqual(stat.S_IMODE(os.stat(self.state_file).st_mode), 0o600)

        # Second run with nothing changed should issue 1 GitHub request (304) and 0 Discord posts.
        self.gh_state["requests"].clear()
        rc2, _, err2 = self._run(["--once"])
        self.assertEqual(rc2, rw.EXIT_OK, err2)
        self.assertEqual(len(self.gh_state["requests"]), 1)
        self.assertEqual(self.gh_state["requests"][0][2], '"etag-v1"')
        self.assertEqual(len(self.discord_state["messages"]), 1)

    def test_documents_are_checked_at_most_once_per_interval(self) -> None:
        with open(self.config_file, "r", encoding="utf-8") as fh:
            data = json.load(fh)
        data["docs_min_interval_seconds"] = 3600
        with open(self.config_file, "w", encoding="utf-8") as fh:
            json.dump(data, fh)
        # The fake clock moves 600 s per reading, so a few runs stay inside one hour.
        rc, _, err = self._run(["--once"])
        self.assertEqual(rc, rw.EXIT_OK, err)
        first = len(self.gh_state["requests"])
        self.assertGreaterEqual(first, 1)
        rc, _, err = self._run(["--once"])
        self.assertEqual(rc, rw.EXIT_OK, err)
        # Chain is still checked every run, GitHub is not asked again inside the hour.
        self.assertEqual(len(self.gh_state["requests"]), first)
        # After the interval has passed the documents are checked again.
        self.clock[0] += 4000.0
        rc, _, err = self._run(["--once"])
        self.assertEqual(rc, rw.EXIT_OK, err)
        self.assertGreater(len(self.gh_state["requests"]), first)

    def test_chain_change_with_rpc_fallback_and_reminder(self) -> None:
        rc, _, err = self._run()
        self.assertEqual(rc, rw.EXIT_OK, err)
        self.discord_state["messages"].clear()

        self.rpc_primary_state["mode"] = "http500"
        self.rpc_fallback_state["specVersion"] = 508

        rc, _, err = self._run()
        self.assertEqual(rc, rw.EXIT_OK, err)
        self.assertEqual(len(self.discord_state["messages"]), 1)
        msg = self.discord_state["messages"][0]
        self.assertIn("507 -> 508", msg)
        self.assertIn(self.rpc_fallback.url, msg)
        self.assertIn(rw.CHAIN_REMINDER, msg)

    def test_new_runtime_document_sha256_and_base64_fallback(self) -> None:
        rc, _, err = self._run()
        self.assertEqual(rc, rw.EXIT_OK, err)
        self.discord_state["messages"].clear()

        doc_bytes = b'{"runtime_version":{"specVersion":508},"schema":"v1"}\n'
        expected_sha = hashlib.sha256(doc_bytes).hexdigest()
        self.gh_state["files"]["runtime-508.json"] = doc_bytes
        self.gh_state["files"]["notes.txt"] = b"ignore me"
        self.gh_state["etag"] = '"etag-v2"'

        rc, _, err = self._run()
        self.assertEqual(rc, rw.EXIT_OK, err)
        self.assertEqual(len(self.discord_state["messages"]), 1)
        msg = self.discord_state["messages"][0]
        self.assertIn("runtime document 508", msg)
        self.assertIn(expected_sha, msg)
        self.assertIn(
            "https://github.com/urfoundation/sn/blob/main/mainnet/fleet-runtime-authority/runtime-508.json",
            msg,
        )

        # Also verify base64 contents API response decoding works.
        self.discord_state["messages"].clear()
        doc509 = b'{"runtime_version":{"specVersion":509}}\n'
        expected_sha_509 = hashlib.sha256(doc509).hexdigest()
        self.gh_state["files"]["runtime-509.json"] = doc509
        self.gh_state["etag"] = '"etag-v3"'
        self.gh_state["base64_mode"] = True

        rc, _, err = self._run()
        self.assertEqual(rc, rw.EXIT_OK, err)
        self.assertEqual(len(self.discord_state["messages"]), 1)
        self.assertIn(expected_sha_509, self.discord_state["messages"][0])

    def test_failed_discord_post_does_not_mark_events_seen(self) -> None:
        rc, _, err = self._run()
        self.assertEqual(rc, rw.EXIT_OK, err)
        self.discord_state["messages"].clear()

        # Both chain and docs change, but Discord fails.
        self.rpc_primary_state["specVersion"] = 508
        self.gh_state["files"]["runtime-508.json"] = b'{"spec":508}\n'
        self.gh_state["etag"] = '"etag-v2"'
        self.discord_state["mode"] = "http500"

        rc, _, err = self._run()
        self.assertEqual(rc, rw.EXIT_RUNTIME_ERROR)
        self.assertNotIn(self.webhook_secret_token, err)
        self.assertNotIn(self.webhook_url, err)

        with open(self.state_file, "r", encoding="utf-8") as fh:
            state = json.load(fh)
        self.assertEqual(state["last_spec_version"], 507)
        self.assertNotIn("runtime-508.json", state["seen_docs"])
        self.assertEqual(state["docs_etag"], '"etag-v1"')

        # Discord recovers: both events must be retried and then persisted.
        self.discord_state["mode"] = "ok"
        rc, _, err = self._run()
        self.assertEqual(rc, rw.EXIT_OK, err)
        self.assertEqual(len(self.discord_state["messages"]), 2)
        self.assertIn("507 -> 508", self.discord_state["messages"][0])
        self.assertIn("runtime-508.json", self.discord_state["messages"][1])

        with open(self.state_file, "r", encoding="utf-8") as fh:
            state = json.load(fh)
        self.assertEqual(state["last_spec_version"], 508)
        self.assertIn("runtime-508.json", state["seen_docs"])
        self.assertEqual(state["docs_etag"], '"etag-v2"')

    def test_discord_429_retries_honoring_retry_after(self) -> None:
        self.discord_state["responses"] = [
            (429, {"Retry-After": "2.5"}, b'{"message":"rate limited"}'),
            (429, {}, b'{"retry_after": 1.25}'),
            (204, {}, b""),
        ]
        rc, _, err = self._run()
        self.assertEqual(rc, rw.EXIT_OK, err)
        self.assertEqual(self.sleeps, [2.5, 1.25])
        self.assertEqual(len(self.discord_state["messages"]), 1)

    def test_failure_streak_and_recovery_alerts(self) -> None:
        rc, _, err = self._run()
        self.assertEqual(rc, rw.EXIT_OK, err)
        self.discord_state["messages"].clear()

        self.rpc_primary_state["mode"] = "http500"
        self.rpc_fallback_state["mode"] = "rpc_error"

        # Failures 1 and 2: below threshold (3), no alert.
        for _ in range(2):
            rc, _, _ = self._run()
            self.assertEqual(rc, rw.EXIT_RUNTIME_ERROR)
        self.assertEqual(len(self.discord_state["messages"]), 0)

        # Failure 3: hits threshold, sends alert.
        rc, _, _ = self._run()
        self.assertEqual(rc, rw.EXIT_RUNTIME_ERROR)
        self.assertEqual(len(self.discord_state["messages"]), 1)
        self.assertIn("chain check has failed 3 times in a row", self.discord_state["messages"][0])

        # Failure 4: already alerted, no duplicate.
        rc, _, _ = self._run()
        self.assertEqual(rc, rw.EXIT_RUNTIME_ERROR)
        self.assertEqual(len(self.discord_state["messages"]), 1)

        # Recovery: sends recovery alert.
        self.rpc_primary_state["mode"] = "ok"
        rc, _, err = self._run()
        self.assertEqual(rc, rw.EXIT_OK, err)
        self.assertEqual(len(self.discord_state["messages"]), 2)
        self.assertIn("chain check succeeded after 4 consecutive failures", self.discord_state["messages"][1])

    def test_doc_fetch_failure_counts_toward_docs_failure_streak(self) -> None:
        rc, _, err = self._run()
        self.assertEqual(rc, rw.EXIT_OK, err)
        self.discord_state["messages"].clear()

        self.gh_state["files"]["runtime-508.json"] = b'{"spec":508}\n'
        self.gh_state["etag"] = '"etag-v2"'
        self.gh_state["fail_fetch"] = True

        # Failures 1 and 2: below threshold (3).
        for _ in range(2):
            rc, _, _ = self._run()
            self.assertEqual(rc, rw.EXIT_RUNTIME_ERROR)
        self.assertEqual(len(self.discord_state["messages"]), 0)

        # Failure 3: hits threshold, sends docs failure alert.
        rc, _, _ = self._run()
        self.assertEqual(rc, rw.EXIT_RUNTIME_ERROR)
        self.assertEqual(len(self.discord_state["messages"]), 1)
        self.assertIn("docs check has failed 3 times in a row", self.discord_state["messages"][0])

        # Fetch recovers: delivers the new document alert AND recovery alert.
        self.gh_state["fail_fetch"] = False
        rc, _, err = self._run()
        self.assertEqual(rc, rw.EXIT_OK, err)
        self.assertEqual(len(self.discord_state["messages"]), 3)
        self.assertIn("runtime-508.json", self.discord_state["messages"][1])
        self.assertIn("docs check succeeded after 3 consecutive failures", self.discord_state["messages"][2])

    def test_webhook_file_mode_enforced_and_self_test(self) -> None:
        # Bad mode 0644 must be rejected with exit code 2.
        os.chmod(self.webhook_file, 0o644)
        rc, out, err = self._run(["--self-test"])
        self.assertEqual(rc, rw.EXIT_CONFIG_ERROR)
        self.assertIn("0644", err)
        self.assertIn("0600", err)
        self.assertNotIn(self.webhook_secret_token, err)
        self.assertEqual(len(self.discord_state["messages"]), 0)

        # Mode 0600 passes --self-test without making any network calls.
        os.chmod(self.webhook_file, 0o600)
        self.gh_state["requests"].clear()
        rc, out, err = self._run(["--self-test"])
        self.assertEqual(rc, rw.EXIT_OK, err)
        self.assertIn("self-test ok", out)
        self.assertNotIn(self.webhook_secret_token, out)
        self.assertEqual(len(self.gh_state["requests"]), 0)
        self.assertEqual(len(self.discord_state["messages"]), 0)

    def test_dry_run_prints_redacted_and_does_not_write_state(self) -> None:
        rc, out, err = self._run(["--dry-run"])
        self.assertEqual(rc, rw.EXIT_OK, err)
        self.assertIn("[dry-run] Discord message:", out)
        self.assertIn("Watcher started, chain is on runtime 507", out)
        self.assertNotIn(self.webhook_secret_token, out)
        self.assertEqual(len(self.discord_state["messages"]), 0)
        self.assertFalse(os.path.exists(self.state_file))

    def test_github_token_file_mode_and_header(self) -> None:
        token_file = os.path.join(self.root, "gh_token")
        token_value = "ghp_secret_token_example_123456"
        self._write_secret(token_file, token_value, 0o644)

        with open(self.config_file, "r", encoding="utf-8") as fh:
            cfg = json.load(fh)
        cfg["github_token_file"] = token_file
        self._write_config(cfg)

        rc, _, err = self._run(["--self-test"])
        self.assertEqual(rc, rw.EXIT_CONFIG_ERROR)
        self.assertNotIn(token_value, err)

        os.chmod(token_file, 0o600)
        rc, _, err = self._run()
        self.assertEqual(rc, rw.EXIT_OK, err)
        self.assertEqual(self.gh_state["last_auth"], "Bearer " + token_value)

    def test_env_var_webhook_override_and_redaction(self) -> None:
        alt_webhook = os.path.join(self.root, "alt_webhook")
        alt_token = "alt-secret-token-000111"
        alt_url = "{}/api/webhooks/999/{}".format(self.discord_server.url, alt_token)
        self._write_secret(alt_webhook, alt_url, 0o600)

        with unittest.mock.patch.dict(os.environ, {"RUNTIME_WATCH_WEBHOOK_FILE": alt_webhook}):
            rc, _, err = self._run()
            self.assertEqual(rc, rw.EXIT_OK, err)
        self.assertTrue(self.discord_state["paths"])
        self.assertIn("/api/webhooks/999/", self.discord_state["paths"][-1])

        redactor = rw.SecretRedactor([alt_url])
        leaked = "failed calling https://discord.com/api/webhooks/111/secretabc and " + alt_url
        redacted = redactor.redact(leaked)
        self.assertNotIn("secretabc", redacted)
        self.assertNotIn(alt_token, redacted)

    def test_truncate_content_under_1900(self) -> None:
        long_text = "x" * 2500
        short = rw.truncate_content(long_text)
        self.assertLessEqual(len(short), 1900)
        self.assertTrue(short.endswith("..."))


if __name__ == "__main__":
    unittest.main()
