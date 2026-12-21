#!/usr/bin/env python3
"""Deterministic fixture tests for scripts/runtime-intake.sh and scripts/sync-tripwire.sh.

Runs completely offline using temporary local git repositories and a mock gh binary.
"""

import hashlib
import http.server
import json
import os
import re
import shutil
import stat
import subprocess
import tempfile
import threading
import unittest
from pathlib import Path

REPO_ROOT = Path(__file__).resolve().parent.parent
INTAKE_SCRIPT = REPO_ROOT / "scripts" / "runtime-intake.sh"
TRIPWIRE_SCRIPT = REPO_ROOT / "scripts" / "sync-tripwire.sh"
WORKFLOW_FILE = REPO_ROOT / ".github" / "workflows" / "runtime-intake.yml"


def run_cmd(cmd, cwd=None, env=None, check=True):
    merged_env = os.environ.copy()
    if env:
        merged_env.update(env)
    return subprocess.run(
        cmd,
        cwd=cwd,
        env=merged_env,
        text=True,
        capture_output=True,
        check=check,
    )


def git(cwd, *args, check=True):
    return run_cmd(["git", "-C", str(cwd), *args], check=check)


def make_runtime_doc(spec_version, review_sha=None):
    if review_sha is None:
        review_sha = hashlib.sha256(f"review-{spec_version}".encode()).hexdigest()
    doc = {
        "schema": "urnetwork-mainnet-fleet-runtime-authority-v1",
        "native_chain": "Bittensor",
        "runtime_version": {
            "specName": "node-subtensor",
            "specVersion": spec_version,
            "transactionVersion": 3,
            "stateVersion": 1,
        },
        "runtime_review_sha256": review_sha,
    }
    return (json.dumps(doc, indent=2) + "\n").encode("utf-8")


def readme_table(rows):
    lines = [
        "# Mainnet fleet runtime authority",
        "",
        "## Published",
        "",
        "| Runtime | Document | SHA-256 | Published |",
        "| --- | --- | --- | --- |",
    ]
    for rt, sha in rows:
        lines.append(
            f"| `node-subtensor` {rt}/3/1 | [`runtime-{rt}.json`](runtime-{rt}.json) | `{sha}` | 2026-12-21 |"
        )
    lines.append("")
    return "\n".join(lines)


class FakeDiscordWebhookServer:
    """Local-only HTTP server capturing Discord webhook POST payloads for tests."""

    def __init__(self, status_code=204):
        self.status_code = status_code
        self.requests = []
        outer = self

        class Handler(http.server.BaseHTTPRequestHandler):
            def do_POST(self):
                length = int(self.headers.get("Content-Length", "0"))
                raw_body = self.rfile.read(length)
                parsed = json.loads(raw_body.decode("utf-8"))
                outer.requests.append(
                    {
                        "path": self.path,
                        "content_type": self.headers.get("Content-Type", ""),
                        "user_agent": self.headers.get("User-Agent", ""),
                        "json": parsed,
                    }
                )
                self.send_response(outer.status_code)
                self.end_headers()

            def log_message(self, format, *args):
                pass

        self._server = http.server.ThreadingHTTPServer(("127.0.0.1", 0), Handler)
        self._thread = threading.Thread(target=self._server.serve_forever, daemon=True)

    @property
    def url(self):
        host, port = self._server.server_address
        return f"http://{host}:{port}/api/webhooks/000000/test-secret-token"

    def __enter__(self):
        self._thread.start()
        return self

    def __exit__(self, exc_type, exc, tb):
        self._server.shutdown()
        self._server.server_close()
        self._thread.join(timeout=5)


class RuntimeIntakeFixtureTest(unittest.TestCase):
    def setUp(self):
        self.tmp = Path(tempfile.mkdtemp(prefix="runtime-intake-test-"))
        self.origin_bare = self.tmp / "origin.git"
        self.upstream_bare = self.tmp / "upstream.git"
        self.work_repo = self.tmp / "work"
        self.up_work = self.tmp / "up-work"
        self.gh_log = self.tmp / "gh-calls.log"
        self.gh_bin = self.tmp / "mock-gh"

        git(self.tmp, "init", "--bare", "-b", "main", str(self.origin_bare))
        git(self.tmp, "init", "--bare", "-b", "main", str(self.upstream_bare))
        git(self.tmp, "init", "-b", "main", str(self.work_repo))
        for repo in (self.work_repo,):
            git(repo, "config", "user.name", "test-bot")
            git(repo, "config", "user.email", "test@example.invalid")
            git(repo, "config", "commit.gpgsign", "false")

        # Seed base repository with runtime 507 and fork-style commit-pinned quic-go replace.
        doc507 = make_runtime_doc(507)
        sha507 = hashlib.sha256(doc507).hexdigest()
        (self.work_repo / "go.mod").write_text(
            "module github.com/urfoundation/sn\n\n"
            "go 1.27.5\n\n"
            "require (\n"
            "\tgithub.com/urnetwork/quic-go v0.0.0 // indirect\n"
            ")\n\n"
            "replace github.com/urnetwork/quic-go => github.com/urnetwork/quic-go v0.0.0-20261123174147-dea870c3e5e6\n",
            encoding="utf-8",
        )
        (self.work_repo / "crv4").mkdir()
        (self.work_repo / "crv4" / "runtime_profile.go").write_text(
            "package crv4\n// runtimes: 507\n", encoding="utf-8"
        )
        (self.work_repo / "miner").mkdir()
        (self.work_repo / "miner" / "FLEET-MAINNET-RUNTIME.md").write_text(
            f"Current: runtime-507.json ({sha507})\n", encoding="utf-8"
        )
        (self.work_repo / "miner" / "direct_slot.go").write_text(
            "package miner\n// direct slot keeps extender\n", encoding="utf-8"
        )
        auth_dir = self.work_repo / "mainnet" / "fleet-runtime-authority"
        auth_dir.mkdir(parents=True)
        (auth_dir / "runtime-507.json").write_bytes(doc507)
        (auth_dir / "README.md").write_text(readme_table([(507, sha507)]), encoding="utf-8")

        git(self.work_repo, "add", ".")
        git(self.work_repo, "commit", "-m", "init: base fork with runtime 507")
        git(self.work_repo, "remote", "add", "origin", str(self.origin_bare))
        git(self.work_repo, "push", "-u", "origin", "main")
        git(self.work_repo, "remote", "add", "upstream", str(self.upstream_bare))
        git(self.work_repo, "push", "upstream", "main")

        # Clone upstream working tree so we can add upstream commits cleanly.
        git(self.tmp, "clone", str(self.upstream_bare), str(self.up_work))
        git(self.up_work, "config", "user.name", "upstream-dev")
        git(self.up_work, "config", "user.email", "upstream@example.invalid")
        git(self.up_work, "config", "commit.gpgsign", "false")
        self.base_sha507 = sha507

        self._write_mock_gh(existing_pr_branches=set())

    def tearDown(self):
        shutil.rmtree(self.tmp, ignore_errors=True)

    def _write_mock_gh(self, existing_pr_branches, fail_list=False, fail_create_heads=None):
        branches_json = json.dumps(sorted(existing_pr_branches))
        fail_create_json = json.dumps(sorted(fail_create_heads or []))
        script = f"""#!/usr/bin/env python3
import json
import sys

log_path = {str(self.gh_log)!r}
existing = set({branches_json})
fail_list = {bool(fail_list)!r}
fail_create = set({fail_create_json})

with open(log_path, "a", encoding="utf-8") as f:
    f.write(json.dumps(sys.argv[1:]) + "\\n")

args = sys.argv[1:]
if len(args) >= 2 and args[0] == "pr" and args[1] == "list":
    if fail_list:
        print("simulated GitHub API outage", file=sys.stderr)
        sys.exit(1)
    head = ""
    if "--head" in args:
        head = args[args.index("--head") + 1]
    if head in existing:
        print(json.dumps([{{"number": 42, "url": f"https://example.invalid/pr/42"}}]))
    else:
        print("[]")
    sys.exit(0)
if len(args) >= 2 and args[0] == "pr" and args[1] == "create":
    head = args[args.index("--head") + 1] if "--head" in args else ""
    if head in fail_create:
        print("simulated gh pr create failure", file=sys.stderr)
        sys.exit(1)
    print("https://example.invalid/pr/99")
    sys.exit(0)
sys.exit(1)
"""
        self.gh_bin.write_text(script, encoding="utf-8")
        self.gh_bin.chmod(self.gh_bin.stat().st_mode | stat.S_IXUSR)

    def _add_upstream_runtime(self, rt, readme_sha_override=None, review_sha=None, omit_readme_row=False):
        doc = make_runtime_doc(rt, review_sha=review_sha)
        actual_sha = hashlib.sha256(doc).hexdigest()
        table_sha = readme_sha_override if readme_sha_override is not None else actual_sha

        # Commit 1: crv4 admission table for runtime <rt>
        (self.up_work / "crv4" / f"runtime{rt}_metadata_test.go").write_text(
            f"package crv4\n// runtime {rt}\n", encoding="utf-8"
        )
        git(self.up_work, "add", f"crv4/runtime{rt}_metadata_test.go")
        git(self.up_work, "commit", "-m", f"Admit enacted runtime {rt}")

        # Commit 2: authority document + README + fleet test
        auth_dir = self.up_work / "mainnet" / "fleet-runtime-authority"
        (auth_dir / f"runtime-{rt}.json").write_bytes(doc)
        if not omit_readme_row:
            existing_readme = (auth_dir / "README.md").read_text(encoding="utf-8")
            row = f"| `node-subtensor` {rt}/3/1 | [`runtime-{rt}.json`](runtime-{rt}.json) | `{table_sha}` | 2026-12-21 |\n"
            (auth_dir / "README.md").write_text(existing_readme + row, encoding="utf-8")
        (self.up_work / "crv4" / f"runtime{rt}_fleet_test.go").write_text(
            f"package crv4\n// fleet test runtime {rt}\n", encoding="utf-8"
        )
        git(self.up_work, "add", ".")
        git(self.up_work, "commit", "-m", f"Fill fleet runtime authority for runtime {rt}")
        git(self.up_work, "push", "origin", "main")
        return actual_sha

    def test_dry_run_verifies_and_renders_pr_without_pushing(self):
        sha601 = self._add_upstream_runtime(601)
        out_dir = self.tmp / "out"
        res = run_cmd(
            [
                "bash",
                str(INTAKE_SCRIPT),
                "--repo-dir",
                str(self.work_repo),
                "--base-ref",
                "origin/main",
                "--upstream-url",
                str(self.upstream_bare),
                "--dry-run",
                "--test-cmd",
                "test -f mainnet/fleet-runtime-authority/runtime-601.json",
                "--output-dir",
                str(out_dir),
                "--gh-bin",
                str(self.gh_bin),
            ]
        )
        self.assertIn("DRY-RUN: would push branch 'chore/runtime-601-intake'", res.stdout)
        body_path = out_dir / "pr-body-runtime-601.md"
        self.assertTrue(body_path.exists())
        body = body_path.read_text(encoding="utf-8")
        self.assertIn(sha601, body)
        self.assertIn("No chain runtime is adopted automatically", body)
        self.assertIn("needs-fleet-deploy", body)
        self.assertNotIn("\u2014", body)  # No em dashes.

        # Confirm nothing was pushed to origin.
        heads = git(self.origin_bare, "for-each-ref", "--format=%(refname)", "refs/heads/").stdout.splitlines()
        self.assertEqual(heads, ["refs/heads/main"])

    def test_live_run_pushes_intake_branch_and_opens_pr_without_auto_labels(self):
        sha601 = self._add_upstream_runtime(601)
        origin_main_before = git(self.origin_bare, "rev-parse", "refs/heads/main").stdout.strip()

        res = run_cmd(
            [
                "bash",
                str(INTAKE_SCRIPT),
                "--repo-dir",
                str(self.work_repo),
                "--base-ref",
                "origin/main",
                "--upstream-url",
                str(self.upstream_bare),
                "--test-cmd",
                "test -f crv4/runtime601_metadata_test.go",
                "--gh-bin",
                str(self.gh_bin),
            ]
        )
        self.assertIn("processed=1 skipped=0 failures=0", res.stdout)

        # origin/main MUST NOT move, and no tags may be created.
        origin_main_after = git(self.origin_bare, "rev-parse", "refs/heads/main").stdout.strip()
        self.assertEqual(origin_main_before, origin_main_after)
        tags = git(self.origin_bare, "tag").stdout.strip()
        self.assertEqual(tags, "")

        # chore/runtime-601-intake MUST exist and carry verified runtime-601.json.
        branch_doc = git(
            self.origin_bare, "show", "refs/heads/chore/runtime-601-intake:mainnet/fleet-runtime-authority/runtime-601.json"
        ).stdout.encode("utf-8")
        self.assertEqual(hashlib.sha256(branch_doc).hexdigest(), sha601)

        # Verify gh pr create call had no --label arguments.
        calls = [json.loads(line) for line in self.gh_log.read_text(encoding="utf-8").splitlines()]
        create_calls = [c for c in calls if c[:2] == ["pr", "create"]]
        self.assertEqual(len(create_calls), 1)
        create_args = create_calls[0]
        self.assertIn("--head", create_args)
        self.assertEqual(create_args[create_args.index("--head") + 1], "chore/runtime-601-intake")
        self.assertEqual(create_args[create_args.index("--base") + 1], "main")
        self.assertNotIn("--label", create_args)

    def test_skips_when_open_pr_already_exists(self):
        self._add_upstream_runtime(601)
        self._write_mock_gh(existing_pr_branches={"chore/runtime-601-intake"})

        res = run_cmd(
            [
                "bash",
                str(INTAKE_SCRIPT),
                "--repo-dir",
                str(self.work_repo),
                "--base-ref",
                "origin/main",
                "--upstream-url",
                str(self.upstream_bare),
                "--test-cmd",
                "true",
                "--gh-bin",
                str(self.gh_bin),
            ]
        )
        self.assertIn("Skipping runtime 601: open pull request already exists", res.stdout)
        self.assertIn("processed=0 skipped=1 failures=0", res.stdout)

        heads = git(self.origin_bare, "for-each-ref", "--format=%(refname)", "refs/heads/").stdout.splitlines()
        self.assertEqual(heads, ["refs/heads/main"])

    def test_refuses_sha256_mismatch(self):
        wrong_sha = "0" * 64
        self._add_upstream_runtime(601, readme_sha_override=wrong_sha)

        res = run_cmd(
            [
                "bash",
                str(INTAKE_SCRIPT),
                "--repo-dir",
                str(self.work_repo),
                "--base-ref",
                "origin/main",
                "--upstream-url",
                str(self.upstream_bare),
                "--test-cmd",
                "true",
                "--gh-bin",
                str(self.gh_bin),
            ],
            check=False,
        )
        self.assertNotEqual(res.returncode, 0)
        self.assertIn("SHA-256 mismatch", res.stderr)
        heads = git(self.origin_bare, "for-each-ref", "--format=%(refname)", "refs/heads/").stdout.splitlines()
        self.assertEqual(heads, ["refs/heads/main"])

    def test_refuses_pending_placeholder_digests(self):
        self._add_upstream_runtime(601, review_sha="PENDING_SHA256_OF_SIGNED_OFF_RUNTIME_601_REVIEW")

        res = run_cmd(
            [
                "bash",
                str(INTAKE_SCRIPT),
                "--repo-dir",
                str(self.work_repo),
                "--base-ref",
                "origin/main",
                "--upstream-url",
                str(self.upstream_bare),
                "--test-cmd",
                "true",
                "--gh-bin",
                str(self.gh_bin),
            ],
            check=False,
        )
        self.assertNotEqual(res.returncode, 0)
        self.assertIn("runtime_review_sha256 is not a finalized", res.stderr)

    def test_refuses_missing_readme_row(self):
        self._add_upstream_runtime(601, omit_readme_row=True)

        res = run_cmd(
            [
                "bash",
                str(INTAKE_SCRIPT),
                "--repo-dir",
                str(self.work_repo),
                "--base-ref",
                "origin/main",
                "--upstream-url",
                str(self.upstream_bare),
                "--test-cmd",
                "true",
                "--gh-bin",
                str(self.gh_bin),
            ],
            check=False,
        )
        self.assertNotEqual(res.returncode, 0)
        self.assertIn("no Published table row found", res.stderr)

    def test_ignores_commits_touching_forbidden_paths(self):
        self._add_upstream_runtime(601)
        # Add an upstream commit mentioning runtime 601 that also edits miner/direct_slot.go and go.mod.
        (self.up_work / "miner" / "direct_slot.go").write_text(
            "package miner\n// BAD: moved extender to proxy slot\n", encoding="utf-8"
        )
        (self.up_work / "go.mod").write_text(
            "module github.com/urfoundation/sn\n\ngo 1.27.5\n\nreplace github.com/urnetwork/quic-go => ../quic-go\n",
            encoding="utf-8",
        )
        git(self.up_work, "add", ".")
        git(self.up_work, "commit", "-m", "runtime 601: unrelated forbidden miner and quic-go change")
        git(self.up_work, "push", "origin", "main")

        res = run_cmd(
            [
                "bash",
                str(INTAKE_SCRIPT),
                "--repo-dir",
                str(self.work_repo),
                "--base-ref",
                "origin/main",
                "--upstream-url",
                str(self.upstream_bare),
                "--test-cmd",
                "true",
                "--gh-bin",
                str(self.gh_bin),
            ]
        )
        self.assertEqual(res.returncode, 0)
        direct_slot = git(
            self.origin_bare, "show", "refs/heads/chore/runtime-601-intake:miner/direct_slot.go"
        ).stdout
        self.assertNotIn("BAD", direct_slot)
        gomod = git(self.origin_bare, "show", "refs/heads/chore/runtime-601-intake:go.mod").stdout
        self.assertNotIn("../quic-go", gomod)

    def test_failing_tests_prevent_push_and_pr(self):
        self._add_upstream_runtime(601)
        res = run_cmd(
            [
                "bash",
                str(INTAKE_SCRIPT),
                "--repo-dir",
                str(self.work_repo),
                "--base-ref",
                "origin/main",
                "--upstream-url",
                str(self.upstream_bare),
                "--test-cmd",
                "exit 1",
                "--gh-bin",
                str(self.gh_bin),
            ],
            check=False,
        )
        self.assertNotEqual(res.returncode, 0)
        self.assertIn("tests failed for runtime 601", res.stderr)
        heads = git(self.origin_bare, "for-each-ref", "--format=%(refname)", "refs/heads/").stdout.splitlines()
        self.assertEqual(heads, ["refs/heads/main"])

    def test_one_pr_per_runtime(self):
        # Put 601 and 602 in separate non-overlapping sections of README so both
        # cherry-pick cleanly onto base independently, proving one PR per runtime.
        auth_dir = self.up_work / "mainnet" / "fleet-runtime-authority"
        readme_path = auth_dir / "README.md"
        base_readme = readme_path.read_text(encoding="utf-8")

        doc601 = make_runtime_doc(601)
        sha601 = hashlib.sha256(doc601).hexdigest()
        doc602 = make_runtime_doc(602)
        sha602 = hashlib.sha256(doc602).hexdigest()

        # Seed a separator block in both base and upstream so 601 (top) and 602 (bottom)
        # do not share a diff hunk context.
        spacer = "\n".join(["<!-- spacer -->"] * 8) + "\n"
        (self.work_repo / "mainnet" / "fleet-runtime-authority" / "README.md").write_text(
            base_readme + spacer + "| Placeholder | `none` | `0` | 2026-12-21 |\n",
            encoding="utf-8",
        )
        git(self.work_repo, "add", "mainnet/fleet-runtime-authority/README.md")
        git(self.work_repo, "commit", "-m", "docs: add spacer")
        git(self.work_repo, "push", "origin", "main")
        git(self.work_repo, "push", "upstream", "main")
        git(self.up_work, "pull", "--ff-only", "origin", "main")

        # Runtime 601 edits top of table.
        (self.up_work / "crv4" / "runtime601_metadata_test.go").write_text("package crv4\n", encoding="utf-8")
        (auth_dir / "runtime-601.json").write_bytes(doc601)
        cur = readme_path.read_text(encoding="utf-8")
        row601 = f"| `node-subtensor` 601/3/1 | [`runtime-601.json`](runtime-601.json) | `{sha601}` | 2026-12-21 |\n"
        readme_path.write_text(cur.replace("<!-- spacer -->", row601 + "<!-- spacer -->", 1), encoding="utf-8")
        git(self.up_work, "add", ".")
        git(self.up_work, "commit", "-m", "Admit and publish runtime 601")

        # Runtime 602 edits bottom of table.
        (self.up_work / "crv4" / "runtime602_metadata_test.go").write_text("package crv4\n", encoding="utf-8")
        (auth_dir / "runtime-602.json").write_bytes(doc602)
        cur = readme_path.read_text(encoding="utf-8")
        row602 = f"| `node-subtensor` 602/3/1 | [`runtime-602.json`](runtime-602.json) | `{sha602}` | 2026-12-21 |\n"
        readme_path.write_text(cur + row602, encoding="utf-8")
        git(self.up_work, "add", ".")
        git(self.up_work, "commit", "-m", "Admit and publish runtime 602")
        git(self.up_work, "push", "origin", "main")

        res = run_cmd(
            [
                "bash",
                str(INTAKE_SCRIPT),
                "--repo-dir",
                str(self.work_repo),
                "--base-ref",
                "origin/main",
                "--upstream-url",
                str(self.upstream_bare),
                "--test-cmd",
                "true",
                "--gh-bin",
                str(self.gh_bin),
            ]
        )
        self.assertIn("processed=2 skipped=0 failures=0", res.stdout)
        heads = sorted(
            git(self.origin_bare, "for-each-ref", "--format=%(refname)", "refs/heads/").stdout.splitlines()
        )
        self.assertEqual(
            heads,
            [
                "refs/heads/chore/runtime-601-intake",
                "refs/heads/chore/runtime-602-intake",
                "refs/heads/main",
            ],
        )

    def test_cherry_pick_conflict_aborts_cleanly_without_push(self):
        # 601 and 602 append adjacent lines to README.md; 601 cherry-picks cleanly,
        # while 602 conflicts on README.md and must abort without pushing 602.
        self._add_upstream_runtime(601)
        self._add_upstream_runtime(602)

        res = run_cmd(
            [
                "bash",
                str(INTAKE_SCRIPT),
                "--repo-dir",
                str(self.work_repo),
                "--base-ref",
                "origin/main",
                "--upstream-url",
                str(self.upstream_bare),
                "--test-cmd",
                "true",
                "--gh-bin",
                str(self.gh_bin),
            ],
            check=False,
        )
        self.assertNotEqual(res.returncode, 0)
        self.assertIn("cherry-pick conflict", res.stderr)
        self.assertIn("processed=1 skipped=0 failures=1", res.stdout)
        heads = sorted(
            git(self.origin_bare, "for-each-ref", "--format=%(refname)", "refs/heads/").stdout.splitlines()
        )
        self.assertEqual(
            heads,
            [
                "refs/heads/chore/runtime-601-intake",
                "refs/heads/main",
            ],
        )

    def test_later_runtime_neighbor_test_edit_does_not_leak_into_earlier_runtime(self):
        self._add_upstream_runtime(601)
        # Simulate runtime 602 updating runtime601_metadata_test.go as a neighbor assertion.
        (self.up_work / "crv4" / "runtime601_metadata_test.go").write_text(
            "package crv4\n// runtime 601 neighbor updated by 602\n", encoding="utf-8"
        )
        (self.up_work / "crv4" / "runtime602_metadata_test.go").write_text(
            "package crv4\n// runtime 602\n", encoding="utf-8"
        )
        git(self.up_work, "add", ".")
        git(self.up_work, "commit", "-m", "Admit enacted runtime 602")
        git(self.up_work, "push", "origin", "main")

        res = run_cmd(
            [
                "bash",
                str(INTAKE_SCRIPT),
                "--repo-dir",
                str(self.work_repo),
                "--base-ref",
                "origin/main",
                "--upstream-url",
                str(self.upstream_bare),
                "--runtime",
                "601",
                "--test-cmd",
                "true",
                "--gh-bin",
                str(self.gh_bin),
            ]
        )
        self.assertEqual(res.returncode, 0)
        # Ensure runtime 602's file was NOT pulled into chore/runtime-601-intake.
        tree_files = git(
            self.origin_bare, "ls-tree", "-r", "--name-only", "refs/heads/chore/runtime-601-intake"
        ).stdout.splitlines()
        self.assertIn("crv4/runtime601_metadata_test.go", tree_files)
        self.assertNotIn("crv4/runtime602_metadata_test.go", tree_files)

    def test_tripwire_rejects_local_quic_go_replace_and_forbidden_cherry_pick(self):
        # Clean base passes.
        clean_res = run_cmd(["bash", str(TRIPWIRE_SCRIPT), str(self.work_repo), "HEAD"], check=False)
        self.assertEqual(clean_res.returncode, 0, clean_res.stdout + clean_res.stderr)

        # Local ../quic-go replace fails.
        git(self.work_repo, "checkout", "-b", "bad-quic")
        (self.work_repo / "go.mod").write_text(
            "module github.com/urfoundation/sn\n\ngo 1.27.5\n\nreplace github.com/urnetwork/quic-go => ../quic-go\n",
            encoding="utf-8",
        )
        git(self.work_repo, "add", "go.mod")
        git(self.work_repo, "commit", "-m", "bad: local quic-go replace")
        bad_quic = run_cmd(["bash", str(TRIPWIRE_SCRIPT), str(self.work_repo), "HEAD"], check=False)
        self.assertEqual(bad_quic.returncode, 1)
        self.assertIn("local path '../quic-go'", bad_quic.stdout)

        # Unpinned v0.0.0 without pinned replace fails.
        git(self.work_repo, "checkout", "-b", "bad-unpinned", "main")
        (self.work_repo / "go.mod").write_text(
            "module github.com/urfoundation/sn\n\ngo 1.27.5\n\nrequire github.com/urnetwork/quic-go v0.0.0\n",
            encoding="utf-8",
        )
        git(self.work_repo, "add", "go.mod")
        git(self.work_repo, "commit", "-m", "bad: unpinned quic-go v0.0.0")
        bad_unpinned = run_cmd(["bash", str(TRIPWIRE_SCRIPT), str(self.work_repo), "HEAD"], check=False)
        self.assertEqual(bad_unpinned.returncode, 1)
        self.assertIn("unpinned v0.0.0", bad_unpinned.stdout)

        # Cherry-pick of forbidden extender commit fails when --base is provided.
        git(self.work_repo, "checkout", "-b", "bad-extender", "main")
        (self.work_repo / "crv4" / "note.txt").write_text("x\n", encoding="utf-8")
        git(self.work_repo, "add", "crv4/note.txt")
        git(
            self.work_repo,
            "commit",
            "-m",
            "bad: extender\n\n(cherry picked from commit f1f7ed05c6000000000000000000000000000000)",
        )
        bad_ext = run_cmd(
            ["bash", str(TRIPWIRE_SCRIPT), str(self.work_repo), "HEAD", "--base", "main"],
            check=False,
        )
        self.assertEqual(bad_ext.returncode, 1)
        self.assertIn("f1f7ed05c6", bad_ext.stdout)

    def test_two_stage_prepare_and_propose_without_running_upstream_code(self):
        sha601 = self._add_upstream_runtime(601)
        bundle_dir = self.tmp / "bundles"

        # Stage 1: prepare-only (no gh calls, no push)
        prep = run_cmd(
            [
                "bash",
                str(INTAKE_SCRIPT),
                "--repo-dir",
                str(self.work_repo),
                "--base-ref",
                "origin/main",
                "--upstream-url",
                str(self.upstream_bare),
                "--prepare-only",
                "--output-dir",
                str(bundle_dir),
                "--test-cmd",
                "test -f mainnet/fleet-runtime-authority/runtime-601.json",
            ]
        )
        self.assertIn("Prepared bundle", prep.stdout)
        self.assertTrue((bundle_dir / "runtime-601.bundle").exists())
        self.assertTrue((bundle_dir / "pr-body-runtime-601.md").exists())
        self.assertFalse(self.gh_log.exists())
        heads_after_prep = git(self.origin_bare, "for-each-ref", "--format=%(refname)", "refs/heads/").stdout.splitlines()
        self.assertEqual(heads_after_prep, ["refs/heads/main"])

        # Stage 2: propose-from (pushes chore/runtime-601-intake and opens PR)
        prop = run_cmd(
            [
                "bash",
                str(INTAKE_SCRIPT),
                "--repo-dir",
                str(self.work_repo),
                "--base-ref",
                "origin/main",
                "--propose-from",
                str(bundle_dir),
                "--gh-bin",
                str(self.gh_bin),
            ]
        )
        self.assertIn("Runtime intake propose finished: processed=1 skipped=0 failures=0", prop.stdout)
        branch_doc = git(
            self.origin_bare, "show", "refs/heads/chore/runtime-601-intake:mainnet/fleet-runtime-authority/runtime-601.json"
        ).stdout.encode("utf-8")
        self.assertEqual(hashlib.sha256(branch_doc).hexdigest(), sha601)

    def test_live_run_fails_closed_when_pr_list_errors(self):
        self._add_upstream_runtime(601)
        self._write_mock_gh(existing_pr_branches=set(), fail_list=True)

        res = run_cmd(
            [
                "bash",
                str(INTAKE_SCRIPT),
                "--repo-dir",
                str(self.work_repo),
                "--base-ref",
                "origin/main",
                "--upstream-url",
                str(self.upstream_bare),
                "--test-cmd",
                "true",
                "--gh-bin",
                str(self.gh_bin),
            ],
            check=False,
        )
        self.assertNotEqual(res.returncode, 0)
        self.assertIn("open PR lookup failed", res.stderr)
        self.assertIn("processed=0 skipped=0 failures=1", res.stdout)
        heads = git(self.origin_bare, "for-each-ref", "--format=%(refname)", "refs/heads/").stdout.splitlines()
        self.assertEqual(heads, ["refs/heads/main"])

    def test_pr_create_failure_records_failure_and_prints_summary(self):
        self._add_upstream_runtime(601)
        self._write_mock_gh(existing_pr_branches=set(), fail_create_heads={"chore/runtime-601-intake"})

        res = run_cmd(
            [
                "bash",
                str(INTAKE_SCRIPT),
                "--repo-dir",
                str(self.work_repo),
                "--base-ref",
                "origin/main",
                "--upstream-url",
                str(self.upstream_bare),
                "--test-cmd",
                "true",
                "--gh-bin",
                str(self.gh_bin),
            ],
            check=False,
        )
        self.assertNotEqual(res.returncode, 0)
        self.assertIn("gh pr create failed for runtime 601", res.stderr)
        self.assertIn("processed=0 skipped=0 failures=1", res.stdout)

    def test_discord_alert_built_correctly_and_mentions_disabled(self):
        sha601 = self._add_upstream_runtime(601)
        up_short = git(self.upstream_bare, "rev-parse", "--short=10", "refs/heads/main").stdout.strip()
        bundle_dir = self.tmp / "bundles-alert"

        run_cmd(
            [
                "bash",
                str(INTAKE_SCRIPT),
                "--repo-dir",
                str(self.work_repo),
                "--base-ref",
                "origin/main",
                "--upstream-url",
                str(self.upstream_bare),
                "--prepare-only",
                "--output-dir",
                str(bundle_dir),
                "--test-cmd",
                "true",
            ]
        )

        with FakeDiscordWebhookServer() as server:
            res = run_cmd(
                [
                    "bash",
                    str(INTAKE_SCRIPT),
                    "--notify-detected-from",
                    str(bundle_dir),
                    "--run-url",
                    "https://github.com/full-bars/sn/actions/runs/12345",
                    "--pr-url",
                    "https://github.com/full-bars/sn/pull/99",
                ],
                env={"RUNTIME_SYNC_WEBHOOK": server.url, "DISCORD_WEBHOOK": ""},
            )
            self.assertEqual(len(server.requests), 1)
            req = server.requests[0]
            self.assertTrue(req["content_type"].startswith("application/json"))
            self.assertIn("full-bars-sn-runtime-intake", req["user_agent"])
            payload = req["json"]
            self.assertEqual(payload["allowed_mentions"], {"parse": []})
            content = payload["content"]
            self.assertLessEqual(len(content), 2000)
            self.assertIn("runtime 601", content)
            self.assertIn(sha601, content)
            self.assertIn(up_short, content)
            self.assertIn("README SHA-256 match: yes", content)
            self.assertIn("Tests: passed", content)
            self.assertIn("https://github.com/full-bars/sn/actions/runs/12345", content)
            self.assertIn("https://github.com/full-bars/sn/pull/99", content)
            self.assertIn("A person reviews and merges the PR; nothing is adopted automatically.", content)
            self.assertNotIn("@everyone", content)
            self.assertNotIn("@here", content)
            self.assertNotIn("\u2014", content)
            # Webhook URL / token must never be echoed.
            self.assertNotIn("test-secret-token", res.stdout)
            self.assertNotIn("test-secret-token", res.stderr)

    def test_discord_alert_skips_when_secret_absent_and_falls_back(self):
        self._add_upstream_runtime(601)
        bundle_dir = self.tmp / "bundles-fallback"
        run_cmd(
            [
                "bash",
                str(INTAKE_SCRIPT),
                "--repo-dir",
                str(self.work_repo),
                "--base-ref",
                "origin/main",
                "--upstream-url",
                str(self.upstream_bare),
                "--prepare-only",
                "--output-dir",
                str(bundle_dir),
                "--test-cmd",
                "true",
            ]
        )

        # Neither secret set => notice line and exit 0.
        res_skip = run_cmd(
            [
                "bash",
                str(INTAKE_SCRIPT),
                "--notify-detected-from",
                str(bundle_dir),
            ],
            env={"RUNTIME_SYNC_WEBHOOK": "", "DISCORD_WEBHOOK": ""},
        )
        self.assertEqual(res_skip.returncode, 0)
        self.assertIn("skipping Discord alert", res_skip.stdout)

        # Fallback to DISCORD_WEBHOOK when RUNTIME_SYNC_WEBHOOK is unset.
        with FakeDiscordWebhookServer() as server:
            res_fb = run_cmd(
                [
                    "bash",
                    str(INTAKE_SCRIPT),
                    "--notify-detected-from",
                    str(bundle_dir),
                ],
                env={"RUNTIME_SYNC_WEBHOOK": "", "DISCORD_WEBHOOK": server.url},
            )
            self.assertEqual(res_fb.returncode, 0)
            self.assertEqual(len(server.requests), 1)
            self.assertEqual(server.requests[0]["json"]["allowed_mentions"], {"parse": []})

    def test_discord_alert_sent_before_pr_creation_and_on_failure(self):
        self._add_upstream_runtime(601)
        self._write_mock_gh(existing_pr_branches=set(), fail_create_heads={"chore/runtime-601-intake"})

        with FakeDiscordWebhookServer() as server:
            res = run_cmd(
                [
                    "bash",
                    str(INTAKE_SCRIPT),
                    "--repo-dir",
                    str(self.work_repo),
                    "--base-ref",
                    "origin/main",
                    "--upstream-url",
                    str(self.upstream_bare),
                    "--test-cmd",
                    "true",
                    "--gh-bin",
                    str(self.gh_bin),
                    "--alert",
                    "--run-url",
                    "https://github.com/full-bars/sn/actions/runs/555",
                ],
                env={"RUNTIME_SYNC_WEBHOOK": server.url, "DISCORD_WEBHOOK": ""},
                check=False,
            )
            self.assertNotEqual(res.returncode, 0)
            self.assertEqual(len(server.requests), 2)
            detected_msg = server.requests[0]["json"]
            failure_msg = server.requests[1]["json"]
            self.assertEqual(detected_msg["allowed_mentions"], {"parse": []})
            self.assertEqual(failure_msg["allowed_mentions"], {"parse": []})
            self.assertIn("New upstream chain runtime detected: runtime 601", detected_msg["content"])
            self.assertIn("Runtime intake PR proposal failed for runtime 601", failure_msg["content"])
            self.assertIn("A person reviews and merges the PR; nothing is adopted automatically.", failure_msg["content"])

        # Also test Stage 2b (--notify-failure-from) directly.
        bundle_dir = self.tmp / "bundles-fail"
        run_cmd(
            [
                "bash",
                str(INTAKE_SCRIPT),
                "--repo-dir",
                str(self.work_repo),
                "--base-ref",
                "origin/main",
                "--upstream-url",
                str(self.upstream_bare),
                "--prepare-only",
                "--output-dir",
                str(bundle_dir),
                "--test-cmd",
                "true",
            ]
        )
        with FakeDiscordWebhookServer() as server:
            run_cmd(
                [
                    "bash",
                    str(INTAKE_SCRIPT),
                    "--notify-failure-from",
                    str(bundle_dir),
                    "--run-url",
                    "https://github.com/full-bars/sn/actions/runs/777",
                ],
                env={"RUNTIME_SYNC_WEBHOOK": server.url, "DISCORD_WEBHOOK": ""},
            )
            self.assertEqual(len(server.requests), 1)
            payload = server.requests[0]["json"]
            self.assertEqual(payload["allowed_mentions"], {"parse": []})
            self.assertIn("Runtime intake PR proposal failed for runtime 601", payload["content"])
            self.assertIn("https://github.com/full-bars/sn/actions/runs/777", payload["content"])
            self.assertIn("A person reviews and merges the PR; nothing is adopted automatically.", payload["content"])

    def test_discord_alert_on_sha_mismatch_reports_no_readme_match(self):
        wrong_sha = "0" * 64
        actual_sha = self._add_upstream_runtime(601, readme_sha_override=wrong_sha)
        bundle_dir = self.tmp / "bundles-mismatch"

        prep = run_cmd(
            [
                "bash",
                str(INTAKE_SCRIPT),
                "--repo-dir",
                str(self.work_repo),
                "--base-ref",
                "origin/main",
                "--upstream-url",
                str(self.upstream_bare),
                "--prepare-only",
                "--output-dir",
                str(bundle_dir),
                "--test-cmd",
                "true",
            ],
            check=False,
        )
        self.assertNotEqual(prep.returncode, 0)
        self.assertTrue((bundle_dir / "runtime-601-meta.json").exists())
        self.assertFalse((bundle_dir / "runtime-601.bundle").exists())

        with FakeDiscordWebhookServer() as server:
            run_cmd(
                [
                    "bash",
                    str(INTAKE_SCRIPT),
                    "--notify-detected-from",
                    str(bundle_dir),
                ],
                env={"RUNTIME_SYNC_WEBHOOK": server.url, "DISCORD_WEBHOOK": ""},
            )
            self.assertEqual(len(server.requests), 1)
            content = server.requests[0]["json"]["content"]
            self.assertIn(actual_sha, content)
            self.assertIn("README SHA-256 match: no", content)
            self.assertIn("Tests: not run", content)

    def test_discord_alert_preserves_readme_match_when_review_sha_is_pending(self):
        actual_sha = self._add_upstream_runtime(
            601, review_sha="PENDING_SHA256_OF_SIGNED_OFF_RUNTIME_601_REVIEW"
        )
        bundle_dir = self.tmp / "bundles-pending-review"

        prep = run_cmd(
            [
                "bash",
                str(INTAKE_SCRIPT),
                "--repo-dir",
                str(self.work_repo),
                "--base-ref",
                "origin/main",
                "--upstream-url",
                str(self.upstream_bare),
                "--prepare-only",
                "--output-dir",
                str(bundle_dir),
                "--test-cmd",
                "true",
            ],
            check=False,
        )
        self.assertNotEqual(prep.returncode, 0)
        self.assertFalse((bundle_dir / "runtime-601.bundle").exists())

        with FakeDiscordWebhookServer() as server:
            run_cmd(
                [
                    "bash",
                    str(INTAKE_SCRIPT),
                    "--notify-detected-from",
                    str(bundle_dir),
                ],
                env={"RUNTIME_SYNC_WEBHOOK": server.url, "DISCORD_WEBHOOK": ""},
            )
            self.assertEqual(len(server.requests), 1)
            content = server.requests[0]["json"]["content"]
            self.assertIn(actual_sha, content)
            self.assertIn("README SHA-256 match: yes", content)
            self.assertIn("runtime_review_sha256", content)

    def test_propose_from_records_only_failed_runtimes_for_failure_alerts(self):
        auth_dir = self.up_work / "mainnet" / "fleet-runtime-authority"
        readme_path = auth_dir / "README.md"
        base_readme = readme_path.read_text(encoding="utf-8")

        doc601 = make_runtime_doc(601)
        sha601 = hashlib.sha256(doc601).hexdigest()
        doc602 = make_runtime_doc(602)
        sha602 = hashlib.sha256(doc602).hexdigest()

        spacer = "\n".join(["<!-- spacer -->"] * 8) + "\n"
        (self.work_repo / "mainnet" / "fleet-runtime-authority" / "README.md").write_text(
            base_readme + spacer + "| Placeholder | `none` | `0` | 2026-12-21 |\n",
            encoding="utf-8",
        )
        git(self.work_repo, "add", "mainnet/fleet-runtime-authority/README.md")
        git(self.work_repo, "commit", "-m", "docs: add spacer for partial propose failure")
        git(self.work_repo, "push", "origin", "main")
        git(self.work_repo, "push", "upstream", "main")
        git(self.up_work, "pull", "--ff-only", "origin", "main")

        (self.up_work / "crv4" / "runtime601_metadata_test.go").write_text("package crv4\n", encoding="utf-8")
        (auth_dir / "runtime-601.json").write_bytes(doc601)
        cur = readme_path.read_text(encoding="utf-8")
        row601 = f"| `node-subtensor` 601/3/1 | [`runtime-601.json`](runtime-601.json) | `{sha601}` | 2026-12-21 |\n"
        readme_path.write_text(cur.replace("<!-- spacer -->", row601 + "<!-- spacer -->", 1), encoding="utf-8")
        git(self.up_work, "add", ".")
        git(self.up_work, "commit", "-m", "Admit and publish runtime 601")

        (self.up_work / "crv4" / "runtime602_metadata_test.go").write_text("package crv4\n", encoding="utf-8")
        (auth_dir / "runtime-602.json").write_bytes(doc602)
        cur = readme_path.read_text(encoding="utf-8")
        row602 = f"| `node-subtensor` 602/3/1 | [`runtime-602.json`](runtime-602.json) | `{sha602}` | 2026-12-21 |\n"
        readme_path.write_text(cur + row602, encoding="utf-8")
        git(self.up_work, "add", ".")
        git(self.up_work, "commit", "-m", "Admit and publish runtime 602")
        git(self.up_work, "push", "origin", "main")

        bundle_dir = self.tmp / "bundles-partial"
        failed_dir = self.tmp / "failed-partial"
        run_cmd(
            [
                "bash",
                str(INTAKE_SCRIPT),
                "--repo-dir",
                str(self.work_repo),
                "--base-ref",
                "origin/main",
                "--upstream-url",
                str(self.upstream_bare),
                "--prepare-only",
                "--output-dir",
                str(bundle_dir),
                "--test-cmd",
                "true",
            ]
        )

        # Only runtime 602 fails PR creation; runtime 601 succeeds.
        self._write_mock_gh(existing_pr_branches=set(), fail_create_heads={"chore/runtime-602-intake"})
        prop = run_cmd(
            [
                "bash",
                str(INTAKE_SCRIPT),
                "--repo-dir",
                str(self.work_repo),
                "--base-ref",
                "origin/main",
                "--propose-from",
                str(bundle_dir),
                "--output-dir",
                str(failed_dir),
                "--gh-bin",
                str(self.gh_bin),
            ],
            check=False,
        )
        self.assertNotEqual(prop.returncode, 0)
        self.assertFalse((failed_dir / "runtime-601-meta.json").exists())
        self.assertTrue((failed_dir / "runtime-602-meta.json").exists())

        with FakeDiscordWebhookServer() as server:
            run_cmd(
                [
                    "bash",
                    str(INTAKE_SCRIPT),
                    "--notify-failure-from",
                    str(failed_dir),
                ],
                env={"RUNTIME_SYNC_WEBHOOK": server.url, "DISCORD_WEBHOOK": ""},
            )
            self.assertEqual(len(server.requests), 1)
            content = server.requests[0]["json"]["content"]
            self.assertIn("runtime 602", content)
            self.assertNotIn("runtime 601", content)

    def test_discord_alert_truncates_overlong_content_and_redacts_webhook_on_error(self):
        meta_dir = self.tmp / "meta-edge"
        meta_dir.mkdir()
        (meta_dir / "runtime-601-meta.json").write_text(
            json.dumps(
                {
                    "runtime": "601",
                    "doc_sha256": "a" * 64,
                    "upstream_head": "b" * 40,
                    "upstream_head_short": "b" * 10,
                    "readme_sha_matched": True,
                    "tests_status": "failed",
                    "status": "failed",
                    "failure_reason": "x" * 2500,
                    "pr_url": "",
                    "dry_run": False,
                }
            ),
            encoding="utf-8",
        )

        with FakeDiscordWebhookServer(status_code=204) as server:
            run_cmd(
                [
                    "bash",
                    str(INTAKE_SCRIPT),
                    "--notify-detected-from",
                    str(meta_dir),
                ],
                env={"RUNTIME_SYNC_WEBHOOK": server.url, "DISCORD_WEBHOOK": ""},
            )
            content = server.requests[0]["json"]["content"]
            self.assertLessEqual(len(content), 2000)
            self.assertTrue(
                content.endswith("A person reviews and merges the PR; nothing is adopted automatically.")
            )

        with FakeDiscordWebhookServer(status_code=500) as server:
            res_err = run_cmd(
                [
                    "bash",
                    str(INTAKE_SCRIPT),
                    "--notify-detected-from",
                    str(meta_dir),
                ],
                env={"RUNTIME_SYNC_WEBHOOK": server.url, "DISCORD_WEBHOOK": ""},
                check=False,
            )
            self.assertNotEqual(res_err.returncode, 0)
            self.assertIn("HTTP 500", res_err.stderr)
            self.assertNotIn("test-secret-token", res_err.stdout)
            self.assertNotIn("test-secret-token", res_err.stderr)

    def test_workflow_file_meets_safety_constraints(self):
        text = WORKFLOW_FILE.read_text(encoding="utf-8")
        self.assertIn("schedule:", text)
        self.assertIn("workflow_dispatch:", text)
        self.assertIn("alert:", text)

        # Allowlist check: ONLY GITHUB_TOKEN, RUNTIME_SYNC_WEBHOOK, and DISCORD_WEBHOOK may be referenced.
        referenced_secrets = set(re.findall(r"secrets\.([A-Za-z0-9_]+)", text))
        self.assertEqual(referenced_secrets, {"GITHUB_TOKEN", "RUNTIME_SYNC_WEBHOOK", "DISCORD_WEBHOOK"})

        # Top-level permissions must be empty ({}).
        self.assertRegex(text, r"(?m)^permissions:\s*\{\s*\}\s*$")

        # Split job blocks and verify privilege separation.
        prep_match = re.search(r"(?ms)^  prepare-and-test:\n(.*?)^  notify-detected:\n", text)
        self.assertIsNotNone(prep_match, "prepare-and-test job missing")
        prep_block = prep_match.group(1)
        self.assertIn("persist-credentials: false", prep_block)
        self.assertNotIn("GITHUB_TOKEN", prep_block)
        self.assertNotIn("GH_TOKEN", prep_block)
        self.assertNotIn("RUNTIME_SYNC_WEBHOOK", prep_block)
        self.assertNotIn("DISCORD_WEBHOOK", prep_block)
        prep_perms = dict(re.findall(r"(?m)^      ([a-z-]+):\s*([a-z]+)\s*$", prep_block.split("    outputs:")[0]))
        self.assertEqual(prep_perms, {"contents": "read"})

        notify_det_match = re.search(r"(?ms)^  notify-detected:\n(.*?)^  propose-prs:\n", text)
        self.assertIsNotNone(notify_det_match, "notify-detected job missing")
        notify_det_block = notify_det_match.group(1)
        self.assertIn("persist-credentials: false", notify_det_block)
        self.assertNotIn("GITHUB_TOKEN", notify_det_block)
        self.assertNotIn("GH_TOKEN", notify_det_block)
        self.assertIn("--notify-detected-from", notify_det_block)
        notify_det_perms = dict(re.findall(r"(?m)^      ([a-z-]+):\s*([a-z]+)\s*$", notify_det_block.split("    steps:")[0]))
        self.assertEqual(notify_det_perms, {"contents": "read"})

        propose_match = re.search(r"(?ms)^  propose-prs:\n(.*?)^  notify-propose-failure:\n", text)
        self.assertIsNotNone(propose_match, "propose-prs job missing")
        propose_block = propose_match.group(1)
        propose_perms = dict(re.findall(r"(?m)^      ([a-z-]+):\s*([a-z]+)\s*$", propose_block.split("    steps:")[0]))
        self.assertEqual(propose_perms, {"contents": "write", "pull-requests": "write"})
        self.assertIn("--propose-from", propose_block)
        self.assertNotIn("RUNTIME_SYNC_WEBHOOK", propose_block)
        self.assertNotIn("DISCORD_WEBHOOK", propose_block)

        notify_fail_block = text.split("  notify-propose-failure:\n", 1)[1]
        self.assertIn("persist-credentials: false", notify_fail_block)
        self.assertNotIn("GITHUB_TOKEN", notify_fail_block)
        self.assertNotIn("GH_TOKEN", notify_fail_block)
        self.assertIn("--notify-failure-from", notify_fail_block)
        notify_fail_perms = dict(re.findall(r"(?m)^      ([a-z-]+):\s*([a-z]+)\s*$", notify_fail_block.split("    steps:")[0]))
        self.assertEqual(notify_fail_perms, {"contents": "read"})

        # Workflow must never invoke git push directly (all pushes go through runtime-intake.sh guards).
        self.assertNotRegex(text, r"\bgit\s+push\b")


if __name__ == "__main__":
    unittest.main()
