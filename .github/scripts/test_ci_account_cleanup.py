#!/usr/bin/env python3
"""Offline tests for .github/scripts/ci-account-cleanup.py.

Run: python3 .github/scripts/test_ci_account_cleanup.py
No internet, no credentials, no account: a local stub server answers the three
endpoints, and the pure helpers are exercised directly.
"""

import contextlib
import datetime as dt
import importlib.util
import io
import json
import os
import threading
import unittest
import unittest.mock
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer

HERE = os.path.dirname(os.path.abspath(__file__))
SCRIPT = os.path.join(HERE, "ci-account-cleanup.py")


def _load():
    spec = importlib.util.spec_from_file_location("ci_account_cleanup", SCRIPT)
    module = importlib.util.module_from_spec(spec)
    spec.loader.exec_module(module)
    return module


cleanup = _load()
NOW = dt.datetime(2026, 12, 4, 12, 0, 0, tzinfo=dt.timezone.utc)


def make_client(
    description="provider",
    age=dt.timedelta(hours=72),
    connected=False,
    device_spec="",
    source_client_id=None,
    client_id="11111111-1111-1111-1111-111111111111",
    create_time=None,
):
    if create_time is None:
        create_time = (NOW - age).strftime("%Y-%m-%dT%H:%M:%S.123456789Z")
    return {
        "client_id": client_id,
        "source_client_id": source_client_id,
        "device_id": "22222222-2222-2222-2222-222222222222",
        "network_id": "33333333-3333-3333-3333-333333333333",
        "description": description,
        "device_name": description,
        "device_spec": device_spec,
        "create_time": create_time,
        "connections": [
            {
                "connection_id": "44444444-4444-4444-4444-444444444444",
                "connect_time": "2026-12-01T00:00:00Z",
                "disconnect_time": None if connected else "2026-12-01T01:00:00Z",
            }
        ],
    }


class StubState:
    def __init__(self):
        self.clients = []
        self.login = {"network": {"by_jwt": "stub-jwt", "name": "ci-test"}}
        self.login_status = 200
        self.list_status = 200
        self.remove_status = 200
        self.remove_response = {}
        self.calls = []


class _Handler(BaseHTTPRequestHandler):
    def log_message(self, *args):
        pass

    def _reply(self, status, payload):
        body = json.dumps(payload).encode()
        self.send_response(status)
        self.send_header("Content-Type", "application/json")
        self.send_header("Content-Length", str(len(body)))
        self.end_headers()
        self.wfile.write(body)

    def do_POST(self):
        length = int(self.headers.get("Content-Length") or 0)
        raw = self.rfile.read(length) if length else b"{}"
        try:
            body = json.loads(raw or b"{}")
        except ValueError:
            body = {}
        state.calls.append(("POST", self.path, body, self.headers.get("Authorization")))
        if self.path == "/auth/login-with-password":
            self._reply(state.login_status, state.login)
        elif self.path == "/network/remove-clients":
            self._reply(state.remove_status, state.remove_response)
        else:
            self._reply(404, {"error": {"message": "not found"}})

    def do_GET(self):
        state.calls.append(("GET", self.path, None, self.headers.get("Authorization")))
        if self.path == "/network/clients":
            self._reply(state.list_status, {"clients": state.clients})
        else:
            self._reply(404, {"error": {"message": "not found"}})


state = StubState()
_server = None


def setUpModule():
    global _server
    _server = ThreadingHTTPServer(("127.0.0.1", 0), _Handler)
    threading.Thread(target=_server.serve_forever, daemon=True).start()


def tearDownModule():
    _server.shutdown()
    _server.server_close()


def api_url():
    return "http://127.0.0.1:%d" % _server.server_address[1]


class StubCase(unittest.TestCase):
    def setUp(self):
        state.clients = []
        state.login = {"network": {"by_jwt": "stub-jwt", "name": "ci-test"}}
        state.login_status = 200
        state.list_status = 200
        state.remove_status = 200
        state.remove_response = {}
        state.calls = []
        self.api = cleanup.Api(api_url())
        self.out = io.StringIO()

    def run_cleanup(self, apply=False):
        with contextlib.redirect_stdout(self.out):
            cleanup.run(self.api, "ci-user", "ci-password", NOW, apply)
        return self.out.getvalue()

    def remove_calls(self):
        return [call for call in state.calls if call[1] == "/network/remove-clients"]


class ClassificationTests(unittest.TestCase):
    def test_ci_shapes(self):
        descriptions = [
            "provider",                 # sn provider-key registration
            "provider linux ",          # sn miner mint, unstamped build
            "provider linux 2026.11.30-1",
            "provider windows shakedown-mint",
            "provider []",              # 3.23 line, container, no public IP
            "provider [2026.11.30-1]",
            "203.x.x.55 [2026.11.30-1]",                    # container with a public IP
            "fv-az1234-567 [2026.11.30-1]",                 # GitHub runner host
            "fv-az1234-567 @ 203.x.x.55 [2026.11.30-1]",
            "Mac-1a2b3c4d.local [2026.11.30-1]",
            "abcdef012345 [2026.11.30-1]",                  # container id host name
            "urfix-soak [2026.11.30-1]",                    # workflow node name
            "dsk [2026.11.30-1]",
        ]
        for description in descriptions:
            with self.subTest(description=description):
                self.assertTrue(cleanup.is_ci_created(make_client(description=description)))

    def test_app_and_unknown_shapes(self):
        descriptions = [
            "",
            "URnetwork on macOS",
            "Ada's iPhone",
            "mesocyclone [2026.11.30-1]",   # a human host label is not a CI label
            "fv-az1234-567",                # no version bracket
            "provider foo [1]",             # not a shape either mint sends
            "abcdef0123456 [2026.11.30-1]", # 13 hex digits is not a container id
        ]
        for description in descriptions:
            with self.subTest(description=description):
                self.assertFalse(cleanup.is_ci_created(make_client(description=description)))

    def test_device_spec_and_parent_disqualify(self):
        self.assertFalse(cleanup.is_ci_created(make_client(device_spec="x86_64")))
        self.assertFalse(
            cleanup.is_ci_created(make_client(source_client_id="55555555-5555-5555-5555-555555555555"))
        )


class OfflineTests(unittest.TestCase):
    def test_offline_definition(self):
        self.assertTrue(cleanup.is_offline(make_client(connected=False)))
        self.assertFalse(cleanup.is_offline(make_client(connected=True)))
        missing = make_client()
        missing.pop("connections")
        self.assertTrue(cleanup.is_offline(missing))
        empty = make_client()
        empty["connections"] = []
        self.assertTrue(cleanup.is_offline(empty))


class PlanTests(unittest.TestCase):
    def test_age_boundary_is_more_than_48_hours(self):
        exactly = make_client(age=dt.timedelta(hours=48))
        older = make_client(age=dt.timedelta(hours=48, seconds=1), client_id="a")
        plan = cleanup.build_plan([exactly, older], NOW)
        self.assertEqual(plan["selected"], ["a"])

    def test_cap_takes_the_oldest_first(self):
        clients = [
            make_client(age=dt.timedelta(hours=50 + i), client_id="id-%04d" % i) for i in range(6000)
        ]
        plan = cleanup.build_plan(clients, NOW)
        self.assertEqual(len(plan["selected"]), cleanup.MAX_REMOVE)
        self.assertEqual(plan["selected"][0], "id-5999")  # oldest
        self.assertEqual(plan["selected"][-1], "id-1000")

    def test_counts_and_unreadable_time(self):
        plan = cleanup.build_plan(
            [
                make_client(description="URnetwork on macOS"),          # not ci
                make_client(connected=True),                             # ci, online
                make_client(age=dt.timedelta(hours=1)),                  # ci, too new
                make_client(create_time="not a time"),                   # unreadable
                make_client(age=dt.timedelta(hours=72), client_id="x"),  # eligible
            ],
            NOW,
        )
        self.assertEqual(plan["total"], 5)
        self.assertEqual(plan["ci_like"], 4)
        self.assertEqual(plan["offline"], 3)
        # the unreadable row is offline but its age cannot be proven, so it is
        # never old enough to remove
        self.assertEqual(plan["old_enough"], 1)
        self.assertEqual(plan["unknown_time"], 1)
        self.assertEqual(plan["selected"], ["x"])

    def test_guard_threshold(self):
        self.assertTrue(cleanup.guard_ok({"total": 100, "ci_like": 90}))
        self.assertFalse(cleanup.guard_ok({"total": 100, "ci_like": 89}))
        self.assertTrue(cleanup.guard_ok({"total": 0, "ci_like": 0}))


class RunTests(StubCase):
    def test_dry_run_does_not_remove(self):
        state.clients = [make_client()]
        output = self.run_cleanup(apply=False)
        self.assertIn("dry run", output)
        self.assertEqual(self.remove_calls(), [])

    def test_apply_removes_selected(self):
        old = make_client(client_id="old-client")
        new = make_client(client_id="new-client", age=dt.timedelta(hours=1))
        other = make_client(client_id="app-client", description="URnetwork on macOS")
        # keep the account over the 90% guard with online CI clients that are
        # not candidates
        online = [
            make_client(connected=True, client_id="online-%d" % i) for i in range(7)
        ]
        state.clients = [old, new, other] + online
        output = self.run_cleanup(apply=True)
        calls = self.remove_calls()
        self.assertEqual(len(calls), 1)
        self.assertEqual(calls[0][2], {"client_ids": ["old-client"]})
        self.assertEqual(calls[0][3], "Bearer stub-jwt")
        self.assertIn("removal accepted for 1 clients", output)

    def test_apply_reports_a_queued_removal(self):
        state.clients = [make_client()]
        state.remove_response = {"scheduled": True, "scheduled_for": "2026-12-04T13:05:00Z"}
        output = self.run_cleanup(apply=True)
        self.assertIn("queued", output)

    def test_guard_trips_and_removes_nothing(self):
        state.clients = [make_client()] + [
            make_client(description="URnetwork on macOS", client_id="app-%d" % i) for i in range(9)
        ]
        with self.assertRaises(cleanup.CleanupError) as caught:
            self.run_cleanup(apply=True)
        self.assertIn("refusing to act", str(caught.exception))
        self.assertEqual(self.remove_calls(), [])

    def test_login_verification_fails(self):
        state.login = {"verification_required": {"user_auth": "ci-user"}}
        with self.assertRaises(cleanup.CleanupError) as caught:
            self.run_cleanup(apply=True)
        self.assertIn("verification", str(caught.exception))
        self.assertEqual(self.remove_calls(), [])

    def test_login_error_fails(self):
        state.login = {"error": {"message": "wrong password"}}
        with self.assertRaises(cleanup.CleanupError) as caught:
            self.run_cleanup(apply=True)
        self.assertIn("login failed", str(caught.exception))

    def test_production_account_refused(self):
        state.login = {"network": {"by_jwt": "stub-jwt", "name": "mesocyclone"}}
        with self.assertRaises(cleanup.CleanupError) as caught:
            self.run_cleanup(apply=True)
        self.assertIn("production deny list", str(caught.exception))
        self.assertEqual(self.remove_calls(), [])

    def test_missing_credentials_fail(self):
        with self.assertRaises(cleanup.CleanupError):
            with contextlib.redirect_stdout(self.out):
                cleanup.run(self.api, "", "", NOW, True)

    def test_unexpected_response_fails(self):
        state.login = ["not", "an", "object"]
        with self.assertRaises(cleanup.CleanupError) as caught:
            self.run_cleanup(apply=True)
        self.assertIn("unexpected response", str(caught.exception))

    def test_list_api_error_fails(self):
        state.list_status = 500
        with self.assertRaises(cleanup.CleanupError) as caught:
            self.run_cleanup(apply=True)
        self.assertIn("HTTP 500", str(caught.exception))

    def test_remove_api_error_fails(self):
        state.clients = [make_client()]
        state.remove_status = 429
        with self.assertRaises(cleanup.CleanupError) as caught:
            self.run_cleanup(apply=True)
        self.assertIn("HTTP 429", str(caught.exception))

    def test_remove_in_progress_fails(self):
        state.clients = [make_client()]
        state.remove_response = {"already_in_progress": True}
        with self.assertRaises(cleanup.CleanupError) as caught:
            self.run_cleanup(apply=True)
        self.assertIn("in progress", str(caught.exception))

    def test_output_has_no_ids_token_or_password(self):
        state.clients = [make_client(client_id="secret-client-id")]
        output = self.run_cleanup(apply=False)
        for forbidden in ("secret-client-id", "stub-jwt", "ci-password"):
            self.assertNotIn(forbidden, output)


class MainTests(unittest.TestCase):
    def test_missing_credentials_exit_1(self):
        env = {key: value for key, value in os.environ.items() if key not in ("GAUNTLET_USER", "GAUNTLET_PW")}
        with unittest.mock.patch.dict(os.environ, env, clear=True):
            with contextlib.redirect_stdout(io.StringIO()):
                self.assertEqual(cleanup.main(["--apply"]), 1)

    def test_success_exit_0(self):
        state.clients = [make_client(age=dt.timedelta(hours=72))]
        real_api = cleanup.Api
        with unittest.mock.patch.object(cleanup, "Api", lambda: real_api(api_url())):
            with unittest.mock.patch.dict(os.environ, {"GAUNTLET_USER": "u", "GAUNTLET_PW": "p"}):
                with contextlib.redirect_stdout(io.StringIO()):
                    self.assertEqual(cleanup.main(["--apply"]), 0)

    def test_guard_failure_exit_1(self):
        state.clients = [make_client(description="URnetwork on macOS")]
        real_api = cleanup.Api
        with unittest.mock.patch.object(cleanup, "Api", lambda: real_api(api_url())):
            with unittest.mock.patch.dict(os.environ, {"GAUNTLET_USER": "u", "GAUNTLET_PW": "p"}):
                with contextlib.redirect_stdout(io.StringIO()):
                    self.assertEqual(cleanup.main(["--apply"]), 1)


import unittest.mock  # noqa: E402  (used by MainTests above)

if __name__ == "__main__":
    unittest.main(verbosity=2)
