#!/bin/bash
# Test Provider_Install_FreeBSD.sh link_provider and remove_provider_link helpers.
# Runs deterministically against a temp directory with stubbed priv.
set -u

here="$(cd "$(dirname "$0")" && pwd)"
installer="$here/Provider_Install_FreeBSD.sh"

fails=0
pass() { printf 'ok   %s\n' "$1"; }
fail() { printf 'FAIL %s\n' "$1"; fails=$((fails + 1)); }
assert_eq() {
    if [ "$1" = "$2" ]; then pass "$3"; else
        fail "$3"
        printf '     expected: %s\n     actual:   %s\n' "$1" "$2"
    fi
}

tmpd="$(mktemp -d "${TMPDIR:-/tmp}/provider-link-freebsd.XXXXXX")" || exit 1
trap 'rm -rf "$tmpd"' EXIT

# Source functions from the installer without running its arg-parsing dispatch.
lib="$tmpd/freebsd_lib.sh"
sed '/^# --- arg parsing ---$/,$d' "$installer" > "$lib"
HOME="$tmpd/home"
mkdir -p "$HOME"
# shellcheck source=/dev/null
. "$lib"

# Stub priv so commands execute directly inside our temp dir without sudo/root.
priv() {
    command "$@"
}

install_path="$tmpd/urnetwork-provider"
provider_bin="$install_path/bin/urnetwork"
mkdir -p "$install_path/bin"

# 1. Link is not created when the target binary does not exist.
link_provider
assert_eq "0" "$([ -L "$install_path/bin/provider" ] && echo 1 || echo 0)" "freebsd: provider link skipped when target missing"

printf '#!/bin/sh\necho urnetwork-v1\n' > "$provider_bin"
chmod 755 "$provider_bin"

# 2. Link created as relative symlink to urnetwork and resolves on PATH.
link_provider
assert_eq "urnetwork" "$(readlink "$install_path/bin/provider")" "freebsd: provider links relatively to urnetwork"
out="$(env -i HOME="$HOME" PATH="$install_path/bin:/usr/bin:/bin" sh -c 'provider' 2>&1)"
assert_eq "urnetwork-v1" "$out" "freebsd: provider runs urnetwork via PATH"

# 3. Update/reinstall flow: swapping urnetwork via staged binary and re-running
#    link_provider keeps provider pointing at the new binary.
staged="$install_path/bin/.urnetwork.new.$$"
printf '#!/bin/sh\necho urnetwork-v2\n' > "$staged"
chmod 755 "$staged"
mv -f "$staged" "$provider_bin"
link_provider
assert_eq "urnetwork" "$(readlink "$install_path/bin/provider")" "freebsd: provider link stays relative on update"
out="$(env -i HOME="$HOME" PATH="$install_path/bin:/usr/bin:/bin" sh -c 'provider' 2>&1)"
assert_eq "urnetwork-v2" "$out" "freebsd: provider follows swapped urnetwork binary"

# 4. Stale/broken symlink is repointed.
ln -sfn /nonexistent/old-provider "$install_path/bin/provider"
link_provider
assert_eq "urnetwork" "$(readlink "$install_path/bin/provider")" "freebsd: stale provider symlink is repointed"

# 5. Symlink pointing elsewhere is repointed.
ln -sfn /usr/bin/true "$install_path/bin/provider"
link_provider
assert_eq "urnetwork" "$(readlink "$install_path/bin/provider")" "freebsd: foreign provider symlink is repointed"

# 6. Real file named provider is left alone.
rm -f "$install_path/bin/provider"
printf 'theirs\n' > "$install_path/bin/provider"
link_provider 2>/dev/null
assert_eq "0" "$([ -L "$install_path/bin/provider" ] && echo 1 || echo 0)" "freebsd: real provider file stays a real file"
assert_eq "theirs" "$(cat "$install_path/bin/provider")" "freebsd: real provider file content is untouched"

# 7. remove_provider_link leaves a real file alone.
remove_provider_link
assert_eq "theirs" "$(cat "$install_path/bin/provider")" "freebsd: remove_provider_link leaves real file alone"

# 8. remove_provider_link leaves a symlink pointing elsewhere alone.
rm -f "$install_path/bin/provider"
ln -sfn /usr/bin/true "$install_path/bin/provider"
remove_provider_link
assert_eq "/usr/bin/true" "$(readlink "$install_path/bin/provider")" "freebsd: remove_provider_link leaves foreign symlink alone"

# 9. remove_provider_link removes our symlink.
link_provider
remove_provider_link
assert_eq "0" "$([ -L "$install_path/bin/provider" ] && echo 1 || echo 0)" "freebsd: remove_provider_link removes our link"

if [ "$fails" -ne 0 ]; then
    printf 'FAILED (%d failures)\n' "$fails"
    exit 1
fi
printf 'ALL PASSED (freebsd)\n'
