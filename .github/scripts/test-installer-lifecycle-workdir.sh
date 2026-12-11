#!/bin/sh
set -eu

script_dir=$(CDPATH= cd -- "$(dirname -- "$0")" && pwd)
line=$(sed -n '/^WORK=$(mktemp -d /p' "$script_dir/installer-lifecycle.sh")
[ -n "$line" ] || exit 1

# Exercise the actual allocation line with a stub. No installer is run.
mktemp() {
    [ "$1" = -d ] || return 1
    printf '%s\n' "$2"
}
unset INSTALLER_WORK_TMPDIR
eval "$line"
[ "$WORK" = '/var/tmp/installer-lifecycle.XXXXXX' ]
INSTALLER_WORK_TMPDIR=/custom-staging
export INSTALLER_WORK_TMPDIR
eval "$line"
[ "$WORK" = '/custom-staging/installer-lifecycle.XXXXXX' ]
printf '%s\n' 'installer lifecycle staging path: PASS'
