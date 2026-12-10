#!/bin/bash
set -eu
here="$(cd "$(dirname "$0")" && pwd)"
tmp="$(mktemp -d)"
trap 'rm -rf "$tmp"' EXIT
printf '#!/bin/sh\nexit "$STATUS_TEST_PGREP"\n' > "$tmp/pgrep"
chmod +x "$tmp/pgrep"
cp "$here/urnet-tools.sh" "$tmp/urnet-tools.sh"
cp "$here/../scripts/update_verify.sh" "$tmp/update_verify.sh"
export PATH="$tmp:$PATH"
export STATUS_TEST_PGREP=0
output="$(bash "$tmp/urnet-tools.sh" status)"
[[ "$output" == *"Status: Running"* ]]
export STATUS_TEST_PGREP=1
output="$(bash "$tmp/urnet-tools.sh" status)"
[[ "$output" == *"Status: Stopped"* ]]
printf 'status checks passed\n'
