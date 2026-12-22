#!/bin/bash
set -eu
root=$(cd "$(dirname "$0")" && pwd)
tmp=$(mktemp -d)
trap 'rm -rf "$tmp"' EXIT
mkdir -p "$tmp/bin" "$tmp/home"
export HOME="$tmp/home" PATH="$tmp/bin:/usr/bin:/bin" TEST_TMP="$tmp"
cat > "$tmp/bin/curl" <<'STUB'
#!/bin/bash
[ "$CASE" != missing ]
STUB
cat > "$tmp/bin/urnet-tools" <<'STUB'
#!/bin/bash
printf '%s\n' "$*" >> "$TEST_TMP/calls"
if [ "${2:-}" = --tag ]; then
  if [ "$3" = "$EXPECTED_VERSION" ]; then
    count=$(cat "$TEST_TMP/repin_calls" 2>/dev/null || echo 0)
    count=$((count + 1))
    printf '%s\n' "$count" > "$TEST_TMP/repin_calls"
    if [ "$CASE" = repin_fail ]; then exit 1; fi
    if [ "$CASE" = old_gap ] && [ "$count" -eq 1 ]; then
      echo "verification could not confirm the new process is running within 120s"
      exit 1
    fi
  fi
  printf '%s\n' "$3" > "$TEST_TMP/version"
else
  case "$CASE" in
    foreign) printf '%s\n' v2026.12.2-1111111111-meso > "$TEST_TMP/version" ;;
    same_version) printf '%s\n' "$EXPECTED_VERSION" > "$TEST_TMP/version" ;;
    *) printf '%s\n' v2026.12.2-1114265350-sn > "$TEST_TMP/version" ;;
  esac
fi
STUB
cat > "$tmp/bin/provider" <<'STUB'
#!/bin/bash
cat "$TEST_TMP/version"
STUB
chmod +x "$tmp/bin/"*
[ "$(command -v curl)" = "$tmp/bin/curl" ]
[ "$(command -v urnet-tools)" = "$tmp/bin/urnet-tools" ]
export T_PROVIDER_BIN="$tmp/bin/provider" EXPECTED_VERSION=v2026.12.10-1121301690-sn EXPECTED_BASE=v2026.12.10-1121301690-sn
# Exercise the actual section without running the full provider workflow.
sed -n '/^# ---------- T\. Bare update/,/^# ---------- H2\./p' "$root/shakedown.sh" | sed '$d' > "$tmp/section"
cat > "$tmp/driver" <<'STUB'
#!/bin/bash
REPORT="$TEST_TMP/report"
section() { :; }
ok() { echo "PASS: $1"; }
bad() { echo "FAIL: $1"; }
t1bad() { bad "$1"; }
skip() { echo "SKIP: $1"; }
bin_version() {
  local bin="${1:-$T_PROVIDER_BIN}"
  "$bin" --version 2>&1 | grep -m1 -oE 'v[0-9]{4}\.[0-9]+\.[0-9]+-[0-9]+-sn' || true
}
run_check() { shift; "$@"; }
restart_provider() { echo mark; }
wait_client_id() { echo id; }
source "$TEST_TMP/section"
echo LATER_SECTIONS
STUB
for case_name in ok missing foreign repin_fail same_version old_gap; do
  export CASE="$case_name"
  : > "$tmp/calls"
  rm -f "$tmp/repin_calls"
  printf '%s\n' "$EXPECTED_VERSION" > "$tmp/version"
  rc=0
  bash "$tmp/driver" > "$tmp/out" 2>&1 || rc=$?
  case "$case_name" in
    ok) [ "$rc" -eq 0 ] && grep -q LATER_SECTIONS "$tmp/out" && [ "$(cat "$tmp/version")" = "$EXPECTED_VERSION" ] ;;
    missing) [ "$rc" -eq 0 ] && grep -q KNOWN-GAP "$tmp/out" && [ ! -s "$tmp/calls" ] ;;
    foreign) [ "$rc" -eq 0 ] && grep -q 'bare update did not advance' "$tmp/out" && grep -q LATER_SECTIONS "$tmp/out" && [ "$(cat "$tmp/version")" = "$EXPECTED_VERSION" ] ;;
    repin_fail) [ "$rc" -eq 0 ] && grep -q 're-pin to .* failed' "$tmp/out" && grep -q LATER_SECTIONS "$tmp/out" ;;
    same_version) [ "$rc" -eq 0 ] && grep -q LATER_SECTIONS "$tmp/out" && grep -q 'same-version no-op' "$tmp/out" && grep -q 'update path not exercised' "$tmp/out" && [ "$(cat "$tmp/version")" = "$EXPECTED_VERSION" ] ;;
    old_gap) [ "$rc" -eq 0 ] && grep -q LATER_SECTIONS "$tmp/out" && grep -q 're-pinned to .* after fetchLatestRelease exercise' "$tmp/out" && grep -q 'pre-refresh re-pin reproduced the known verification gap' "$tmp/out" && ! grep -q 'pre-refresh re-pin failed unexpectedly' "$tmp/out" && [ "$(cat "$tmp/version")" = "$EXPECTED_VERSION" ] ;;
  esac || { cat "$tmp/out"; echo "case $case_name failed" >&2; exit 1; }
done
printf '%s\n' 'section T stub cases passed'
