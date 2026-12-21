#!/usr/bin/env bash
# runtime-intake.sh - Detect new chain runtime authority documents on upstream
# urfoundation/sn main, verify their SHA-256 against upstream's README table,
# cherry-pick the runtime admission and authority commits onto an isolated
# branch chore/runtime-<n>-intake, run sync-tripwire and tests, and open one
# pull request per runtime for human review.
#
# Supports privilege-separated stages for CI:
#   Stage 1 (--prepare-only --output-dir <dir>): runs with read-only credentials,
#     no GH_TOKEN, and no webhook secrets; builds, tests, and writes git bundles,
#     PR bodies, and per-runtime metadata JSON.
#   Stage 1b (--notify-detected-from <dir>): sends one Discord webhook alert per
#     detected runtime before and independent of PR creation.
#   Stage 2 (--propose-from <dir>): runs with write credentials and GH_TOKEN
#     without executing any upstream code; re-checks sync-tripwire, checks open
#     PRs (fail-closed), pushes chore/runtime-<n>-intake, and opens one PR each.
#   Stage 2b (--notify-failure-from <dir>): sends a clear Discord failure alert
#     when Stage 2 fails after one or more new runtimes were detected.
#
# Never commits to main, never pushes to main, never creates tags, and never
# applies needs-fleet-deploy or security labels automatically.

set -euo pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
TRIPWIRE_SCRIPT="${SCRIPT_DIR}/sync-tripwire.sh"

REPO_DIR=""
BASE_REF="origin/main"
BASE_BRANCH="main"
UPSTREAM_URL="https://github.com/urfoundation/sn.git"
UPSTREAM_BRANCH="main"
UPSTREAM_REF=""
TARGET_RUNTIME=""
DRY_RUN=0
PREPARE_ONLY=0
PROPOSE_FROM=""
NOTIFY_DETECTED_FROM=""
NOTIFY_FAILURE_FROM=""
ALERT=0
RUN_URL=""
PR_URL=""
SKIP_TESTS=0
TEST_CMD=""
OUTPUT_DIR=""
GH_BIN="${GH_BIN:-gh}"
REMOTE_NAME="origin"

usage() {
  cat <<'EOF' >&2
Usage: runtime-intake.sh [options]

Options:
  --repo-dir <dir>              Repository root (default: current git top-level)
  --base-ref <ref>              Base git ref for the fork (default: origin/main)
  --base-branch <name>          Base branch name for PRs (default: main)
  --remote <name>               Git remote to push intake branches to (default: origin)
  --upstream-url <url>          Upstream git URL to fetch (default: https://github.com/urfoundation/sn.git)
  --upstream-branch <name>      Upstream branch to fetch (default: main)
  --upstream-ref <ref>          Use an existing git ref as upstream instead of fetching
  --runtime <n>                 Only process a single numeric runtime spec version
  --dry-run                     Verify, apply, test, and render PR body without pushing or opening PRs
  --prepare-only                Verify, apply, test, and write git bundles + PR bodies to --output-dir (no push, no PR)
  --propose-from <dir>          Push prepared bundles from <dir> and open PRs without running upstream code
  --notify-detected-from <dir>  Send one Discord alert per detected runtime metadata file in <dir>
  --notify-failure-from <dir>   Send Discord failure alerts for detected runtimes in <dir> when propose fails
  --alert                       Send Discord alerts in single-stage mode (before PR creation, and on PR failure)
  --run-url <url>               Workflow run URL to include in Discord alerts
  --pr-url <url>                Optional PR URL to include in Discord alerts
  --skip-tests                  Skip running the Go/Python test suite
  --test-cmd <cmd>              Custom shell command to run inside the intake worktree instead of default Go tests
  --output-dir <dir>            Directory to write rendered PR bodies, metadata, and prepared bundles
  --gh-bin <path>               Path to gh CLI binary (default: gh or $GH_BIN)
  -h, --help                    Show this help message
EOF
}

while [ "$#" -gt 0 ]; do
  case "$1" in
    --repo-dir)             REPO_DIR="$2"; shift 2 ;;
    --base-ref)             BASE_REF="$2"; shift 2 ;;
    --base-branch)          BASE_BRANCH="$2"; shift 2 ;;
    --remote)               REMOTE_NAME="$2"; shift 2 ;;
    --upstream-url)         UPSTREAM_URL="$2"; shift 2 ;;
    --upstream-branch)      UPSTREAM_BRANCH="$2"; shift 2 ;;
    --upstream-ref)         UPSTREAM_REF="$2"; shift 2 ;;
    --runtime)              TARGET_RUNTIME="$2"; shift 2 ;;
    --dry-run)              DRY_RUN=1; shift ;;
    --prepare-only)         PREPARE_ONLY=1; shift ;;
    --propose-from)         PROPOSE_FROM="$2"; shift 2 ;;
    --notify-detected-from) NOTIFY_DETECTED_FROM="$2"; shift 2 ;;
    --notify-failure-from)  NOTIFY_FAILURE_FROM="$2"; shift 2 ;;
    --alert)                ALERT=1; shift ;;
    --run-url)              RUN_URL="$2"; shift 2 ;;
    --pr-url)               PR_URL="$2"; shift 2 ;;
    --skip-tests)           SKIP_TESTS=1; shift ;;
    --test-cmd)             TEST_CMD="$2"; shift 2 ;;
    --output-dir)           OUTPUT_DIR="$2"; shift 2 ;;
    --gh-bin)               GH_BIN="$2"; shift 2 ;;
    -h|--help)              usage; exit 0 ;;
    *)
      echo "ERROR: unknown option: $1" >&2
      usage
      exit 2
      ;;
  esac
done

if [ -z "$RUN_URL" ] && [ -n "${GITHUB_SERVER_URL:-}" ] && [ -n "${GITHUB_REPOSITORY:-}" ] && [ -n "${GITHUB_RUN_ID:-}" ]; then
  RUN_URL="${GITHUB_SERVER_URL}/${GITHUB_REPOSITORY}/actions/runs/${GITHUB_RUN_ID}"
fi

mode_count=0
[ "$PREPARE_ONLY" -eq 1 ] && mode_count=$((mode_count + 1))
[ -n "$PROPOSE_FROM" ] && mode_count=$((mode_count + 1))
[ -n "$NOTIFY_DETECTED_FROM" ] && mode_count=$((mode_count + 1))
[ -n "$NOTIFY_FAILURE_FROM" ] && mode_count=$((mode_count + 1))
if [ "$mode_count" -gt 1 ]; then
  echo "ERROR: --prepare-only, --propose-from, --notify-detected-from, and --notify-failure-from cannot be combined" >&2
  exit 2
fi

# Helper: write per-runtime metadata JSON safely (no shell string interpolation).
write_runtime_meta() {
  local meta_file="$1"
  local rt="$2"
  local doc_sha="$3"
  local up_head="$4"
  local up_short="$5"
  local readme_matched="$6"
  local tests_status="$7"
  local status="$8"
  local failure_reason="$9"
  local pr_url="${10}"
  local dry_run_flag="${11}"

  python3 -I - "$meta_file" "$rt" "$doc_sha" "$up_head" "$up_short" \
    "$readme_matched" "$tests_status" "$status" "$failure_reason" \
    "$pr_url" "$dry_run_flag" <<'PY'
import json
import sys

(
    meta_file,
    rt,
    doc_sha,
    up_head,
    up_short,
    readme_matched,
    tests_status,
    status,
    failure_reason,
    pr_url,
    dry_run_flag,
) = sys.argv[1:12]

data = {
    "runtime": rt,
    "doc_sha256": doc_sha,
    "upstream_head": up_head,
    "upstream_head_short": up_short,
    "readme_sha_matched": readme_matched == "1",
    "tests_status": tests_status,
    "status": status,
    "failure_reason": failure_reason,
    "pr_url": pr_url,
    "dry_run": dry_run_flag == "1",
}
with open(meta_file, "w", encoding="utf-8") as f:
    json.dump(data, f, indent=2, sort_keys=True)
    f.write("\n")
PY
}

# Helper: send one Discord webhook alert from a runtime metadata JSON file.
# Uses RUNTIME_SYNC_WEBHOOK (falling back to DISCORD_WEBHOOK) from the environment.
# If neither is set, prints a notice and returns 0. Never echoes the webhook URL.
send_discord_alert() {
  local meta_file="$1"
  local alert_mode="$2"
  local run_url="${3:-$RUN_URL}"
  local pr_url_override="${4:-$PR_URL}"
  local error_override="${5:-}"

  if [ -z "${RUNTIME_SYNC_WEBHOOK:-}" ] && [ -z "${DISCORD_WEBHOOK:-}" ]; then
    echo "NOTICE: neither RUNTIME_SYNC_WEBHOOK nor DISCORD_WEBHOOK is set; skipping Discord alert."
    return 0
  fi

  python3 -I - "$meta_file" "$alert_mode" "$run_url" "$pr_url_override" "$error_override" <<'PY'
import json
import os
import sys
import urllib.error
import urllib.parse
import urllib.request

meta_file, alert_mode, run_url, pr_url_override, error_override = sys.argv[1:6]

webhook_url = (os.environ.get("RUNTIME_SYNC_WEBHOOK") or "").strip()
if not webhook_url:
    webhook_url = (os.environ.get("DISCORD_WEBHOOK") or "").strip()
if not webhook_url:
    print("NOTICE: neither RUNTIME_SYNC_WEBHOOK nor DISCORD_WEBHOOK is set; skipping Discord alert.")
    sys.exit(0)

parsed = urllib.parse.urlparse(webhook_url)
is_https = parsed.scheme == "https" and bool(parsed.netloc)
is_local_http = parsed.scheme == "http" and parsed.hostname in ("127.0.0.1", "localhost", "::1")
if not (is_https or is_local_http):
    print("ERROR: Discord webhook URL must use https:// (or local http:// for tests)", file=sys.stderr)
    sys.exit(1)

with open(meta_file, "r", encoding="utf-8") as f:
    meta = json.load(f)

rt = str(meta.get("runtime", "unknown")).strip()
doc_sha = str(meta.get("doc_sha256", "unavailable")).strip() or "unavailable"
up_short = str(meta.get("upstream_head_short", "unknown")).strip() or "unknown"
readme_matched = bool(meta.get("readme_sha_matched", False))
tests_status_raw = str(meta.get("tests_status", "not_run")).strip()
tests_display = {
    "passed": "passed",
    "failed": "failed",
    "skipped": "skipped",
    "not_run": "not run",
}.get(tests_status_raw, tests_status_raw or "not run")
failure_reason = str(meta.get("failure_reason", "")).strip()
pr_url = (pr_url_override or str(meta.get("pr_url", ""))).strip()
dry_run = bool(meta.get("dry_run", False))

footer = "A person reviews and merges the PR; nothing is adopted automatically."

if alert_mode == "failure":
    header = f"Runtime intake PR proposal failed for runtime {rt}"
elif dry_run:
    header = f"New upstream chain runtime detected (dry-run): runtime {rt}"
else:
    header = f"New upstream chain runtime detected: runtime {rt}"

lines = [
    header,
    f"Authority document: mainnet/fleet-runtime-authority/runtime-{rt}.json",
    f"Authority SHA-256: {doc_sha}",
    f"Upstream head: {up_short}",
    f"README SHA-256 match: {'yes' if readme_matched else 'no'}",
    f"Tests: {tests_display}",
]

if alert_mode == "failure":
    err_text = error_override.strip() or failure_reason or "propose job failed while pushing intake branch or opening pull request"
    lines.append(f"Error: {err_text}")
elif failure_reason:
    lines.append(f"Note: {failure_reason}")

if run_url:
    lines.append(f"Run: {run_url}")
if pr_url:
    lines.append(f"PR: {pr_url}")

lines.append(footer)

content = "\n".join(lines)
if len(content) > 2000:
    suffix = "\n" + footer
    budget = 2000 - len(suffix) - 4
    body_without_footer = "\n".join(lines[:-1])
    content = body_without_footer[:max(budget, 0)].rstrip() + "...\n" + footer

payload = json.dumps(
    {
        "content": content,
        "allowed_mentions": {"parse": []},
    },
    ensure_ascii=True,
).encode("utf-8")

req = urllib.request.Request(
    webhook_url,
    data=payload,
    headers={
        "Content-Type": "application/json; charset=utf-8",
        "User-Agent": "full-bars-sn-runtime-intake/1.0",
    },
    method="POST",
)

try:
    with urllib.request.urlopen(req, timeout=15) as resp:
        status_code = resp.getcode()
        if status_code < 200 or status_code >= 300:
            print(f"ERROR: Discord webhook returned unexpected HTTP {status_code} for runtime {rt}", file=sys.stderr)
            sys.exit(1)
        print(f"Sent Discord {alert_mode} alert for runtime {rt} (HTTP {status_code}).")
except urllib.error.HTTPError as exc:
    print(f"ERROR: Discord webhook returned HTTP {exc.code} for runtime {rt}", file=sys.stderr)
    sys.exit(1)
except urllib.error.URLError as exc:
    reason_name = type(exc.reason).__name__ if exc.reason is not None else "URLError"
    print(f"ERROR: Discord webhook request failed ({reason_name}) for runtime {rt}", file=sys.stderr)
    sys.exit(1)
PY
}

# Helper: iterate runtime-*-meta.json files in numeric runtime order and send alerts.
notify_from_dir() {
  local dir="$1"
  local alert_mode="$2"

  if [ ! -d "$dir" ]; then
    echo "ERROR: notify directory not found: $dir" >&2
    exit 2
  fi

  if [ -z "${RUNTIME_SYNC_WEBHOOK:-}" ] && [ -z "${DISCORD_WEBHOOK:-}" ]; then
    echo "NOTICE: neither RUNTIME_SYNC_WEBHOOK nor DISCORD_WEBHOOK is set; skipping Discord alert."
    exit 0
  fi

  mapfile -t meta_files < <(
    python3 -I - "$dir" <<'PY'
import os
import re
import sys

d = sys.argv[1]
found = []
for name in os.listdir(d):
    m = re.fullmatch(r"runtime-([0-9]+)-meta\.json", name)
    if m:
        found.append((int(m.group(1)), os.path.join(d, name)))
for _, path in sorted(found):
    print(path)
PY
  )

  if [ "${#meta_files[@]}" -eq 0 ]; then
    echo "No detected runtime metadata files found in ${dir}."
    exit 0
  fi

  local notify_failures=0
  for mf in "${meta_files[@]}"; do
    [ -n "$mf" ] || continue
    if ! send_discord_alert "$mf" "$alert_mode" "$RUN_URL" "$PR_URL"; then
      notify_failures=$((notify_failures + 1))
    fi
  done

  if [ "$notify_failures" -gt 0 ]; then
    exit 1
  fi
  exit 0
}

if [ -n "$NOTIFY_DETECTED_FROM" ]; then
  notify_from_dir "$NOTIFY_DETECTED_FROM" "detected"
fi

if [ -n "$NOTIFY_FAILURE_FROM" ]; then
  notify_from_dir "$NOTIFY_FAILURE_FROM" "failure"
fi

if [ -z "$REPO_DIR" ]; then
  REPO_DIR="$(git rev-parse --show-toplevel)"
fi
REPO_DIR="$(cd "$REPO_DIR" && pwd)"

if [ "$PREPARE_ONLY" -eq 1 ] && [ -z "$OUTPUT_DIR" ]; then
  echo "ERROR: --prepare-only requires --output-dir <dir>" >&2
  exit 2
fi

if [ -n "$TARGET_RUNTIME" ] && ! [[ "$TARGET_RUNTIME" =~ ^[0-9]+$ ]]; then
  echo "ERROR: --runtime must be a positive integer, got '$TARGET_RUNTIME'" >&2
  exit 2
fi

if [ ! -x "$TRIPWIRE_SCRIPT" ] && [ ! -f "$TRIPWIRE_SCRIPT" ]; then
  echo "ERROR: sync-tripwire script not found at $TRIPWIRE_SCRIPT" >&2
  exit 2
fi

if ! git -C "$REPO_DIR" rev-parse --verify "${BASE_REF}^{commit}" >/dev/null 2>&1; then
  echo "ERROR: base ref '$BASE_REF' does not resolve to a commit in $REPO_DIR" >&2
  exit 2
fi

if [ -n "$OUTPUT_DIR" ]; then
  mkdir -p "$OUTPUT_DIR"
fi

# Track temporary worktrees so we always clean them up on exit.
TEMP_WORKTREES=()
TEMP_DIRS=()
# shellcheck disable=SC2329
cleanup() {
  local wt d
  for wt in "${TEMP_WORKTREES[@]:-}"; do
    if [ -n "$wt" ] && [ -d "$wt" ]; then
      git -C "$REPO_DIR" worktree remove --force "$wt" >/dev/null 2>&1 || rm -rf "$wt"
    fi
  done
  for d in "${TEMP_DIRS[@]:-}"; do
    if [ -n "$d" ] && [ -d "$d" ]; then
      rm -rf "$d"
    fi
  done
}
trap cleanup EXIT

# Helper: check whether an open PR already exists for the intake branch.
# Returns:
#   0 -> an open PR already exists (prints PR summary to stdout)
#   1 -> confirmed no open PR exists (or offline dry-run without token/mock)
#   2 -> lookup failed (caller must fail closed on live runs)
pr_already_exists() {
  local branch="$1"
  if [ "$DRY_RUN" -eq 1 ] && [ -z "${GH_TOKEN:-}" ] && [ "$GH_BIN" = "gh" ]; then
    return 1
  fi
  if [ "$PREPARE_ONLY" -eq 1 ]; then
    return 1
  fi
  if ! command -v "$GH_BIN" >/dev/null 2>&1; then
    echo "ERROR: gh CLI '${GH_BIN}' not found" >&2
    return 2
  fi
  local out
  if ! out="$("$GH_BIN" pr list --head "$branch" --state open --json number,url 2>&1)"; then
    echo "ERROR: gh pr list failed for branch '${branch}': ${out}" >&2
    return 2
  fi
  local rc=0
  python3 -I - "$out" <<'PY' || rc=$?
import json
import sys

try:
    data = json.loads(sys.argv[1])
except Exception as exc:
    print(f"ERROR: invalid JSON from gh pr list: {exc}", file=sys.stderr)
    sys.exit(2)

if not isinstance(data, list):
    print("ERROR: unexpected non-list JSON from gh pr list", file=sys.stderr)
    sys.exit(2)

if len(data) > 0:
    first = data[0]
    print(f"PR #{first.get('number', '?')} ({first.get('url', '')})")
    sys.exit(0)
sys.exit(1)
PY
  return "$rc"
}

# Helper: push a commit ref to chore/runtime-<rt>-intake and open one PR.
# Never pushes to main, master, or BASE_BRANCH. Never applies auto labels.
push_and_open_pr() {
  local wt="$1"
  local rt="$2"
  local branch="$3"
  local pr_body_file="$4"

  if [ "$branch" = "main" ] || [ "$branch" = "master" ] || [ "$branch" = "$BASE_BRANCH" ]; then
    echo "ERROR: refusing to target protected branch '${branch}'" >&2
    return 1
  fi

  echo "Pushing branch ${branch} to ${REMOTE_NAME}..."
  if git -C "$wt" ls-remote --exit-code --heads "$REMOTE_NAME" "$branch" >/dev/null 2>&1; then
    local old_remote_sha
    old_remote_sha="$(git -C "$wt" ls-remote --heads "$REMOTE_NAME" "$branch" | awk '{print $1}')"
    if ! git -C "$wt" push --force-with-lease="refs/heads/${branch}:${old_remote_sha}" "$REMOTE_NAME" "HEAD:refs/heads/${branch}"; then
      echo "ERROR: failed to push branch ${branch} to ${REMOTE_NAME}" >&2
      return 1
    fi
  else
    if ! git -C "$wt" push "$REMOTE_NAME" "HEAD:refs/heads/${branch}"; then
      echo "ERROR: failed to push branch ${branch} to ${REMOTE_NAME}" >&2
      return 1
    fi
  fi

  echo "Opening pull request for runtime ${rt}..."
  if ! "$GH_BIN" pr create \
    --base "$BASE_BRANCH" \
    --head "$branch" \
    --title "chore(runtime): intake runtime ${rt} admission and fleet authority" \
    --body-file "$pr_body_file"; then
    echo "ERROR: gh pr create failed for runtime ${rt} (branch ${branch} was pushed)" >&2
    return 1
  fi
  return 0
}

# Stage 2 mode: propose PRs from previously prepared bundles without running upstream code.
if [ -n "$PROPOSE_FROM" ]; then
  if [ ! -d "$PROPOSE_FROM" ]; then
    echo "ERROR: --propose-from directory not found: $PROPOSE_FROM" >&2
    exit 2
  fi

  record_propose_failure() {
    local rt_id="$1"
    local reason="$2"
    [ -n "$OUTPUT_DIR" ] || return 0
    local src_meta="${PROPOSE_FROM}/runtime-${rt_id}-meta.json"
    local dst_meta="${OUTPUT_DIR}/runtime-${rt_id}-meta.json"
    if [ -f "$src_meta" ]; then
      python3 -I - "$src_meta" "$dst_meta" "$reason" <<'PY'
import json
import sys

src, dst, reason = sys.argv[1:4]
with open(src, "r", encoding="utf-8") as f:
    data = json.load(f)
data["status"] = "failed"
data["failure_reason"] = reason
with open(dst, "w", encoding="utf-8") as f:
    json.dump(data, f, indent=2, sort_keys=True)
    f.write("\n")
PY
    else
      write_runtime_meta "$dst_meta" "$rt_id" "unavailable" "unknown" "unknown" \
        "0" "not_run" "failed" "$reason" "" "0"
    fi
  }

  failures=0
  processed=0
  skipped=0
  found_any=0

  shopt -s nullglob
  bundles=("${PROPOSE_FROM}"/runtime-*.bundle)
  shopt -u nullglob

  for bundle in "${bundles[@]}"; do
    found_any=1
    base_name="$(basename "$bundle")"
    if ! [[ "$base_name" =~ ^runtime-([0-9]+)\.bundle$ ]]; then
      echo "ERROR: unexpected bundle filename '${base_name}'" >&2
      failures=$((failures + 1))
      continue
    fi
    rt="${BASH_REMATCH[1]}"
    branch="chore/runtime-${rt}-intake"
    pr_body_file="${PROPOSE_FROM}/pr-body-runtime-${rt}.md"

    echo "============================================================"
    echo "Proposing prepared runtime ${rt}"

    if [ ! -f "$pr_body_file" ]; then
      echo "ERROR: missing PR body file ${pr_body_file} for runtime ${rt}" >&2
      record_propose_failure "$rt" "missing PR body file for prepared bundle"
      failures=$((failures + 1))
      continue
    fi

    pr_rc=0
    existing_pr="$(pr_already_exists "$branch")" || pr_rc=$?
    if [ "$pr_rc" -eq 0 ]; then
      echo "Skipping runtime ${rt}: open pull request already exists (${existing_pr})."
      skipped=$((skipped + 1))
      continue
    elif [ "$pr_rc" -ne 1 ]; then
      echo "ERROR: open PR lookup failed for runtime ${rt}; refusing to push." >&2
      record_propose_failure "$rt" "open PR lookup failed before push"
      failures=$((failures + 1))
      continue
    fi

    wt_dir="$(mktemp -d)"
    rm -rf "$wt_dir"
    TEMP_WORKTREES+=("$wt_dir")
    git -C "$REPO_DIR" worktree add --detach "$wt_dir" "$BASE_REF" >/dev/null

    if ! git -C "$wt_dir" fetch --no-tags "$bundle" "refs/heads/${branch}:refs/runtime-intake/bundle-${rt}" >/dev/null 2>&1; then
      echo "ERROR: failed to load bundle ${bundle} for runtime ${rt}" >&2
      record_propose_failure "$rt" "failed to load prepared git bundle"
      failures=$((failures + 1))
      continue
    fi
    git -C "$wt_dir" checkout --detach "refs/runtime-intake/bundle-${rt}" >/dev/null 2>&1

    # Re-verify go.mod/go.sum untouched and sync-tripwire clean before pushing.
    if [ -n "$(git -C "$wt_dir" diff --name-only "${BASE_REF}..HEAD" -- go.mod go.sum)" ]; then
      echo "ERROR: prepared bundle for runtime ${rt} modified go.mod or go.sum; refusing." >&2
      record_propose_failure "$rt" "prepared bundle modified go.mod or go.sum"
      failures=$((failures + 1))
      continue
    fi
    if ! bash "$TRIPWIRE_SCRIPT" "$wt_dir" HEAD --base "$BASE_REF"; then
      echo "ERROR: sync-tripwire failed for prepared runtime ${rt}; refusing." >&2
      record_propose_failure "$rt" "sync-tripwire check failed in propose stage"
      failures=$((failures + 1))
      continue
    fi

    if [ "$DRY_RUN" -eq 1 ]; then
      echo "DRY-RUN: would push prepared branch '${branch}' to '${REMOTE_NAME}' and open PR against '${BASE_BRANCH}'."
      processed=$((processed + 1))
      continue
    fi

    if ! push_and_open_pr "$wt_dir" "$rt" "$branch" "$pr_body_file"; then
      record_propose_failure "$rt" "failed to push intake branch or open pull request"
      failures=$((failures + 1))
      continue
    fi
    processed=$((processed + 1))
  done

  if [ "$found_any" -eq 0 ]; then
    echo "No prepared runtime bundles found in ${PROPOSE_FROM}."
    exit 0
  fi

  echo "============================================================"
  echo "Runtime intake propose finished: processed=${processed} skipped=${skipped} failures=${failures}"
  if [ "$failures" -gt 0 ]; then
    exit 1
  fi
  exit 0
fi

# Step 1: Resolve upstream ref (fetch unless --upstream-ref was supplied).
if [ -z "$UPSTREAM_REF" ]; then
  UPSTREAM_REF="refs/runtime-intake/upstream"
  echo "Fetching ${UPSTREAM_URL} (${UPSTREAM_BRANCH}) -> ${UPSTREAM_REF}"
  git -C "$REPO_DIR" fetch --no-tags "$UPSTREAM_URL" "${UPSTREAM_BRANCH}:${UPSTREAM_REF}"
fi

if ! git -C "$REPO_DIR" rev-parse --verify "${UPSTREAM_REF}^{commit}" >/dev/null 2>&1; then
  echo "ERROR: upstream ref '$UPSTREAM_REF' does not resolve to a commit" >&2
  exit 2
fi

UPSTREAM_HEAD="$(git -C "$REPO_DIR" rev-parse "$UPSTREAM_REF")"
UPSTREAM_HEAD_SHORT="$(git -C "$REPO_DIR" rev-parse --short=10 "$UPSTREAM_REF")"
BASE_HEAD="$(git -C "$REPO_DIR" rev-parse "$BASE_REF")"
echo "Base ref:     ${BASE_REF} (${BASE_HEAD})"
echo "Upstream ref: ${UPSTREAM_REF} (${UPSTREAM_HEAD})"

# Step 2: Detect runtime-*.json present in upstream and absent from fork base.
list_runtimes() {
  local ref="$1"
  git -C "$REPO_DIR" ls-tree --name-only "$ref" mainnet/fleet-runtime-authority/ 2>/dev/null \
    | sed -nE 's|^mainnet/fleet-runtime-authority/runtime-([0-9]+)\.json$|\1|p' \
    | sort -n -u
}

mapfile -t UPSTREAM_RUNTIMES < <(list_runtimes "$UPSTREAM_REF")
mapfile -t BASE_RUNTIMES < <(list_runtimes "$BASE_REF")

MISSING_RUNTIMES=()
for rt in "${UPSTREAM_RUNTIMES[@]}"; do
  [ -n "$rt" ] || continue
  found=0
  for base_rt in "${BASE_RUNTIMES[@]}"; do
    if [ "$rt" = "$base_rt" ]; then
      found=1
      break
    fi
  done
  if [ "$found" -eq 0 ]; then
    MISSING_RUNTIMES+=("$rt")
  fi
done

if [ -n "$TARGET_RUNTIME" ]; then
  in_base=0
  for base_rt in "${BASE_RUNTIMES[@]}"; do
    if [ "$base_rt" = "$TARGET_RUNTIME" ]; then
      in_base=1
      break
    fi
  done
  if [ "$in_base" -eq 1 ]; then
    echo "Runtime ${TARGET_RUNTIME} is already present in ${BASE_REF}. Nothing to do."
    exit 0
  fi
  in_upstream=0
  for up_rt in "${UPSTREAM_RUNTIMES[@]}"; do
    if [ "$up_rt" = "$TARGET_RUNTIME" ]; then
      in_upstream=1
      break
    fi
  done
  if [ "$in_upstream" -eq 0 ]; then
    echo "ERROR: runtime ${TARGET_RUNTIME} not found in upstream ${UPSTREAM_REF}" >&2
    exit 1
  fi
  MISSING_RUNTIMES=("$TARGET_RUNTIME")
fi

if [ "${#MISSING_RUNTIMES[@]}" -eq 0 ]; then
  echo "No new chain runtimes found."
  exit 0
fi

echo "Missing runtimes detected: ${MISSING_RUNTIMES[*]}"

# Helper: verify document SHA-256 against upstream README table and JSON fields.
# Outputs "<doc_sha256> <review_sha256>" on stdout, or exits non-zero with error on stderr.
verify_runtime_doc() {
  local rt="$1"
  local doc_path="mainnet/fleet-runtime-authority/runtime-${rt}.json"
  local readme_path="mainnet/fleet-runtime-authority/README.md"

  local tmp_verify
  tmp_verify="$(mktemp -d)"
  TEMP_DIRS+=("$tmp_verify")

  git -C "$REPO_DIR" show "${UPSTREAM_REF}:${doc_path}" > "${tmp_verify}/doc.json"
  git -C "$REPO_DIR" show "${UPSTREAM_REF}:${readme_path}" > "${tmp_verify}/README.md"

  python3 -I - "$rt" "${tmp_verify}/doc.json" "${tmp_verify}/README.md" <<'PY'
import hashlib
import hmac
import json
import re
import sys

rt = sys.argv[1]
doc_file = sys.argv[2]
readme_file = sys.argv[3]
doc_name = f"runtime-{rt}.json"

with open(doc_file, "rb") as f:
    raw = f.read()

actual_sha = hashlib.sha256(raw).hexdigest().lower()

with open(readme_file, "r", encoding="utf-8") as f:
    readme = f.read()

matches = []
for line in readme.splitlines():
    stripped = line.strip()
    if not stripped.startswith("|") or not stripped.endswith("|"):
        continue
    cols = [c.strip() for c in stripped.strip("|").split("|")]
    if len(cols) < 3:
        continue
    doc_col = cols[1]
    sha_col = cols[2]
    # Match markdown link [`runtime-<n>.json`](runtime-<n>.json) or exact filename token.
    if re.search(rf"(?<![A-Za-z0-9_-]){re.escape(doc_name)}(?![A-Za-z0-9_-])", doc_col):
        sha_clean = sha_col.strip("`").strip().lower()
        matches.append(sha_clean)

if len(matches) == 0:
    print(f"ERROR: no Published table row found for {doc_name} in upstream README.md", file=sys.stderr)
    sys.exit(1)

unique_matches = sorted(set(matches))
if len(unique_matches) > 1:
    print(f"ERROR: conflicting SHA-256 rows for {doc_name} in upstream README.md: {unique_matches}", file=sys.stderr)
    sys.exit(1)

expected_sha = unique_matches[0]
if not re.fullmatch(r"[0-9a-f]{64}", expected_sha):
    print(f"ERROR: upstream README.md SHA-256 for {doc_name} is not a 64-char hex digest: {expected_sha!r}", file=sys.stderr)
    sys.exit(1)

if not hmac.compare_digest(actual_sha, expected_sha):
    print(
        f"ERROR: SHA-256 mismatch for {doc_name}: actual={actual_sha} expected_readme={expected_sha}",
        file=sys.stderr,
    )
    sys.exit(1)

try:
    doc = json.loads(raw.decode("utf-8"))
except Exception as exc:
    print(f"ERROR: {doc_name} is not valid JSON: {exc}", file=sys.stderr)
    sys.exit(3)

spec_ver = doc.get("runtime_version", {}).get("specVersion")
if spec_ver != int(rt):
    print(f"ERROR: {doc_name} specVersion={spec_ver!r} does not match filename runtime {rt}", file=sys.stderr)
    sys.exit(3)

review_sha = str(doc.get("runtime_review_sha256", "")).strip().lower()
if not re.fullmatch(r"[0-9a-f]{64}", review_sha):
    print(f"ERROR: {doc_name} runtime_review_sha256 is not a finalized 64-char hex digest: {review_sha!r}", file=sys.stderr)
    sys.exit(3)

print(f"{actual_sha} {review_sha}")
PY
}

# Helper: select upstream non-merge commits that add runtime <rt> admission and authority files.
select_runtime_commits() {
  local rt="$1"
  python3 -I - "$REPO_DIR" "$BASE_REF" "$UPSTREAM_REF" "$rt" <<'PY'
import re
import subprocess
import sys

repo_dir, base_ref, upstream_ref, rt = sys.argv[1:5]

forbidden_commits = ("f1f7ed05c6", "e3cfcb0abb", "39aecf4f86", "8126b3cf4d")
forbidden_paths = {
    "go.mod",
    "go.sum",
    "miner/run.go",
    "miner/direct_slot.go",
    "miner/extender_standing.go",
    "miner/provider_close_launch.go",
}

def is_allowed_path(path: str) -> bool:
    if path in forbidden_paths:
        return False
    if path.startswith("crv4/"):
        return True
    if path.startswith("mainnet/fleet-runtime-authority/"):
        return True
    if path == "miner/FLEET-MAINNET-RUNTIME.md":
        return True
    if path.startswith("validator/production_runtime_successor"):
        return True
    if path == "validator/runtime_successor_storage_test.go":
        return True
    return False

path_rt_re = re.compile(rf"(?:runtime-?{re.escape(rt)}|successor{re.escape(rt)})(?![0-9])")
msg_rt_re = re.compile(rf"(?i)\bruntime[- ]?{re.escape(rt)}\b")

rev_list = subprocess.check_output(
    ["git", "-C", repo_dir, "rev-list", "--no-merges", "--reverse", f"{base_ref}..{upstream_ref}"],
    text=True,
).splitlines()

selected = []
for sha in rev_list:
    sha = sha.strip()
    if not sha:
        continue
    if any(sha.startswith(fc) for fc in forbidden_commits):
        continue

    raw_status = subprocess.check_output(
        ["git", "-C", repo_dir, "diff-tree", "--no-commit-id", "--name-status", "-r", sha],
        text=True,
    ).splitlines()
    entries = []
    for line in raw_status:
        parts = line.split("\t")
        if len(parts) >= 2:
            status = parts[0].strip()
            path = parts[-1].strip()
            if path:
                entries.append((status, path))
    if not entries:
        continue
    if not all(is_allowed_path(path) for _, path in entries):
        continue

    subject = subprocess.check_output(
        ["git", "-C", repo_dir, "show", "-s", "--format=%s", sha],
        text=True,
    ).strip()

    doc_path = f"mainnet/fleet-runtime-authority/runtime-{rt}.json"
    adds_rt_file = any(status.startswith("A") and path_rt_re.search(path) for status, path in entries)
    touches_rt_doc = any(path == doc_path for _, path in entries)
    if adds_rt_file or touches_rt_doc or msg_rt_re.search(subject):
        selected.append(sha)

for sha in selected:
    print(sha)
PY
}

# Helper: run default build and test suite inside a worktree.
run_default_tests() {
  local wt="$1"
  (
    cd "$wt"
    export GOWORK=off
    echo "Running: go build ./..."
    go build ./...
    echo "Running: go test -count=1 ./crv4/..."
    go test -count=1 ./crv4/...
    echo "Running: go test -count=1 ./validator -run 'TestProductionRuntimeSuccessor|TestRuntimeSuccessorStorage'"
    go test -count=1 ./validator -run 'TestProductionRuntimeSuccessor|TestRuntimeSuccessorStorage'
    echo "Running: go test -count=1 ./miner -run 'TestDirectSlot|TestProviderExtenderSlot|TestFleetMainnet|TestFleetRuntime'"
    go test -count=1 ./miner -run 'TestDirectSlot|TestProviderExtenderSlot|TestFleetMainnet|TestFleetRuntime'
    if [ -f mainnet/fleet-runtime-authority/check_test.py ]; then
      echo "Running: python3 -E -s -m unittest mainnet/fleet-runtime-authority/check_test.py"
      python3 -E -s -m unittest mainnet/fleet-runtime-authority/check_test.py
    fi
  )
}

failures=0
processed=0
skipped=0

for rt in "${MISSING_RUNTIMES[@]}"; do
  echo "============================================================"
  echo "Processing runtime ${rt}"
  branch="chore/runtime-${rt}-intake"

  # Hard safety guard: never target main, master, or the base branch.
  if [ "$branch" = "main" ] || [ "$branch" = "master" ] || [ "$branch" = "$BASE_BRANCH" ]; then
    echo "ERROR: refusing to target protected branch '${branch}'" >&2
    failures=$((failures + 1))
    continue
  fi

  # Step 3a: Skip if an open PR already exists for this runtime (fail-closed on live runs).
  pr_rc=0
  existing_pr="$(pr_already_exists "$branch")" || pr_rc=$?
  if [ "$pr_rc" -eq 0 ]; then
    echo "Skipping runtime ${rt}: open pull request already exists (${existing_pr})."
    skipped=$((skipped + 1))
    continue
  elif [ "$pr_rc" -ne 1 ]; then
    echo "ERROR: open PR lookup failed for runtime ${rt}; refusing to continue." >&2
    failures=$((failures + 1))
    continue
  fi

  # Compute raw upstream authority document SHA-256 and initialize metadata file.
  if git -C "$REPO_DIR" cat-file -e "${UPSTREAM_REF}:mainnet/fleet-runtime-authority/runtime-${rt}.json" 2>/dev/null; then
    upstream_doc_sha="$(git -C "$REPO_DIR" show "${UPSTREAM_REF}:mainnet/fleet-runtime-authority/runtime-${rt}.json" | sha256sum | awk '{print $1}')"
  else
    upstream_doc_sha="unavailable"
  fi
  if [ -n "$OUTPUT_DIR" ]; then
    meta_file="${OUTPUT_DIR}/runtime-${rt}-meta.json"
  else
    meta_tmp_dir="$(mktemp -d)"
    TEMP_DIRS+=("$meta_tmp_dir")
    meta_file="${meta_tmp_dir}/runtime-${rt}-meta.json"
  fi
  write_runtime_meta "$meta_file" "$rt" "$upstream_doc_sha" "$UPSTREAM_HEAD" "$UPSTREAM_HEAD_SHORT" \
    "0" "not_run" "detected" "" "" "$DRY_RUN"

  # Step 3b: Verify SHA-256 of upstream runtime-<n>.json against upstream README.md.
  # Exit code 3 means the README SHA-256 matched, but later JSON/review_sha256 validation failed.
  verify_rc=0
  verify_out="$(verify_runtime_doc "$rt")" || verify_rc=$?
  if [ "$verify_rc" -ne 0 ]; then
    echo "ERROR: authority document verification failed for runtime ${rt}; refusing." >&2
    readme_matched="0"
    verify_fail_reason="authority document SHA-256 verification failed"
    if [ "$verify_rc" -eq 3 ]; then
      readme_matched="1"
      verify_fail_reason="authority document JSON or runtime_review_sha256 validation failed"
    fi
    write_runtime_meta "$meta_file" "$rt" "$upstream_doc_sha" "$UPSTREAM_HEAD" "$UPSTREAM_HEAD_SHORT" \
      "$readme_matched" "not_run" "failed" "$verify_fail_reason" "" "$DRY_RUN"
    if [ "$ALERT" -eq 1 ]; then
      send_discord_alert "$meta_file" "detected" || true
    fi
    failures=$((failures + 1))
    continue
  fi
  read -r doc_sha256 review_sha256 <<< "$verify_out"
  echo "Verified runtime-${rt}.json SHA-256: ${doc_sha256}"
  echo "Verified runtime_review_sha256:      ${review_sha256}"
  write_runtime_meta "$meta_file" "$rt" "$doc_sha256" "$UPSTREAM_HEAD" "$UPSTREAM_HEAD_SHORT" \
    "1" "not_run" "detected" "" "" "$DRY_RUN"

  # Step 3c: Select upstream commits for runtime <n>.
  mapfile -t selected_commits < <(select_runtime_commits "$rt")
  if [ "${#selected_commits[@]}" -eq 0 ]; then
    echo "ERROR: no safe upstream commits found for runtime ${rt}; manual port required." >&2
    write_runtime_meta "$meta_file" "$rt" "$doc_sha256" "$UPSTREAM_HEAD" "$UPSTREAM_HEAD_SHORT" \
      "1" "not_run" "failed" "no safe upstream commits found; manual port required" "" "$DRY_RUN"
    if [ "$ALERT" -eq 1 ]; then
      send_discord_alert "$meta_file" "detected" || true
    fi
    failures=$((failures + 1))
    continue
  fi
  echo "Selected ${#selected_commits[@]} upstream commit(s) for runtime ${rt}:"
  for c in "${selected_commits[@]}"; do
    echo "  - $(git -C "$REPO_DIR" show -s --format='%h %s' "$c")"
  done

  # Step 3d: Create an isolated temporary worktree from BASE_REF.
  wt_dir="$(mktemp -d)"
  rm -rf "$wt_dir"
  TEMP_WORKTREES+=("$wt_dir")
  git -C "$REPO_DIR" worktree add --detach "$wt_dir" "$BASE_REF" >/dev/null

  # Apply selected commits with cherry-pick -x.
  apply_ok=1
  applied_lines=()
  for c in "${selected_commits[@]}"; do
    short_sha="$(git -C "$REPO_DIR" rev-parse --short=10 "$c")"
    subject="$(git -C "$REPO_DIR" show -s --format='%s' "$c")"
    if ! git -C "$wt_dir" cherry-pick -x "$c" >/dev/null 2>&1; then
      echo "ERROR: cherry-pick conflict on commit ${short_sha} (${subject}); aborting runtime ${rt}." >&2
      git -C "$wt_dir" cherry-pick --abort >/dev/null 2>&1 || true
      apply_ok=0
      break
    fi
    applied_lines+=("- \`${short_sha}\`: ${subject}")
  done
  if [ "$apply_ok" -ne 1 ]; then
    write_runtime_meta "$meta_file" "$rt" "$doc_sha256" "$UPSTREAM_HEAD" "$UPSTREAM_HEAD_SHORT" \
      "1" "not_run" "failed" "cherry-pick conflict while applying upstream commits" "" "$DRY_RUN"
    if [ "$ALERT" -eq 1 ]; then
      send_discord_alert "$meta_file" "detected" || true
    fi
    failures=$((failures + 1))
    continue
  fi

  # Verify go.mod and go.sum were not touched.
  if [ -n "$(git -C "$wt_dir" diff --name-only "${BASE_REF}..HEAD" -- go.mod go.sum)" ]; then
    echo "ERROR: runtime ${rt} intake modified go.mod or go.sum; refusing." >&2
    write_runtime_meta "$meta_file" "$rt" "$doc_sha256" "$UPSTREAM_HEAD" "$UPSTREAM_HEAD_SHORT" \
      "1" "not_run" "failed" "intake modified go.mod or go.sum" "" "$DRY_RUN"
    if [ "$ALERT" -eq 1 ]; then
      send_discord_alert "$meta_file" "detected" || true
    fi
    failures=$((failures + 1))
    continue
  fi

  # Verify the resulting runtime-<n>.json in the worktree still matches the verified SHA-256.
  doc_wt_path="${wt_dir}/mainnet/fleet-runtime-authority/runtime-${rt}.json"
  if [ ! -f "$doc_wt_path" ]; then
    echo "ERROR: ${doc_wt_path} missing after applying commits for runtime ${rt}; refusing." >&2
    write_runtime_meta "$meta_file" "$rt" "$doc_sha256" "$UPSTREAM_HEAD" "$UPSTREAM_HEAD_SHORT" \
      "1" "not_run" "failed" "authority document missing after applying commits" "" "$DRY_RUN"
    if [ "$ALERT" -eq 1 ]; then
      send_discord_alert "$meta_file" "detected" || true
    fi
    failures=$((failures + 1))
    continue
  fi
  wt_sha256="$(sha256sum "$doc_wt_path" | awk '{print $1}')"
  if [ "$wt_sha256" != "$doc_sha256" ]; then
    echo "ERROR: worktree runtime-${rt}.json SHA-256 (${wt_sha256}) != verified upstream SHA-256 (${doc_sha256}); refusing." >&2
    write_runtime_meta "$meta_file" "$rt" "$doc_sha256" "$UPSTREAM_HEAD" "$UPSTREAM_HEAD_SHORT" \
      "1" "not_run" "failed" "worktree authority document SHA-256 mismatch" "" "$DRY_RUN"
    if [ "$ALERT" -eq 1 ]; then
      send_discord_alert "$meta_file" "detected" || true
    fi
    failures=$((failures + 1))
    continue
  fi

  # Step 3e: Run sync-tripwire.sh on the worktree HEAD.
  if ! bash "$TRIPWIRE_SCRIPT" "$wt_dir" HEAD --base "$BASE_REF"; then
    echo "ERROR: sync-tripwire failed for runtime ${rt}; refusing." >&2
    write_runtime_meta "$meta_file" "$rt" "$doc_sha256" "$UPSTREAM_HEAD" "$UPSTREAM_HEAD_SHORT" \
      "1" "not_run" "failed" "sync-tripwire check failed" "" "$DRY_RUN"
    if [ "$ALERT" -eq 1 ]; then
      send_discord_alert "$meta_file" "detected" || true
    fi
    failures=$((failures + 1))
    continue
  fi

  # Step 3f: Run build and tests.
  tests_summary="skipped (--skip-tests)"
  tests_status="skipped"
  if [ "$SKIP_TESTS" -eq 0 ]; then
    if [ -n "$TEST_CMD" ]; then
      echo "Running custom test command: ${TEST_CMD}"
      if ! (cd "$wt_dir" && bash -c "$TEST_CMD"); then
        echo "ERROR: tests failed for runtime ${rt}; refusing." >&2
        write_runtime_meta "$meta_file" "$rt" "$doc_sha256" "$UPSTREAM_HEAD" "$UPSTREAM_HEAD_SHORT" \
          "1" "failed" "failed" "tests failed" "" "$DRY_RUN"
        if [ "$ALERT" -eq 1 ]; then
          send_discord_alert "$meta_file" "detected" || true
        fi
        failures=$((failures + 1))
        continue
      fi
      tests_summary="passed (custom command: \`${TEST_CMD}\`)"
      tests_status="passed"
    else
      if ! run_default_tests "$wt_dir"; then
        echo "ERROR: default Go/Python test suite failed for runtime ${rt}; refusing." >&2
        write_runtime_meta "$meta_file" "$rt" "$doc_sha256" "$UPSTREAM_HEAD" "$UPSTREAM_HEAD_SHORT" \
          "1" "failed" "failed" "tests failed" "" "$DRY_RUN"
        if [ "$ALERT" -eq 1 ]; then
          send_discord_alert "$meta_file" "detected" || true
        fi
        failures=$((failures + 1))
        continue
      fi
      tests_summary="passed (\`go build ./...\`, \`go test -count=1 ./crv4/...\`, validator successor tests, miner direct-slot/extender/fleet-runtime tests, authority \`check_test.py\`)"
      tests_status="passed"
    fi
  fi

  # Step 3g: Render plain-English PR body (no em dashes, no upstream auto-links).
  pr_body_dir="$(mktemp -d)"
  TEMP_DIRS+=("$pr_body_dir")
  pr_body_file="${pr_body_dir}/pr-body-runtime-${rt}.md"

  {
    echo "## Summary"
    echo ""
    echo "Proposed intake for chain runtime \`${rt}\` from upstream \`urfoundation/sn\` \`main\`."
    echo ""
    echo "No chain runtime is adopted automatically. An authority document is a reviewed sign-off, so this pull request only proposes the change. A person must review the diff, verify the authority document digest against independent sources, and merge this pull request."
    echo ""
    echo "## Verification"
    echo ""
    echo "- Authority document: \`mainnet/fleet-runtime-authority/runtime-${rt}.json\`"
    echo "- Verified document SHA-256 (matched upstream README table): \`${doc_sha256}\`"
    echo "- Review SHA-256 inside document: \`${review_sha256}\`"
    echo "- Upstream head SHA: \`${UPSTREAM_HEAD}\` (short \`${UPSTREAM_HEAD_SHORT}\`)"
    echo "- Sync tripwire (\`scripts/sync-tripwire.sh\`): PASS"
    echo "- Tests: ${tests_summary}"
    echo ""
    echo "## Upstream Commits Applied"
    echo ""
    for line in "${applied_lines[@]}"; do
      echo "$line"
    done
    echo ""
    echo "## Labels and Review Notes"
    echo ""
    echo "- \`needs-fleet-deploy\` and \`security\` are not applied automatically. Apply them by hand after review if operators need to update their fleet."
    echo "- This workflow never commits or pushes to \`main\` and never creates tags."
    echo ""
    echo "## Follow-up for Provider Repos"
    echo ""
    echo "After this pull request merges into \`full-bars/sn\` \`main\`, open a pin-bump pull request in \`urnetwork-3.23-fix\`, \`full-bars/meso-miner\`, and \`urfoundation/meso-miner\` to update \`github.com/urfoundation/sn\` (keeping the required \`replace\` set from \`sn/go.mod\` and never introducing a local \`../quic-go\` replacement)."
  } > "$pr_body_file"

  if [ -n "$OUTPUT_DIR" ]; then
    cp "$pr_body_file" "${OUTPUT_DIR}/pr-body-runtime-${rt}.md"
  fi

  if [ "$PREPARE_ONLY" -eq 1 ]; then
    write_runtime_meta "$meta_file" "$rt" "$doc_sha256" "$UPSTREAM_HEAD" "$UPSTREAM_HEAD_SHORT" \
      "1" "$tests_status" "prepared" "" "" "0"
    git -C "$wt_dir" branch -f "$branch" HEAD >/dev/null
    git -C "$wt_dir" bundle create "${OUTPUT_DIR}/runtime-${rt}.bundle" "${BASE_REF}..refs/heads/${branch}" >/dev/null
    echo "Prepared bundle ${OUTPUT_DIR}/runtime-${rt}.bundle for branch '${branch}'."
    processed=$((processed + 1))
    continue
  fi

  if [ "$DRY_RUN" -eq 1 ]; then
    write_runtime_meta "$meta_file" "$rt" "$doc_sha256" "$UPSTREAM_HEAD" "$UPSTREAM_HEAD_SHORT" \
      "1" "$tests_status" "dry_run" "" "" "1"
    if [ "$ALERT" -eq 1 ]; then
      send_discord_alert "$meta_file" "detected" || true
    fi
    echo "DRY-RUN: would push branch '${branch}' to '${REMOTE_NAME}' and open PR against '${BASE_BRANCH}'."
    echo "--- Rendered PR Body (${branch}) ---"
    cat "$pr_body_file"
    echo "--- End PR Body ---"
    processed=$((processed + 1))
    continue
  fi

  write_runtime_meta "$meta_file" "$rt" "$doc_sha256" "$UPSTREAM_HEAD" "$UPSTREAM_HEAD_SHORT" \
    "1" "$tests_status" "detected" "" "" "0"
  if [ "$ALERT" -eq 1 ]; then
    send_discord_alert "$meta_file" "detected" || true
  fi

  if ! push_and_open_pr "$wt_dir" "$rt" "$branch" "$pr_body_file"; then
    if [ "$ALERT" -eq 1 ]; then
      send_discord_alert "$meta_file" "failure" "$RUN_URL" "" "failed to push intake branch or open pull request" || true
    fi
    failures=$((failures + 1))
    continue
  fi

  processed=$((processed + 1))
done

echo "============================================================"
echo "Runtime intake finished: processed=${processed} skipped=${skipped} failures=${failures}"
if [ "$failures" -gt 0 ]; then
  exit 1
fi
exit 0
