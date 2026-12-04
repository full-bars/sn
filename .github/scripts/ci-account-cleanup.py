#!/usr/bin/env python3
"""Remove stale CI-created devices from the shared CI test account.

The workflows that run a provider on the shared test account (GAUNTLET_USER /
GAUNTLET_PW) register one client per container, VM or runner and never remove
it: about 12400 clients in a month, after which the server refuses new
registrations with the client limit. This script removes a client only when all
three hold:

  * it has no live connection (every connection carries a disconnect time),
  * it was created more than 48 hours ago,
  * its description is one a CI provider build sends (is_ci_created below, each
    shape taken from the mint code: "provider" and "provider <os> <version>" in
    this repo's miner/client_jwt_hotrestart.go and clientauth/provider_key.go,
    and "<label> [<version>]" in provider/main.go providerDescription on the
    3.23-derived lines).

It removes at most 5000 per run, oldest first, and refuses to act unless at
least 90% of the account's clients look CI-created. The test account is CI-only
(a manual cleanup on 2026-12-04 removed 12282 of 12425 clients as idle), so it
clears 90% easily; a personal account is dominated by app devices and fails.
Unrecognised clients are never removed, so the headroom only decides whether the
run proceeds, never what it touches.

Credentials come from GAUNTLET_USER and GAUNTLET_PW in the environment, never
from the command line. The log of this repo is public, so it prints counts only:
never a password, a token, a client id or a host name.

Usage: ci-account-cleanup.py [--apply]
Exit codes: 0 = done (including nothing to do), 1 = a guard or API failure.
"""

import argparse
import datetime as dt
import json
import os
import re
import sys
import urllib.error
import urllib.request

API = "https://api.bringyour.com"
HTTP_TIMEOUT = 60

# A client must be at least this old before it may be removed, so the clients of
# the run that is executing right now are never candidates.
MIN_AGE = dt.timedelta(hours=48)
MAX_REMOVE = 5000
GUARD_PERCENT = 90
# Names the other workflows already refuse to touch: production, the fork, and
# the production fleet account by the name the macOS job checks for.
PRODUCTION_NAMES = frozenset({"production", "full-bars", "mesocyclone"})


class CleanupError(Exception):
    """A failure that must stop the run with a short message."""


def _parse_time(value):
    """Parse an RFC 3339 timestamp. Fractional seconds are trimmed to six digits
    because fromisoformat accepts only 3 or 6; no zone means UTC."""
    text = str(value or "").strip()
    if text.endswith("Z"):
        text = text[:-1] + "+00:00"
    match = re.match(r"^(\d{4}-\d{2}-\d{2}T\d{2}:\d{2}:\d{2})(\.\d+)?(.*)$", text)
    if not match:
        raise ValueError("not an RFC 3339 timestamp")
    fraction = match.group(2) or ""
    if fraction:
        fraction = "." + fraction[1:][:6].ljust(6, "0")
    stamp = dt.datetime.fromisoformat(match.group(1) + fraction + (match.group(3) or ""))
    if stamp.tzinfo is None:
        stamp = stamp.replace(tzinfo=dt.timezone.utc)
    return stamp.astimezone(dt.timezone.utc)


# --- what a CI registration looks like -------------------------------------
#
# provider/main.go providerDescription on the 3.23-derived lines sends
# "<label> [<version>]", where the label is the configured node name, the host
# name, a redacted public IP, or a bare "provider" when the host name is a
# container id and no public IP was resolved. The labels CI produces are the
# container id itself, the redacted IP, the node names the workflows set, and a
# GitHub-hosted runner host name.
_REDACTED_IP = r"\d{1,3}\.x\.x\.\d{1,3}"
_CONTAINER_ID = re.compile(r"^[0-9a-f]{12}$")
_RUNNER_HOST = re.compile(
    r"^(fv-az[0-9a-z-]*|runnervm[0-9a-z-]*|ip-\d{1,3}-\d{1,3}-\d{1,3}-\d{1,3}"
    r"|Mac-[0-9A-Za-z.-]+|EC2AMAZ-[0-9A-Za-z-]+)$"
)
_LABEL_FORM = re.compile(
    r"^(?P<label>.+?)(?: @ " + _REDACTED_IP + r")? \[(?P<version>[^\]]*)\]$"
)
_MINER_OS_FORM = re.compile(r"^provider (linux|darwin|windows|freebsd|openbsd)( .*)?$")
# URNETWORK_NODE_NAME values the workflows set on the provider containers.
CI_NODE_NAMES = frozenset({"urfix-turbo", "urfix-auto", "urfix-lowmem", "urfix-soak", "dsk"})


def is_ci_created(client):
    """True when the client carries a provider build's registration shape.

    A device the apps register never matches: their descriptions are people and
    platform names, not these forms. device_spec is required empty because every
    provider mint in all four lines sends "" (clientauth/session.go,
    clientauth/fresh_registration.go, provider/main.go)."""
    if client.get("source_client_id"):
        return False
    if (client.get("device_spec") or "").strip():
        return False
    description = (client.get("description") or "").strip()
    if description == "provider" or _MINER_OS_FORM.match(description):
        return True
    match = _LABEL_FORM.match(description)
    if not match:
        return False
    label = match.group("label")
    return (
        label == "provider"
        or label in CI_NODE_NAMES
        or bool(_CONTAINER_ID.match(label))
        or bool(_RUNNER_HOST.match(label))
        or bool(re.fullmatch(_REDACTED_IP, label))
    )


def is_offline(client):
    """True when no connection of the client is still open."""
    for connection in client.get("connections") or []:
        if not connection.get("disconnect_time"):
            return False
    return True


def build_plan(clients, now):
    """Count what the account holds and pick the clients this run would remove."""
    total = len(clients)
    ci_like = 0
    offline = 0
    old_enough = 0
    eligible = []
    unknown_time = 0
    cutoff = now - MIN_AGE
    for client in clients:
        if not is_ci_created(client):
            continue
        ci_like += 1
        if not is_offline(client):
            continue
        offline += 1
        try:
            created = _parse_time(client.get("create_time"))
        except ValueError:
            unknown_time += 1
            continue
        if cutoff <= created:
            continue
        old_enough += 1
        eligible.append((created, str(client.get("client_id") or "")))
    eligible.sort(key=lambda pair: pair[0])
    selected = [client_id for _, client_id in eligible[:MAX_REMOVE] if client_id]
    return {
        "total": total,
        "ci_like": ci_like,
        "offline": offline,
        "old_enough": old_enough,
        "eligible": len(eligible),
        "selected": selected,
        "unknown_time": unknown_time,
    }


def guard_ok(plan):
    """Nearly every client must look CI-created before anything is removed."""
    if plan["total"] == 0:
        return True
    return plan["ci_like"] * 100 >= plan["total"] * GUARD_PERCENT


def _percent(part, whole):
    if whole == 0:
        return 100.0
    return 100.0 * part / whole


def report_plan(plan):
    print("clients on the account: %d" % plan["total"], flush=True)
    print(
        "  ci-created: %d (%.1f%%), other: %d"
        % (plan["ci_like"], _percent(plan["ci_like"], plan["total"]), plan["total"] - plan["ci_like"]),
        flush=True,
    )
    print("  ci-created and offline: %d" % plan["offline"], flush=True)
    print("  ci-created, offline and older than 48h: %d" % plan["old_enough"], flush=True)
    if plan["unknown_time"]:
        print("  skipped for an unreadable create_time: %d" % plan["unknown_time"], flush=True)
    print("  selected this run (cap %d, oldest first): %d" % (MAX_REMOVE, len(plan["selected"])), flush=True)


# --- api --------------------------------------------------------------------

class Api:
    def __init__(self, base=API):
        self.base = base.rstrip("/")

    def call(self, method, path, body=None, jwt=None):
        headers = {"Accept": "application/json", "User-Agent": "urnetwork-ci-account-cleanup"}
        data = None
        if body is not None:
            data = json.dumps(body).encode()
            headers["Content-Type"] = "application/json"
        if jwt:
            headers["Authorization"] = "Bearer " + jwt
        request = urllib.request.Request(self.base + path, data=data, headers=headers, method=method)
        try:
            with urllib.request.urlopen(request, timeout=HTTP_TIMEOUT) as response:
                payload = json.load(response)
        except urllib.error.HTTPError as error:
            raise CleanupError(_api_error_text(error)) from None
        except (urllib.error.URLError, OSError, ValueError) as error:
            raise CleanupError("api request failed: %s" % str(error)[:200]) from None
        if not isinstance(payload, dict):
            raise CleanupError("api returned an unexpected response")
        return payload


def _api_error_text(error):
    detail = ""
    try:
        payload = json.loads(error.read(2048).decode("utf-8", "replace"))
        detail = str((payload.get("error") or {}).get("message") or "").strip()
    except Exception:
        detail = ""
    text = "api error: HTTP %s" % getattr(error, "code", "?")
    return text + (": " + detail[:200] if detail else "")


def login(api, user, password):
    if not user or not password:
        raise CleanupError("GAUNTLET_USER and GAUNTLET_PW must be set")
    result = api.call("POST", "/auth/login-with-password", {"user_auth": user, "password": password})
    network = result.get("network") or {}
    jwt = network.get("by_jwt")
    if not jwt:
        if result.get("verification_required"):
            raise CleanupError("login asks for a verification code; this job cannot answer it")
        message = str((result.get("error") or {}).get("message") or "").strip()
        raise CleanupError("login failed" + (": " + message[:200] if message else ""))
    name = str(network.get("name") or "").strip().lower()
    if name in PRODUCTION_NAMES:
        raise CleanupError("refusing to clean: the account is on the production deny list")
    return jwt


def list_clients(api, jwt):
    result = api.call("GET", "/network/clients", jwt=jwt)
    clients = result.get("clients")
    if clients is None:
        clients = []
    if not isinstance(clients, list):
        raise CleanupError("api returned an unexpected clients list")
    return clients


def remove_clients(api, jwt, client_ids):
    result = api.call("POST", "/network/remove-clients", {"client_ids": client_ids}, jwt=jwt)
    if result.get("already_in_progress") or result.get("too_many_concurrent_runs"):
        raise CleanupError("the server already has a bulk removal in progress; nothing was scheduled")
    return result


def run(api, user, password, now, apply):
    jwt = login(api, user, password)
    plan = build_plan(list_clients(api, jwt), now)
    report_plan(plan)
    if not guard_ok(plan):
        raise CleanupError(
            "refusing to act: only %.1f%% of clients look CI-created (need at least %d%%)"
            % (_percent(plan["ci_like"], plan["total"]), GUARD_PERCENT)
        )
    if not plan["selected"]:
        print("nothing to remove", flush=True)
        return
    if not apply:
        print("dry run: nothing removed (pass --apply to remove)", flush=True)
        return
    result = remove_clients(api, jwt, plan["selected"])
    if result.get("scheduled"):
        print(
            "removal queued for %d clients (scheduled_for %s)"
            % (len(plan["selected"]), result.get("scheduled_for") or "unknown"),
            flush=True,
        )
    else:
        print("removal accepted for %d clients" % len(plan["selected"]), flush=True)


def main(argv=None):
    parser = argparse.ArgumentParser(description="Remove stale CI-created clients from the CI test account.")
    parser.add_argument("--apply", action="store_true", help="remove the selected clients (default: report only)")
    args = parser.parse_args(argv)
    try:
        run(
            Api(),
            os.environ.get("GAUNTLET_USER", ""),
            os.environ.get("GAUNTLET_PW", ""),
            dt.datetime.now(dt.timezone.utc),
            args.apply,
        )
    except CleanupError as error:
        print("cleanup failed: %s" % error, flush=True)
        return 1
    return 0


if __name__ == "__main__":
    sys.exit(main())
