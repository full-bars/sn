#!/usr/bin/env bash
# Exercise the actual distro checks against deterministic provider fixtures.
# Usage: GATE_SERVER_BIN=/path/to/release-server sh test_identity_gate_wait.sh MODE
# MODE: signed-in, gated, old, key-only, request-only, zero-exit, no-curl.
# signed-in is the passing fixture: a signed-in fresh dir creates its key and
# makes one registration call, and a fresh dir with no sign-in refuses without
# a key or call. gated refuses both; old allocates in both; key-only and
# request-only break the signed-in contract; zero-exit exits 0 on refusal.
# no-curl runs the passing fixture with curl removed from PATH; both checks
# must report SKIP-UNSUPPORTED instead of a product FAIL.
set -u
here=$(cd "$(dirname "$0")" && pwd)
work=$(mktemp -d); trap 'rm -rf "$work"' EXIT
mode=${1:?fixture mode required}
: "${GATE_SERVER_BIN:?build the fake release server first}"

awk '/^b1_identity_gate\(\) \{/{p=1} p{print} p&&/^}/{exit}' "$here/distro-features.sh" >"$work/fn.sh"
[ -s "$work/fn.sh" ] || exit 2
cat >"$work/fake-provider" <<'PY'
#!/usr/bin/env python3
import os, socket, sys, urllib.error, urllib.request
state = os.path.join(os.environ['HOME'], '.urnetwork')
sock = socket.socket(socket.AF_UNIX)
sock.bind(os.path.join(state, 'provider.sock'))
mode = os.environ['GATE_FIXTURE_MODE']
signed_in = os.path.isfile(os.path.join(state, 'jwt'))
if not signed_in and mode == 'signed-in':
    # No sign-in token: the provider refuses before touching the registration
    # endpoint and tells the operator how to sign this device in.
    print("This device isn't signed in yet. Set it up with: provider setup")
    sys.exit(3)
if mode == 'signed-in':
    key, post, code = True, True, 1
elif mode == 'gated':
    key, post, code = False, False, 1
elif mode == 'old':
    key, post, code = True, True, 1
elif mode == 'key-only':
    key, post, code = True, False, 1
elif mode == 'request-only':
    key, post, code = False, True, 1
elif mode == 'zero-exit':
    key, post, code = False, False, 0
else:
    raise SystemExit('unknown fixture mode: ' + mode)
if key:
    open(os.path.join(state, '.provider.key'), 'w').close()
if post:
    api = next(x.split('=', 1)[1] for x in sys.argv if x.startswith('--api_url='))
    try:
        urllib.request.urlopen(urllib.request.Request(api + '/network/register-client-v1', data=b'{}'), timeout=3)
    except urllib.error.HTTPError:
        pass
print('registration requires --allow-client-registration')
sys.exit(code)
PY
chmod +x "$work/fake-provider"
printf 'synthetic sign-in token\n' >"$work/jwt"
WORK=$work MINER_BIN=$work/fake-provider JWT_FILE=$work/jwt BIN_DIR=''
GATE_FIXTURE_MODE=$mode
export WORK MINER_BIN JWT_FILE BIN_DIR GATE_SERVER_BIN GATE_FIXTURE_MODE
if [ "$mode" = no-curl ]; then
    GATE_FIXTURE_MODE=signed-in
    # A PATH that holds every tool except curl (wget may stay available).
    mkdir "$work/nocurl-bin"
    old_ifs=$IFS; IFS=:
    for d in $PATH; do
        [ -d "$d" ] || continue
        for f in "$d"/*; do
            b=${f##*/}
            [ "$b" = curl ] && continue
            [ -x "$f" ] && [ ! -e "$work/nocurl-bin/$b" ] && ln -s "$f" "$work/nocurl-bin/$b"
        done
    done
    IFS=$old_ifs
    PATH=$work/nocurl-bin
    if command -v curl >/dev/null 2>&1; then echo "curl still on PATH" >&2; exit 2; fi
fi
result=0
fresh_skip=0
signed_skip=0
record() {
    printf '%s %s: %s\n' "$1" "$2" "$3"
    [ "$1" != FAIL ] || result=1
    [ "$1:$2" != SKIP-UNSUPPORTED:identity-gate-fresh ] || fresh_skip=1
    [ "$1:$2" != SKIP-UNSUPPORTED:identity-gate-signed-in ] || signed_skip=1
}
have() { command -v "$1" >/dev/null 2>&1; }
miner_help() { return 1; }
. "$work/fn.sh"
b1_identity_gate
if [ "$mode" = no-curl ]; then
    if [ "$fresh_skip" != 1 ] || [ "$signed_skip" != 1 ]; then
        echo "no-curl: identity-gate checks were not both reported as SKIP-UNSUPPORTED" >&2
        result=1
    fi
fi
exit "$result"
