#!/bin/bash
# test_miner_entrypoint.sh: the sn miner image onboarding contract, run against
# a stub provider binary on the dev host. Offline, fake credentials only.
#
# Covers: the AUTH selector fail-closed paths, the environment-to-flag mapping
# for cli/miner, the stored-session policy (reuse / expired / unparseable), and
# that no auth code, password or token ever reaches the logs.
set -u

HERE="$(cd "$(dirname "$0")" && pwd)"
REPO="${REPO_DIR:-$(cd "$HERE/../.." && pwd)}"
tmp="$(mktemp -d)"
trap 'rm -rf "$tmp"' EXIT

pass=0
fail=0
t() {
  local name="$1"
  shift
  if "$@" >/dev/null 2>&1; then
    pass=$((pass+1)); echo "PASS: $name"; return 0
  else
    fail=$((fail+1)); echo "FAIL: $name"; return 1
  fi
}

b64url() { printf '%s' "$1" | base64 | tr -d '\r\n' | tr '+/' '-_' | tr -d '='; }
hdr='eyJhbGciOiJIUzI1NiIsInR5cCI6IkpXVCJ9'
now="$(date +%s)"
mkjwt() { printf '%s.%s.sig' "$hdr" "$(b64url "$1")"; }

APP="$tmp/app"
mkdir -p "$APP"
# The entrypoint execs $APP_DIR/start_miner.sh, so stage the scripts next to
# the stub exactly as the image does.
cp "$REPO"/docker/miner/entrypoint.sh "$REPO"/docker/miner/start_miner.sh "$REPO"/docker/miner/jwt_verify.sh "$REPO"/docker/miner/provider_env.sh "$APP/"
chmod +x "$APP"/*.sh
printf 'fake-hotkey-seed-not-real\n' > "$tmp/seed.bin"

# Stub provider: records argv, writes a session on auth, and exits with the
# code in $STUB_EXIT (default 0) on provide.
cat > "$APP/urnetwork_amd64_stable" <<'STUB'
#!/bin/sh
echo "argv: $*" >> "$STUB_LOG"
case "$1" in
  --version) echo "v0.0.0-stub"; exit 0 ;;
  auth)
    case "$STUB_JWT" in "$URNETWORK_STATE_DIR"/*) ;; *) echo "wrong exported state directory" >&2; exit 90 ;; esac
    have_operator=0; have_url=0
    for arg in "$@"; do
      case "$arg" in --operator=*) have_operator=1 ;; --operators-url=*) have_url=1 ;; esac
    done
    if [ "$have_url" = 1 ] && [ "$have_operator" = 0 ]; then
      echo 'auth: --operators-url only applies with --operator' >&2; exit 2
    fi
    mkdir -p "$(dirname "$STUB_JWT")"
    printf '%s\n' "$STUB_JWT_VALUE" > "$STUB_JWT"
    echo "Jwt written to $STUB_JWT"
    exit 0
    ;;
  proxy) exit 0 ;;
  provide)
    printf 'registration-env: %s\n' "${ALLOW_CLIENT_REGISTRATION-<unset>}" >> "$STUB_LOG"
    for arg in "$@"; do
      case "$arg" in --operator=*) echo 'provide has no --operator mode' >&2; exit 2 ;; esac
    done
    exit "${STUB_EXIT:-0}" ;;
esac
exit 0
STUB
chmod +x "$APP/urnetwork_amd64_stable"

VALID_JWT="$(mkjwt "{\"sub\":\"1\",\"exp\":$((now + 3600)),\"nbf\":$((now - 3600))}")"
EXPIRED_JWT="$(mkjwt "{\"sub\":\"1\",\"exp\":$((now - 3600))}")"
FAKE_CODE="fake-auth-code-not-real-0001"
FAKE_PW="fake-password-not-real-0002"

run_entry() { # run_entry <home> <jwt_relpath_or_-> <jwt_value> <log> <exit_code> [env...]
  local home="$1" rel="$2" jwt="$3" log="$4" code="$5"
  shift 5
  local jwt_path="$home/.urnetwork/jwt"
  if [ "$rel" != "-" ]; then
    jwt_path="$home/$rel"
  fi
  env -i PATH="$PATH" HOME="$home" APP_DIR="$APP" \
    STUB_LOG="$log" STUB_JWT="$jwt_path" STUB_JWT_VALUE="$jwt" STUB_EXIT="$code" \
    "$@" sh "$APP/entrypoint.sh" > "$log.out" 2>&1
}

echo "--- AUTH selector fail-closed paths ---"
h="$tmp/h1"; mkdir -p "$h/.urnetwork"
run_entry "$h" "-" "" "$tmp/l1" 0; rc=$?
t "no AUTH at all fails with a clear message" sh -c "grep -q 'ERROR: set AUTH=userpass|authcode' '$tmp/l1.out' && [ $rc -eq 1 ]"

h="$tmp/h2"; mkdir -p "$h/.urnetwork"
run_entry "$h" "-" "" "$tmp/l2" 0 AUTH=userpass; rc=$?
t "AUTH=userpass without credentials names USER_AUTH and PASSWORD" sh -c "grep -q 'ERROR: AUTH=userpass requires USER_AUTH and PASSWORD to be set' '$tmp/l2.out' && [ $rc -eq 1 ]"

h="$tmp/h3"; mkdir -p "$h/.urnetwork"
run_entry "$h" "-" "" "$tmp/l3" 0 AUTH=authcode; rc=$?
t "AUTH=authcode without a code or session fails closed" sh -c "grep -q 'ERROR: AUTH=authcode requires AUTHCODE' '$tmp/l3.out' && [ $rc -eq 1 ]"

h="$tmp/h4"; mkdir -p "$h/.urnetwork"
run_entry "$h" "-" "" "$tmp/l4" 0 AUTH=INVALID; rc=$?
t "invalid AUTH is rejected by name" sh -c "grep -q \"ERROR: Invalid AUTH 'INVALID'\" '$tmp/l4.out' && [ $rc -eq 1 ]"

h="$tmp/h5"; mkdir -p "$h/.urnetwork"
run_entry "$h" "-" "" "$tmp/l5" 0 AUTH=userpass USER_AUTH=u; rc=$?
t "missing PASSWORD alone is named" sh -c "grep -q 'ERROR: AUTH=userpass requires PASSWORD to be set' '$tmp/l5.out' && [ $rc -eq 1 ]"

echo "--- happy path and the env-to-flag mapping ---"
h="$tmp/h6"
run_entry "$h" "-" "$VALID_JWT" "$tmp/l6" 0 \
  AUTH=authcode AUTHCODE="$FAKE_CODE" ALL_OPERATORS=Y AUTO_REGISTER=Y \
  HOTKEY_SEED_FILE="$tmp/seed.bin" ALLOW_CLIENT_REGISTRATION=Y MAX_MEMORY=1500mib \
  OPERATORS_URL=http://127.0.0.1:9/operators.yml PROVIDER_ARGS="--quarantine-rejected-sign-in"
t "AUTHCODE is passed to network auth without operators URL" sh -c "grep -Eq '^argv: auth $FAKE_CODE -f$' '$tmp/l6'"
t "the operator flags are passed to provide" sh -c "grep -q 'argv: provide --all-operators --auto-register --hotkey_seed_file=$tmp/seed.bin --max-memory=1500mib --allow-client-registration --quarantine-rejected-sign-in --operators-url=http://127.0.0.1:9/operators.yml' '$tmp/l6'"
t "the session file is created and reported" sh -c "[ -s '$h/.urnetwork/jwt' ] && grep -q 'Session written to' '$tmp/l6.out'"
t "no auth code or password in the logs" sh -c "! grep -q '$FAKE_CODE' '$tmp/l6.out' && ! grep -q 'fake-password' '$tmp/l6.out'"
t "the wallet reminder is logged" grep -q "A payout wallet and consent must be set" "$tmp/l6.out"

echo "--- ALLOW_CLIENT_REGISTRATION and validation ---"
h="$tmp/h7"
run_entry "$h" "-" "$VALID_JWT" "$tmp/l7" 0 AUTH=authcode AUTHCODE="$FAKE_CODE" ALL_OPERATORS=Y
t "auto omits --allow-client-registration" sh -c "grep -q 'argv: provide --all-operators$' '$tmp/l7'"
t "unset container registration mode reaches the miner as auto" sh -c "grep -Eq '^registration-env: auto$' '$tmp/l7'"
h="$tmp/h7empty"
run_entry "$h" "-" "$VALID_JWT" "$tmp/l7empty" 0 AUTH=authcode AUTHCODE="$FAKE_CODE" ALLOW_CLIENT_REGISTRATION=
t "empty container registration mode reaches the miner as auto" sh -c "grep -Eq '^registration-env: auto$' '$tmp/l7empty'"

# N passes through without permission, and adds no registration flag.
h="$tmp/h7n"
run_entry "$h" "-" "$VALID_JWT" "$tmp/l7n" 0 AUTH=authcode AUTHCODE="$FAKE_CODE" ALL_OPERATORS=Y ALLOW_CLIENT_REGISTRATION=N
t "N adds no registration flag" sh -c "grep -q 'argv: provide --all-operators$' '$tmp/l7n'"
t "N reaches the miner without being changed to auto" sh -c "grep -Eq '^registration-env: N$' '$tmp/l7n'"

h="$tmp/h8"; mkdir -p "$h/.urnetwork"
run_entry "$h" "-" "" "$tmp/l8" 0 AUTH=authcode AUTHCODE="$FAKE_CODE" AUTO_REGISTER=Y; rc=$?
t "AUTO_REGISTER without HOTKEY_SEED_FILE fails closed" sh -c "grep -q 'AUTO_REGISTER=Y requires HOTKEY_SEED_FILE' '$tmp/l8.out' && [ $rc -eq 1 ]"

h="$tmp/h9"; mkdir -p "$h/.urnetwork"
run_entry "$h" "-" "" "$tmp/l9" 0 AUTH=authcode AUTHCODE="$FAKE_CODE" AUTO_REGISTER=Y \
  HOTKEY_SEED_FILE="$tmp/seed.bin"; rc=$?
t "AUTO_REGISTER without ALL_OPERATORS fails closed" sh -c "grep -q 'AUTO_REGISTER=Y requires ALL_OPERATORS=Y' '$tmp/l9.out' && [ $rc -eq 1 ]"

h="$tmp/h10"; mkdir -p "$h/.urnetwork"
run_entry "$h" "-" "" "$tmp/l10" 0 AUTH=authcode AUTHCODE="$FAKE_CODE" \
  HOTKEY_SEED_FILE="$tmp/missing-seed.bin"; rc=$?
t "a missing HOTKEY_SEED_FILE is named" sh -c "grep -q 'HOTKEY_SEED_FILE=.*missing-seed.bin is missing or empty' '$tmp/l10.out' && [ $rc -eq 1 ]"

h="$tmp/h11"; mkdir -p "$h/.urnetwork"
run_entry "$h" "-" "" "$tmp/l11" 0 AUTH=authcode AUTHCODE="$FAKE_CODE" ALLOW_CLIENT_REGISTRATION=maybe; rc=$?
t "an unknown ALLOW_CLIENT_REGISTRATION value is rejected" sh -c "grep -q 'ALLOW_CLIENT_REGISTRATION must be true/1/yes/y/on or false/0/no/n/off' '$tmp/l11.out' && [ $rc -eq 1 ]"

echo "--- stored session policy ---"
h="$tmp/h12"; mkdir -p "$h/.urnetwork"; printf '%s\n' "$VALID_JWT" > "$h/.urnetwork/jwt"
run_entry "$h" "-" "$VALID_JWT" "$tmp/l12" 0 AUTH=authcode
t "a stored valid session skips auth" sh -c "! grep -q 'argv: auth' '$tmp/l12' && grep -q 'Existing session found' '$tmp/l12.out'"

h="$tmp/h13"; mkdir -p "$h/.urnetwork"; printf '%s\n' "$EXPIRED_JWT" > "$h/.urnetwork/jwt"
run_entry "$h" "-" "$VALID_JWT" "$tmp/l13" 0 AUTH=authcode AUTHCODE="$FAKE_CODE"
t "an expired session is replaced when a code exists" sh -c "grep -q 'stored session is expired; removing it' '$tmp/l13.out' && grep -q 'argv: auth' '$tmp/l13'"

h="$tmp/h14"; mkdir -p "$h/.urnetwork"; printf '%s\n' "$EXPIRED_JWT" > "$h/.urnetwork/jwt"
run_entry "$h" "-" "$EXPIRED_JWT" "$tmp/l14" 0 AUTH=authcode
t "an expired session with no code is left in place" sh -c "[ -s '$h/.urnetwork/jwt' ] && grep -q 'no credentials are provided to re-authenticate' '$tmp/l14.out'"

h="$tmp/h15"; mkdir -p "$h/.urnetwork"; printf 'not-a-jwt\n' > "$h/.urnetwork/jwt"
run_entry "$h" "-" "not-a-jwt" "$tmp/l15" 0 AUTH=authcode
t "an unparseable session is left in place for the miner to report" sh -c "[ -s '$h/.urnetwork/jwt' ] && grep -q 'could not be validated locally' '$tmp/l15.out'"

h="$tmp/h23"; mkdir -p "$h/.urnetwork"; printf '%s\n' "$EXPIRED_JWT" > "$h/.urnetwork/jwt"
run_entry "$h" "-" "" "$tmp/l23" 0 AUTH=authcode
t "an expired session with no code still reaches provide for the miner to report" sh -c "grep -q 'expired; not reusing it' '$tmp/l23.out' && grep -q 'miner will report the auth state' '$tmp/l23.out' && grep -q 'argv: provide' '$tmp/l23' && [ -s '$h/.urnetwork/jwt' ]"

echo "--- operator mode ---"
h="$tmp/h16"
run_entry "$h" ".urnetwork/operators/example.invalid/jwt" "$VALID_JWT" "$tmp/l16" 0 AUTH=authcode AUTHCODE="$FAKE_CODE" \
  ALL_OPERATORS=Y OPERATOR=example.invalid HOTKEY_SEED_FILE="$tmp/seed.bin" OPERATORS_URL=http://127.0.0.1:9/operators.yml
t "OPERATOR signs in with --operator and the code (the auth grammar takes one credential)" sh -c "grep -q 'argv: auth --operator=example.invalid --operators-url=http://127.0.0.1:9/operators.yml $FAKE_CODE -f' '$tmp/l16' && [ -s '$h/.urnetwork/operators/example.invalid/jwt' ]"

h="$tmp/h19"
run_entry "$h" ".urnetwork/operators/example.invalid/jwt" "$VALID_JWT" "$tmp/l19" 0 AUTH=authcode \
  ALL_OPERATORS=Y OPERATOR=example.invalid HOTKEY_SEED_FILE="$tmp/seed.bin"
t "OPERATOR with only a seed signs in with --hotkey_seed_file" sh -c "grep -q 'argv: auth --operator=example.invalid --hotkey_seed_file=$tmp/seed.bin -f' '$tmp/l19' && [ -s '$h/.urnetwork/operators/example.invalid/jwt' ]"

h="$tmp/h20"; mkdir -p "$h/.urnetwork"
run_entry "$h" "-" "" "$tmp/l20" 0 AUTH=authcode HOTKEY_SEED_FILE="$tmp/seed.bin"; rc=$?
t "a seed without OPERATOR and without auto-register fails closed" sh -c "grep -q 'no usable credential: set AUTHCODE, or OPERATOR with HOTKEY_SEED_FILE' '$tmp/l20.out' && [ $rc -eq 1 ]"

h="$tmp/h21"
run_entry "$h" ".urnetwork/operators/example.invalid/jwt" "$VALID_JWT" "$tmp/l21" 0 AUTH=authcode \
  ALL_OPERATORS=Y AUTO_REGISTER=Y HOTKEY_SEED_FILE="$tmp/seed.bin"
t "auto-register delegates the sign-in to provide" sh -c "grep -q 'auto-register will sign in operators that have no session' '$tmp/l21.out' && ! grep -q 'argv: auth' '$tmp/l21' && grep -q 'argv: provide --all-operators --auto-register --hotkey_seed_file' '$tmp/l21'"

h="$tmp/h22"
run_entry "$h" "-" "$VALID_JWT" "$tmp/l22" 0 AUTH=authcode ALL_OPERATORS=Y
t "ALL_OPERATORS with no credential runs without a network sign-in" sh -c "grep -q \"uses each operator's stored session\" '$tmp/l22.out' && ! grep -q 'argv: auth' '$tmp/l22' && grep -q 'argv: provide --all-operators' '$tmp/l22'"

echo "--- operator argv and boolean spellings ---"
h="$tmp/url-refused"
run_entry "$h" - "$VALID_JWT" "$tmp/url-refused.log" 0 URNETWORK_AUTH_CODE="$FAKE_CODE" OPERATORS_URL=http://127.0.0.1:9/operators.yml; rc=$?
t "URL without an operator mode is refused before auth and names both modes" sh -c '[ "$1" -ne 0 ] && grep -Eq "OPERATORS_URL requires operator-scoped auth.*all-operators provide.*non-operator auth cannot use it" "$2.out" && [ ! -s "$2" ]' _ "$rc" "$tmp/url-refused.log"

h="$tmp/operator-refused"
run_entry "$h" .urnetwork/operators/example.invalid/jwt "$VALID_JWT" "$tmp/operator-refused.log" 0 URNETWORK_AUTH_CODE="$FAKE_CODE" OPERATOR=example.invalid; rc=$?
t "OPERATOR alone is refused before auth because single-operator provide is unsupported" sh -c '[ "$1" -ne 0 ] && grep -Eq "OPERATOR alone cannot provide:.*no single-operator provide mode" "$2.out" && [ ! -s "$2" ]' _ "$rc" "$tmp/operator-refused.log"

t "operator auth with URL starts all-operators provide with URL" sh -c 'grep -Eq "^argv: provide --all-operators --hotkey_seed_file=$2 --operators-url=http://127.0.0.1:9/operators.yml$" "$1"' _ "$tmp/l16" "$tmp/seed.bin"

h="$tmp/on-code"; log="$tmp/on-code.log"
run_entry "$h" - "$VALID_JWT" "$log" 0 ALL_OPERATORS=on URNETWORK_AUTH_CODE="$FAKE_CODE" OPERATORS_URL=http://127.0.0.1:9/operators.yml; rc=$?
t "ALL_OPERATORS=on with network auth sends URL only to provide" sh -c '[ "$1" -eq 0 ] && grep -Fxq "argv: auth $3 -f" "$2" && grep -Fxq "argv: provide --all-operators --operators-url=http://127.0.0.1:9/operators.yml" "$2"' _ "$rc" "$log" "$FAKE_CODE"

h="$tmp/refused-session"; mkdir -p "$h/.urnetwork/operators/example.invalid"
printf '%s\n' "$EXPIRED_JWT" > "$h/.urnetwork/operators/example.invalid/jwt"
run_entry "$h" .urnetwork/operators/example.invalid/jwt "$VALID_JWT" "$tmp/refused-session.log" 0 URNETWORK_AUTH_CODE="$FAKE_CODE" OPERATOR=example.invalid; rc=$?
t "refusing single-operator provide preserves the existing expired session" sh -c '[ "$1" -ne 0 ] && [ "$(cat "$2")" = "$3" ] && [ ! -s "$4" ]' _ "$rc" "$h/.urnetwork/operators/example.invalid/jwt" "$EXPIRED_JWT" "$tmp/refused-session.log"

h="$tmp/direct-refused"; log="$tmp/direct-refused.log"
env -i PATH="$PATH" HOME="$h" APP_DIR="$APP" STUB_LOG="$log" STUB_JWT="$h/.urnetwork/jwt" STUB_JWT_VALUE="$VALID_JWT" URNETWORK_AUTH_CODE="$FAKE_CODE" OPERATORS_URL=http://127.0.0.1:9/operators.yml sh "$APP/start_miner.sh" > "$log.out" 2>&1; rc=$?
t "direct start refuses URL without an operator mode" sh -c '[ "$1" -ne 0 ] && grep -Eq "OPERATORS_URL requires operator-scoped auth" "$2.out" && [ ! -s "$2" ]' _ "$rc" "$log"

for spelling in true 1 yes y on TrUe ON; do
  h="$tmp/all-$spelling"; log="$tmp/all-$spelling.log"
  run_entry "$h" - "$VALID_JWT" "$log" 0 "ALL_OPERATORS=$spelling" OPERATORS_URL=http://127.0.0.1:9/operators.yml; rc=$?
  t "ALL_OPERATORS=$spelling selects all operators without AUTH" sh -c '[ "$1" -eq 0 ] && grep -Eq "^argv: provide --all-operators --operators-url=http://127.0.0.1:9/operators.yml$" "$2" && ! grep -Eq "^argv: auth" "$2"' _ "$rc" "$log"
done
for spelling in false 0 no n off FaLsE OFF; do
  h="$tmp/all-$spelling"; log="$tmp/all-$spelling.log"
  run_entry "$h" - "$VALID_JWT" "$log" 0 URNETWORK_AUTH_CODE="$FAKE_CODE" "ALL_OPERATORS=$spelling"; rc=$?
  t "ALL_OPERATORS=$spelling starts plain provide" sh -c '[ "$1" -eq 0 ] && grep -Eq "^argv: provide$" "$2"' _ "$rc" "$log"
done
for spelling in true 1 yes y on TrUe ON; do
  h="$tmp/auto-$spelling"; log="$tmp/auto-$spelling.log"
  run_entry "$h" - "$VALID_JWT" "$log" 0 ALL_OPERATORS=on "AUTO_REGISTER=$spelling" HOTKEY_SEED_FILE="$tmp/seed.bin"; rc=$?
  t "AUTO_REGISTER=$spelling reaches provide" sh -c '[ "$1" -eq 0 ] && grep -Eq "^argv: provide --all-operators --auto-register --hotkey_seed_file=" "$2"' _ "$rc" "$log"
done
for spelling in false 0 no n off FaLsE OFF; do
  h="$tmp/auto-$spelling"; log="$tmp/auto-$spelling.log"
  run_entry "$h" - "$VALID_JWT" "$log" 0 ALL_OPERATORS=on "AUTO_REGISTER=$spelling"; rc=$?
  t "AUTO_REGISTER=$spelling omits auto-registration" sh -c '[ "$1" -eq 0 ] && grep -Eq "^argv: provide --all-operators$" "$2"' _ "$rc" "$log"
done
for spelling in true 1 yes y on TrUe ON; do
  h="$tmp/allow-$spelling"; log="$tmp/allow-$spelling.log"
  run_entry "$h" - "$VALID_JWT" "$log" 0 URNETWORK_AUTH_CODE="$FAKE_CODE" "ALLOW_CLIENT_REGISTRATION=$spelling"; rc=$?
  t "ALLOW_CLIENT_REGISTRATION=$spelling reaches provide" sh -c '[ "$1" -eq 0 ] && grep -Eq "^argv: provide --allow-client-registration$" "$2"' _ "$rc" "$log"
done
for spelling in false 0 no n off FaLsE OFF auto AuTo; do
  h="$tmp/allow-$spelling"; log="$tmp/allow-$spelling.log"
  run_entry "$h" - "$VALID_JWT" "$log" 0 URNETWORK_AUTH_CODE="$FAKE_CODE" "ALLOW_CLIENT_REGISTRATION=$spelling"; rc=$?
  t "ALLOW_CLIENT_REGISTRATION=$spelling omits registration flag" sh -c '[ "$1" -eq 0 ] && grep -Eq "^argv: provide$" "$2"' _ "$rc" "$log"
done
for var in ALL_OPERATORS AUTO_REGISTER ALLOW_CLIENT_REGISTRATION; do
  h="$tmp/invalid-$var"; log="$tmp/invalid-$var.log"
  run_entry "$h" - "$VALID_JWT" "$log" 0 "$var=maybe"; rc=$?
  t "$var=maybe is rejected before auth and lists accepted values" sh -c '[ "$1" -ne 0 ] && grep -Fq "$3 must be true/1/yes/y/on or false/0/no/n/off" "$2.out" && [ ! -s "$2" ]' _ "$rc" "$log" "$var"
done

echo "--- BUILD deprecation and conflict resolution (AUTH wins) ---"
h="$tmp/h17"
run_entry "$h" "-" "$VALID_JWT" "$tmp/l17" 0 BUILD=jwt AUTH=authcode AUTHCODE="$FAKE_CODE"
t "a consistent BUILD logs one deprecation warning and AUTH applies" sh -c "[ \$(grep -c 'BUILD is deprecated' '$tmp/l17.out') -eq 1 ] && grep -q \"ignored because AUTH='authcode'\" '$tmp/l17.out'"

h="$tmp/h24"; mkdir -p "$h/.urnetwork"
run_entry "$h" "-" "$VALID_JWT" "$tmp/l24" 0 BUILD=stable AUTH=authcode AUTHCODE="$FAKE_CODE"
t "a conflicting BUILD and AUTH log the conflict once and AUTH is used" sh -c "[ \$(grep -c 'BUILD=.stable. is deprecated' '$tmp/l24.out') -eq 1 ] && grep -q \"conflicts with AUTH='authcode'\" '$tmp/l24.out' && grep -q 'argv: auth .*$FAKE_CODE' '$tmp/l24' && grep -q 'argv: provide' '$tmp/l24'"

h="$tmp/h25"; mkdir -p "$h/.urnetwork"
run_entry "$h" "-" "$VALID_JWT" "$tmp/l25" 0 BUILD=nightly AUTHCODE="$FAKE_CODE"
t "BUILD=nightly has no miner equivalent: warned, ignored, AUTH inferred from the code" sh -c "grep -q 'no equivalent in the miner image' '$tmp/l25.out' && grep -q 'argv: auth .*$FAKE_CODE' '$tmp/l25'"

h="$tmp/h28"; mkdir -p "$h/.urnetwork"
run_entry "$h" "-" "$VALID_JWT" "$tmp/l28" 0 BUILD=stable USER_AUTH=fake-user PASSWORD="$FAKE_PW"
t "BUILD=stable alone maps to AUTH=userpass" sh -c "[ \$(grep -c 'BUILD=.stable. is deprecated; treating it as AUTH=userpass' '$tmp/l28.out') -eq 1 ] && grep -q 'argv: auth --user_auth=fake-user --password=$FAKE_PW -f' '$tmp/l28'"

h="$tmp/h29"; mkdir -p "$h/.urnetwork"
run_entry "$h" "-" "" "$tmp/l29" 0 BUILD=stable; rc=$?
t "BUILD=stable without credentials fails closed like AUTH=userpass" sh -c "grep -q 'ERROR: AUTH=userpass requires USER_AUTH and PASSWORD' '$tmp/l29.out' && [ $rc -eq 1 ]"

h="$tmp/h30"; mkdir -p "$h/.urnetwork"
run_entry "$h" "-" "$VALID_JWT" "$tmp/l30" 0 BUILD=JWT AUTHCODE="$FAKE_CODE"
t "BUILD=JWT alone (case-insensitive) maps to AUTH=authcode" sh -c "[ \$(grep -c 'treating it as AUTH=authcode' '$tmp/l30.out') -eq 1 ] && grep -q 'argv: auth .*$FAKE_CODE' '$tmp/l30'"

h="$tmp/h26"; mkdir -p "$h/.urnetwork"
run_entry "$h" "-" "$VALID_JWT" "$tmp/l26" 0 AUTH=UserPass USER_AUTH=fake-user PASSWORD="$FAKE_PW"
t "AUTH is matched case-insensitively" sh -c "grep -q 'argv: auth --user_auth=fake-user --password=$FAKE_PW -f' '$tmp/l26'"

h="$tmp/h27"; mkdir -p "$h/.urnetwork"
run_entry "$h" "-" "$VALID_JWT" "$tmp/l27" 0 AUTH=authcode URNETWORK_AUTH_CODE="$FAKE_CODE"
t "URNETWORK_AUTH_CODE works without AUTHCODE" sh -c "grep -q 'argv: auth .*$FAKE_CODE' '$tmp/l27'"


echo "--- state directory override ---"
h="$tmp/state-home"
run_entry "$h" "custom state/jwt" "$VALID_JWT" "$tmp/state-auth" 0 \
  AUTH=authcode AUTHCODE="$FAKE_CODE" URNETWORK_STATE_DIR="$h/custom state"; rc=$?
t "missing override is created and exported to the stub binary" sh -c '[ "$1" -eq 0 ] && [ -s "$2/jwt" ] && grep -Fq -- "State directory: $2" "$3" && ! grep -Fq "JWT file not written" "$3"' _ "$rc" "$h/custom state" "$tmp/state-auth.out"
run_entry "$h" "custom state/jwt" "$VALID_JWT" "$tmp/state-reuse" 0 \
  AUTH=authcode URNETWORK_STATE_DIR="$h/custom state"; rc=$?
t "stored override session is reused without auth" sh -c '[ "$1" -eq 0 ] && ! grep -Fq "argv: auth" "$2" && grep -Fq "Existing session found" "$3"' _ "$rc" "$tmp/state-reuse" "$tmp/state-reuse.out"
h="$tmp/default-state-home"
run_entry "$h" "-" "$VALID_JWT" "$tmp/state-default" 0 AUTH=authcode AUTHCODE="$FAKE_CODE"; rc=$?
t "unset override exports the default state dir" sh -c '[ "$1" -eq 0 ] && [ -s "$2/.urnetwork/jwt" ] && grep -Fq -- "State directory: $2/.urnetwork" "$3"' _ "$rc" "$h" "$tmp/state-default.out"
printf 'not a directory\n' > "$tmp/state-blocker"
run_entry "$tmp/state-fail-home" "-" "$VALID_JWT" "$tmp/state-fail" 0 \
  AUTH=authcode AUTHCODE="$FAKE_CODE" URNETWORK_STATE_DIR="$tmp/state-blocker/child"; rc=$?
t "creation failure names the override and mkdir reason" sh -c '[ "$1" -ne 0 ] && grep -Fq -- "$2" "$3" && grep -Eq "mkdir:|Not a directory" "$3" && ! [ -e "$4" ]' _ "$rc" "$tmp/state-blocker/child" "$tmp/state-fail.out" "$tmp/state-fail"

echo "--- volume warning ---"
h="$tmp/h18"
run_entry "$h" "-" "$VALID_JWT" "$tmp/l18" 0 AUTH=authcode AUTHCODE="$FAKE_CODE"
t "an unmounted empty state dir logs the new-identity warning" grep -q "WARNING: Without a persistent volume mounted" "$tmp/l18.out"

echo "--- provider_env.sh (the v33 operator mapping port) ---"
PE="$REPO/docker/miner/provider_env.sh"
pe() { # pe <home> [KEY=VALUE...] -> the helper's flags or errors
  local home="$1"
  shift
  env -i PATH="$PATH" HOME="$home" "$@" sh -c '. "$1"; provider_env_flags "$2"' _ "$PE" "$home/.urnetwork" 2>&1
}

h="$tmp/pe1"
out="$(pe "$h")"
t "no variables set emits nothing" [ -z "$out" ]

out="$(pe "$h" ALL_OPERATORS=Y)"
t "ALL_OPERATORS=Y emits --all-operators" [ "$out" = "--all-operators" ]

out="$(pe "$h" ALLOW_CLIENT_REGISTRATION=Y)"
t "ALLOW_CLIENT_REGISTRATION=Y emits --allow-client-registration" [ "$out" = "--allow-client-registration" ]

out="$(pe "$h" ALL_OPERATORS=Y ALLOW_CLIENT_REGISTRATION=auto)"
t "auto never adds the flag (kept miner behavior)" [ "$out" = "--all-operators" ]

out="$(pe "$h" HOTKEY_SEED_FILE="$tmp/seed.bin")"
t "a seed without ALL_OPERATORS is left to the auth path" [ -z "$out" ]

out="$(pe "$h" ALL_OPERATORS=Y AUTO_REGISTER=Y HOTKEY_SEED_FILE="$tmp/seed.bin" \
  MAX_MEMORY=2gib ALLOW_CLIENT_REGISTRATION=Y PROVIDER_ARGS='--skip-audit --dry-run')"
expected="$(printf '%s\n' --all-operators --auto-register "--hotkey_seed_file=$tmp/seed.bin" --max-memory=2gib --allow-client-registration --skip-audit --dry-run)"
t "the v33 operator set maps onto the miner's provide flags" [ "$out" = "$expected" ]

out="$(pe "$h" ALL_OPERATORS=maybe)"; rc=$?
printf '%s' "$out" > "$tmp/pe-bool.out"
t "an invalid ALL_OPERATORS value is refused" sh -c "grep -q 'ALL_OPERATORS must be true/1/yes/y/on or false/0/no/n/off' '$tmp/pe-bool.out' && [ $rc -ne 0 ]"

out="$(pe "$h" MAX_MEMORY='2 gib')"; rc=$?
printf '%s' "$out" > "$tmp/pe-max.out"
t "whitespace in MAX_MEMORY is refused" sh -c "grep -q 'MAX_MEMORY must not contain whitespace' '$tmp/pe-max.out' && [ $rc -ne 0 ]"

out="$(pe "$h" HOTKEY_SEED_FILE='/tmp/a b')"; rc=$?
printf '%s' "$out" > "$tmp/pe-seed.out"
t "whitespace in HOTKEY_SEED_FILE is refused" sh -c "grep -q 'HOTKEY_SEED_FILE must not contain whitespace' '$tmp/pe-seed.out' && [ $rc -ne 0 ]"

out="$(pe "$h" ALLOW_CLIENT_REGISTRATION=maybe)"; rc=$?
printf '%s' "$out" > "$tmp/pe-allow.out"
t "the helper rejects an unknown ALLOW_CLIENT_REGISTRATION" sh -c "grep -q 'ALLOW_CLIENT_REGISTRATION must be true/1/yes/y/on or false/0/no/n/off' '$tmp/pe-allow.out' && [ $rc -ne 0 ]"

out="$(pe "$h" PROVIDER_ARGS='--flag=*')"
t "PROVIDER_ARGS is split on whitespace and not globbed" [ "$out" = "--flag=*" ]

echo "--- urnet-tools: update wrapper, dispatcher and symlink contract ---"
# Stage the wrapper and its digest helper as the image has them.
cp "$REPO"/docker/miner/urnet-tools.sh "$REPO"/docker/scripts/update_verify.sh "$APP/"
chmod +x "$APP"/urnet-tools.sh "$APP"/update_verify.sh
UTS="$APP/urnet-tools.sh"

out="$("$UTS" 2>&1)"; rc=$?
printf '%s' "$out" > "$tmp/ut-usage.out"
t "the wrapper prints usage without a command" sh -c "grep -q 'Usage: urnet-tools <command> \[args\]' '$tmp/ut-usage.out' && [ $rc -ne 0 ]"

out="$(PELICAN=yes "$UTS" update 2>&1)"; rc=$?
printf '%s' "$out" > "$tmp/ut-pelican.out"
t "Pelican mode refuses runtime updates" sh -c "grep -q 'runtime updates are disabled under Pelican' '$tmp/ut-pelican.out' && [ $rc -ne 0 ]"

out="$(HOME="$tmp" "$UTS" set log-level quiet 2>&1)"; rc=$?
printf '%s' "$out" > "$tmp/ut-set.out"
t "wrapper set refuses instead of writing a no-op file" sh -c "grep -q 'Go client' '$tmp/ut-set.out' && [ $rc -ne 0 ]"

out="$("$UTS" proxy health 2>&1)"; rc=$?
printf '%s' "$out" > "$tmp/ut-proxy.out"
if [ -x /usr/local/bin/proxy-health ]; then
  # Inside the built image the helper exists on PATH: the wrapper must run it.
  t "proxy health runs the installed helper" sh -c "[ $rc -eq 0 ] && ! grep -q 'proxy-health not found' '$tmp/ut-proxy.out'"
else
  t "proxy health names the missing helper instead of failing silently" sh -c "grep -q 'proxy-health not found' '$tmp/ut-proxy.out' && [ $rc -ne 0 ]"
fi

# Program classifier / install guard, exercised through the source-only seam
# with stubbed binaries (no network, no container).
cat > "$tmp/ut-miner-stub" <<'B'
#!/bin/sh
echo "provider provide --all-operators"
B
cat > "$tmp/ut-relay-stub" <<'B'
#!/bin/sh
echo "provider sn-status"
B
printf 'no marker here\n' > "$tmp/ut-none-stub"
chmod +x "$tmp/ut-miner-stub" "$tmp/ut-relay-stub"
cp "$tmp/ut-miner-stub" "$tmp/ut-miner-stub2"

# A matching command line alone cannot prove the staged file is running.
t "running provider must match the installed inode" bash -c '
    URNET_TOOLS_SOURCE_ONLY=1 . "$1"
    provider_pattern=fixture
    pgrep() { echo "$$"; }
    provider_bin=/proc/$$/exe
    running_installed_provider || exit 1
    provider_bin=$2
    ! running_installed_provider
' _ "$UTS" "$tmp/ut-miner-stub"
t "the classifier reads a miner binary" bash -c 'URNET_TOOLS_SOURCE_ONLY=1 . "$1" && [ "$(upd_binary_class "$2")" = miner ]' _ "$REPO/docker/miner/urnet-tools.sh" "$tmp/ut-miner-stub"
t "the classifier reads a relay binary" bash -c 'URNET_TOOLS_SOURCE_ONLY=1 . "$1" && [ "$(upd_binary_class "$2")" = relay ]' _ "$REPO/docker/miner/urnet-tools.sh" "$tmp/ut-relay-stub"
t "the classifier reports unknown for an unmarked file" bash -c 'URNET_TOOLS_SOURCE_ONLY=1 . "$1" && [ "$(upd_binary_class "$2")" = unknown ]' _ "$REPO/docker/miner/urnet-tools.sh" "$tmp/ut-none-stub"
t "the install guard refuses a relay candidate for a miner binary" bash -c 'URNET_TOOLS_SOURCE_ONLY=1 . "$1" && ! upd_install_compatible "$2" "$3"' _ "$REPO/docker/miner/urnet-tools.sh" "$tmp/ut-relay-stub" "$tmp/ut-miner-stub"
t "the install guard accepts a matching miner candidate" bash -c 'URNET_TOOLS_SOURCE_ONLY=1 . "$1" && upd_install_compatible "$2" "$3"' _ "$REPO/docker/miner/urnet-tools.sh" "$tmp/ut-miner-stub2" "$tmp/ut-miner-stub"
t "the install guard refuses an unclassifiable candidate" bash -c 'URNET_TOOLS_SOURCE_ONLY=1 . "$1" && ! upd_install_compatible "$2" "$3"' _ "$REPO/docker/miner/urnet-tools.sh" "$tmp/ut-none-stub" "$tmp/ut-miner-stub"

# The dispatcher keeps the Go client for everything except the update path
# (routed to the shell wrapper) and host-only commands (refused in Docker).
dispatch="$REPO/docker/miner/urnet-tools-dispatch.sh"
t "the dispatcher is executable" test -x "$dispatch"
t "the dispatcher has LF line endings" bash -c '! LC_ALL=C grep -q "$(printf "\r")" "$1"' _ "$dispatch"

cat > "$tmp/dd-wrapper" <<'B'
#!/bin/sh
printf 'wrapper\n'
for a in "$@"; do printf '<%s>\n' "$a"; done
exit "${STUB_EXIT:-0}"
B
cat > "$tmp/dd-go" <<'B'
#!/bin/sh
printf 'go\n'
for a in "$@"; do printf '<%s>\n' "$a"; done
exit "${STUB_EXIT:-0}"
B
chmod +x "$tmp/dd-wrapper" "$tmp/dd-go"

run_dispatch() {
  env URNET_TOOLS_WRAPPER="$tmp/dd-wrapper" URNET_TOOLS_GO_BINARY="$tmp/dd-go" "$dispatch" "$@"
}

out="$(run_dispatch update --tag v1)"
t "the dispatcher routes update to the shell wrapper" [ "$out" = "$(printf 'wrapper\n<update>\n<--tag>\n<v1>')" ]
out="$(run_dispatch idle-update --threshold 1)"
t "the dispatcher routes idle-update to the shell wrapper" [ "$out" = "$(printf 'wrapper\n<idle-update>\n<--threshold>\n<1>')" ]
out="$(run_dispatch status --json)"
t "every other command keeps the Go client" [ "$out" = "$(printf 'go\n<status>\n<--json>')" ]
out="$(run_dispatch set log-level quiet)"
t "set routes to Go with container force" [ "$out" = "$(printf 'go\n<set>\n<log-level>\n<quiet>\n<-f>')" ]
out="$(run_dispatch unset log-level)"
t "unset routes to Go with container force" [ "$out" = "$(printf 'go\n<unset>\n<log-level>\n<-f>')" ]
out="$(run_dispatch rename host1)"
t "rename routes to Go with container force" [ "$out" = "$(printf 'go\n<rename>\n<host1>\n<-f>')" ]
out="$(run_dispatch fast-auth on)"
t "fast-auth routes to Go with container force" [ "$out" = "$(printf 'go\n<fast-auth>\n<on>\n<-f>')" ]
out="$(run_dispatch get log-level)"
t "get routes to Go without force" [ "$out" = "$(printf 'go\n<get>\n<log-level>')" ]
out="$(run_dispatch proxy doctor --json)"
t "proxy doctor routes to Go" [ "$out" = "$(printf 'go\n<proxy>\n<doctor>\n<--json>')" ]
out="$(run_dispatch)"
t "a bare dispatcher call runs the Go client" [ "$out" = "go" ]

# The wrapper reads its first argument as the operation (/app/urnet-tools.sh:
# operation="${1:-}"), so a leading flag must not reach it first. The
# dispatcher gives the operation first, and moves a flag that operation parses
# after it, splitting --flag=value into the two words the wrapper reads. A
# leading flag the operation cannot take is refused in one line, exit 2, rather
# than being dropped or reported as an operation.
out="$(run_dispatch --tag v1 update)"
t "a leading --tag reaches update after the operation" [ "$out" = "$(printf 'wrapper\n<update>\n<--tag>\n<v1>')" ]
out="$(run_dispatch --tag=v1 update)"
t "a leading --tag=value reaches update as two words" [ "$out" = "$(printf 'wrapper\n<update>\n<--tag>\n<v1>')" ]
out="$(run_dispatch --tag "a b" update)"
t "a leading flag value keeps its spaces" [ "$out" = "$(printf 'wrapper\n<update>\n<--tag>\n<a b>')" ]
out="$(run_dispatch --threshold 0 --window 0 idle-update)"
t "leading idle-update flags reach it after the operation" [ "$out" = "$(printf 'wrapper\n<idle-update>\n<--threshold>\n<0>\n<--window>\n<0>')" ]
out="$(run_dispatch --window=0 idle-update)"
t "a leading --window=value reaches idle-update as two words" [ "$out" = "$(printf 'wrapper\n<idle-update>\n<--window>\n<0>')" ]

# refuses <expected fragment> <args...>: one line on stderr naming the flag,
# exit 2, nothing on stdout, and neither side is run.
: > "$tmp/refuse.log"
refuses() {
  local want="$1"; shift
  local rc=0 out_file="$tmp/refuse.out" err_file="$tmp/refuse.err" lines err
  run_dispatch "$@" >"$out_file" 2>"$err_file" || rc=$?
  if [ "$rc" -ne 2 ] || [ -s "$out_file" ]; then
    printf '  %s: rc=%s want 2, stdout=[%s]\n' "$*" "$rc" "$(cat "$out_file")" >> "$tmp/refuse.log"
    return 1
  fi
  if [ ! -s "$err_file" ]; then
    printf '  %s: stderr is empty, want 1 line\n' "$*" >> "$tmp/refuse.log"
    return 1
  fi
  lines="$(wc -l < "$err_file" | tr -d ' ')"
  if [ "$lines" -ne 1 ]; then
    printf '  %s: %s lines on stderr, want 1: [%s]\n' "$*" "$lines" "$(cat "$err_file")" >> "$tmp/refuse.log"
    return 1
  fi
  err="$(cat "$err_file")"
  case "$err" in
    *"$want"*) return 0 ;;
  esac
  printf '  %s: message lacks [%s]: [%s]\n' "$*" "$want" "$err" >> "$tmp/refuse.log"
  return 1
}

t "repeated --tag across update is refused" refuses "--tag is repeated" --tag v2 update --tag v1
t "repeated --window across idle-update is refused" refuses "--window is repeated" --threshold 10 --window 20 idle-update --window 60
t "repeated trailing --tag after update is refused" refuses "--tag is repeated" update --tag v1 --tag v2

# A boolean flag the operation does not parse, a flag that names a host
# provider, a Go view option, a repeated or empty value option, and an unknown
# flag are each refused.
t "a leading -f before update is refused" refuses "-f is not an option of 'update'" -f update
t "a leading --force before update is refused" refuses "--force is not an option of 'update'" --force update
t "a leading --force=false before update is refused" refuses "--force is not an option of 'update'" --force=false update
t "a leading -f=false before update is refused" refuses "-f is not an option of 'update'" -f=false update
t "a leading --force= before update is refused" refuses "--force is not an option of 'update'" --force= update
t "a leading -f= before update is refused" refuses "-f is not an option of 'update'" -f= update
t "a leading --force=true before update is refused" refuses "--force is not an option of 'update'" --force=true update
t "a leading --force= before idle-update is refused" refuses "--force is not an option of 'idle-update'" --force= idle-update
t "a leading -f= before idle-update is refused" refuses "-f is not an option of 'idle-update'" -f= idle-update
t "a leading -n before idle-update is refused" refuses "-n is not an option of 'idle-update'" -n idle-update
t "a leading --dry-run before idle-update is refused" refuses "--dry-run is not an option of 'idle-update'" --dry-run idle-update
t "a leading --tag before idle-update is refused" refuses "--tag is not an option of 'idle-update'" --tag v1 idle-update
t "a leading --tag= before update reports missing value" refuses "--tag requires a value" --tag= update
t "a leading --threshold before update is refused" refuses "--threshold is not an option of 'update'" --threshold 0 update
t "a leading --threshold= before idle-update reports missing value" refuses "--threshold requires a value" --threshold= idle-update
t "a leading --window= before idle-update reports missing value" refuses "--window requires a value" --window= idle-update
t "repeated leading --tag before update is refused" refuses "--tag is repeated" --tag first --tag second update
t "repeated leading --threshold before idle-update is refused" refuses "--threshold is repeated" --threshold 1 --threshold 2 idle-update
t "repeated leading --window before idle-update is refused" refuses "--window is repeated" --window 10 --window 20 idle-update
t "a leading --unit before update is refused" refuses "--unit selects a provider on the host" --unit urnet update
t "a leading --unit=value before idle-update is refused" refuses "--unit selects a provider on the host" --unit=x idle-update
t "a leading --user=value before update is refused" refuses "--user selects a provider on the host" --user=urnet update
t "a leading --network value before idle-update is refused" refuses "--network selects a provider on the host" --network main idle-update
t "a leading --state-dir value before update is refused" refuses "--state-dir selects a provider on the host" --state-dir /tmp/s update
t "a leading --state-dir=value before idle-update is refused" refuses "--state-dir selects a provider on the host" --state-dir=x idle-update
t "a leading --pid value before update is refused" refuses "--pid selects a provider on the host" --pid 123 update
t "a leading --pid=value before idle-update is refused" refuses "--pid selects a provider on the host" --pid=123 idle-update
t "a leading --theme value before update is refused" refuses "--theme is not an option of 'update'" --theme neon update
t "a leading --interval value before update is refused as a view option" refuses "--interval refreshes the Go top view" --interval 5s update
t "a trailing --unit value after update is refused" refuses "--unit selects a provider on the host" update --unit mynet
t "a trailing --unit=value after update is refused" refuses "--unit selects a provider on the host" update --unit=mynet
t "a trailing --state-dir value after update --tag is refused" refuses "--state-dir selects a provider on the host" update --tag v1 --state-dir /tmp
t "a trailing --state-dir refusal names the command alone" refuses "urnet-tools update' without it" update --tag v1 --state-dir /tmp
t "a trailing --user value after idle-update is refused" refuses "--user selects a provider on the host" idle-update --user urnet
t "a trailing --pid value after update is refused" refuses "--pid selects a provider on the host" update --pid 123
t "a trailing --pid=value after idle-update is refused" refuses "--pid selects a provider on the host" idle-update --pid=123
t "a trailing --interval value after update is refused as a view option" refuses "--interval refreshes the Go top view" update --interval 5s
t "a trailing --interval=value after update is refused as a view option" refuses "--interval refreshes the Go top view" update --interval=5s
t "a trailing --interval refusal names the command alone" refuses "urnet-tools update' without it" update --interval 5s
t "a trailing --interval value after idle-update is refused as a view option" refuses "--interval refreshes the Go top view" idle-update --interval 5s
t "an unknown leading flag before update is refused" refuses "--bogus is not an option of 'update'" --bogus update
rc=0
out="$(run_dispatch -f update 2>/dev/null)" || rc=$?
t "a refused leading flag never runs either side" sh -c '[ "$1" -eq 2 ] && [ -z "$2" ]' _ "$rc" "$out"
t "a refused leading flag reports the first bad flag only" refuses "--unit selects a provider on the host" --unit u -f --state-dir=x update

# A Go-bound command keeps its arguments in the original order: the client
# accepts its global flags before the command word.
out="$(run_dispatch --unit x status)"
t "a leading selector before a Go command keeps its order" [ "$out" = "$(printf 'go\n<--unit>\n<x>\n<status>')" ]
out="$(run_dispatch --user=urnet --dry-run top)"
t "a leading selector and boolean before a Go command keep their order" [ "$out" = "$(printf 'go\n<--user=urnet>\n<--dry-run>\n<top>')" ]
out="$(run_dispatch --pid 123 top)"
t "a leading --pid value before top keeps top the command" [ "$out" = "$(printf 'go\n<--pid>\n<123>\n<top>')" ]
out="$(run_dispatch --interval 500ms top)"
t "a leading --interval value before top keeps top the command" [ "$out" = "$(printf 'go\n<--interval>\n<500ms>\n<top>')" ]
out="$(run_dispatch --theme neon top)"
t "a leading --theme value before top keeps top the command" [ "$out" = "$(printf 'go\n<--theme>\n<neon>\n<top>')" ]
out="$(run_dispatch --state-dir /tmp/s proxy summary)"
t "a leading selector before a Go proxy command moves after its subcommand" [ "$out" = "$(printf 'go\n<proxy>\n<summary>\n<--state-dir>\n</tmp/s>')" ]
out="$(run_dispatch --unit c proxy audit status)"
t "a leading --unit before proxy audit moves after the subcommand" [ "$out" = "$(printf 'go\n<proxy>\n<audit>\n<--unit>\n<c>\n<status>')" ]
out="$(run_dispatch --unit stale proxy audit status --unit current)"
t "a leading --unit before proxy audit keeps trailing --unit last" [ "$out" = "$(printf 'go\n<proxy>\n<audit>\n<--unit>\n<stale>\n<status>\n<--unit>\n<current>')" ]
out="$(run_dispatch --no-logo --unit c proxy audit status)"
t "a leading --no-logo with selector before proxy audit normalizes after the subcommand" [ "$out" = "$(printf 'go\n<proxy>\n<audit>\n<--no-logo>\n<--unit>\n<c>\n<status>')" ]
out="$(run_dispatch --unit stale proxy paste --file=x --unit current)"
t "a leading --unit before proxy paste keeps trailing --unit last" [ "$out" = "$(printf 'go\n<proxy>\n<paste>\n<--unit>\n<stale>\n<--file=x>\n<--unit>\n<current>')" ]

# The real wrapper, not a stub: it reads its first argument as the operation,
# so these prove the operation really runs. Both stop before any network or
# process work: update under Pelican, idle-update with a zero window.
rd() {
  env URNET_TOOLS_WRAPPER="$UTS" URNET_TOOLS_GO_BINARY="$tmp/dd-go" "$dispatch" "$@"
}
out="$(PELICAN=yes rd --tag v9 update 2>&1)"; rc=$?
t "the real wrapper runs update when a flag leads" sh -c '[ "$1" -eq 1 ] && printf "%s" "$2" | grep -q "runtime updates are disabled under Pelican"' _ "$rc" "$out"
out="$(PELICAN=yes rd --tag=v9 update 2>&1)"; rc=$?
t "the real wrapper runs update when --tag=value leads" sh -c '[ "$1" -eq 1 ] && printf "%s" "$2" | grep -q "runtime updates are disabled under Pelican"' _ "$rc" "$out"
out="$(PELICAN=yes rd --tag v9 update 2>&1)"
t "the wrapper is never told the moved flag is the operation" sh -c '! printf "%s" "$1" | grep -q "Operation"' _ "$out"
out="$(PELICAN=yes timeout 20 env URNET_TOOLS_WRAPPER="$UTS" URNET_TOOLS_GO_BINARY="$tmp/dd-go" "$dispatch" --threshold 0 --window 0 idle-update 2>&1)"; rc=$?
t "the real wrapper runs idle-update with its leading values" sh -c '[ "$1" -eq 1 ] && printf "%s" "$2" | grep -q "Idle threshold met" && printf "%s" "$2" | grep -q "runtime updates are disabled under Pelican"' _ "$rc" "$out"
out="$(PELICAN=yes rd -f update 2>&1)"
t "the real wrapper never receives a refused flag" sh -c '! printf "%s" "$1" | grep -qE "Pelican|Operation"' _ "$out"
rc=0
out="$(PELICAN=yes rd --force= update 2>&1)" || rc=$?
t "the real wrapper never receives an empty force value" sh -c '[ "$1" -eq 2 ] && printf "%s" "$2" | grep -q -- "--force is not an option of '\''update'\''" && ! printf "%s" "$2" | grep -qE "Pelican|Operation"' _ "$rc" "$out"
rc=0
out="$(PELICAN=yes rd update --unit mynet 2>&1)" || rc=$?
t "trailing --unit is refused before reaching the real wrapper" sh -c '[ "$1" -eq 2 ] && printf "%s" "$2" | grep -q -- "--unit selects a provider on the host" && ! printf "%s" "$2" | grep -qE "Pelican|Operation"' _ "$rc" "$out"
rc=0
out="$(PELICAN=yes rd update --pid 123 2>&1)" || rc=$?
t "trailing --pid is refused before reaching the real wrapper" sh -c '[ "$1" -eq 2 ] && printf "%s" "$2" | grep -q -- "--pid selects a provider on the host" && ! printf "%s" "$2" | grep -qE "Pelican|Operation"' _ "$rc" "$out"
rc=0
out="$(PELICAN=yes rd update --interval 5s 2>&1)" || rc=$?
t "trailing --interval is refused before reaching the real wrapper" sh -c '[ "$1" -eq 2 ] && printf "%s" "$2" | grep -q -- "--interval refreshes the Go top view" && ! printf "%s" "$2" | grep -qE "Pelican|Operation"' _ "$rc" "$out"

# Host-only commands and their Cobra aliases are refused in the container with
# one line naming urnet-docker.
for cmd in uninstall reinstall self-update selfupdate auto-update autoupdate auto-start autostart install-service self-heal selfheal do-restart __do-restart; do
  rc=0
  out="$(run_dispatch "$cmd" 2>&1)" || rc=$?
  lines="$(printf '%s\n' "$out" | wc -l | tr -d ' ')"
  t "the dispatcher refuses host-only command $cmd" sh -c '[ "$1" -ne 0 ] && [ "$2" -eq 1 ] && printf "%s" "$3" | grep -q "urnet-docker"' _ "$rc" "$lines" "$out"
done
# Verify the same host-only refusals with the real wrapper wired in, ensuring
# neither the real wrapper nor the Go client runs.
for cmd in reinstall "uninstall -f" self-update; do
  rc=0
  # shellcheck disable=SC2086
  out="$(rd $cmd 2>&1)" || rc=$?
  lines="$(printf '%s\n' "$out" | wc -l | tr -d ' ')"
  t "host-only command ($cmd) is refused with the real wrapper wired" sh -c '[ "$1" -eq 1 ] && [ "$2" -eq 1 ] && printf "%s" "$3" | grep -q "urnet-docker" && ! printf "%s\n" "$3" | grep -qx "go"' _ "$rc" "$lines" "$out"
done
rc=0
out="$(run_dispatch -f uninstall 2>&1)" || rc=$?
t "the dispatcher refuses -f uninstall" sh -c '[ "$1" -ne 0 ] && printf "%s" "$2" | grep -q "urnet-docker"' _ "$rc" "$out"
rc=0
out="$(run_dispatch --state-dir=x reinstall 2>&1)" || rc=$?
t "the dispatcher refuses --state-dir=x reinstall" sh -c '[ "$1" -ne 0 ] && printf "%s" "$2" | grep -q "urnet-docker"' _ "$rc" "$out"
rc=0
out="$(run_dispatch --state-dir -h uninstall 2>&1)" || rc=$?
t "the dispatcher refuses --state-dir -h uninstall (-h is flag value)" sh -c '[ "$1" -ne 0 ] && printf "%s" "$2" | grep -q "urnet-docker"' _ "$rc" "$out"

# Near-miss command names are neither routed to the wrapper nor refused.
for cmd in updates uninstaller reinstaller; do
  out="$(run_dispatch "$cmd")"
  t "the dispatcher passes near-miss $cmd to Go" [ "$out" = "$(printf 'go\n<%s>' "$cmd")" ]
done

# Root help answers from the container menu; idle-update --help prints the
# container's seconds-based options; per-command help routes to Go.
out="$(run_dispatch help)"
t "bare help prints the container menu" sh -c 'case "$1" in "urnet-tools in this container"*) exit 0 ;; esac; exit 1' _ "$out"
t "container help does not call the Go client" sh -c 'case "$1" in go*) exit 1 ;; esac; exit 0' _ "$out"
t "container help advertises no command the container refuses" sh -c '! printf "%s\n" "$1" | grep -qE "reinstall|uninstall|self-update|auto-update|auto-start|install-service|self-heal|do-restart"' _ "$out"
t "container help lists show-ip, history and metrics" sh -c 'for c in show-ip history metrics; do printf "%s\n" "$1" | grep -q "^  $c" || exit 1; done' _ "$out"
t "container help lists proxy scan and doctor" sh -c 'printf "%s\n" "$1" | grep -q "proxy .*scan" && printf "%s\n" "$1" | grep -q "proxy .*doctor"' _ "$out"
t "a leading option before bare help is refused" refuses "--bogus is not an option of 'help'" --bogus help
out="$(run_dispatch --help)"
t "root --help prints the container menu" sh -c 'case "$1" in "urnet-tools in this container"*) exit 0 ;; esac; exit 1' _ "$out"
out="$(run_dispatch -h)"
t "root -h prints the container menu" sh -c 'case "$1" in "urnet-tools in this container"*) exit 0 ;; esac; exit 1' _ "$out"
want_idle_help="$(printf 'Usage: urnet-tools idle-update [--threshold BYTES_PER_SECOND] [--window SECONDS]\nDefaults: --threshold 5120, --window 300\nBoth options require non-negative integer values; --window is seconds.')"
out="$(run_dispatch idle-update --help)"
t "idle-update --help matches the container's seconds-based options" [ "$out" = "$want_idle_help" ]
out="$(run_dispatch idle-update -h)"
t "idle-update -h matches the container's seconds-based options" [ "$out" = "$want_idle_help" ]
out="$(run_dispatch --tag help update)"
t "help as option value keeps update on wrapper" [ "$out" = "$(printf 'wrapper\n<update>\n<--tag>\n<help>')" ]
out="$(run_dispatch help top)"
t "the dispatcher routes help top to Go" [ "$out" = "$(printf 'go\n<help>\n<top>')" ]
out="$(run_dispatch help uninstall)"
t "the dispatcher routes help uninstall to Go" [ "$out" = "$(printf 'go\n<help>\n<uninstall>')" ]
out="$(run_dispatch help update)"
t "the dispatcher routes help update to Go" [ "$out" = "$(printf 'go\n<help>\n<update>')" ]
out="$(run_dispatch uninstall --help)"
t "the dispatcher routes uninstall --help to Go" [ "$out" = "$(printf 'go\n<uninstall>\n<--help>')" ]
out="$(run_dispatch uninstall -h)"
t "the dispatcher routes uninstall -h to Go" [ "$out" = "$(printf 'go\n<uninstall>\n<-h>')" ]
out="$(run_dispatch update --help)"
t "the dispatcher routes update --help to Go" [ "$out" = "$(printf 'go\n<update>\n<--help>')" ]
out="$(run_dispatch top --help)"
t "the dispatcher routes top --help to Go" [ "$out" = "$(printf 'go\n<top>\n<--help>')" ]
out="$(run_dispatch -f reinstall --help)"
t "the dispatcher routes -f reinstall --help to Go" [ "$out" = "$(printf 'go\n<-f>\n<reinstall>\n<--help>')" ]

# Argument preservation (spaces, empty strings, glob chars) on both targets.
out="$(run_dispatch update "my tag" "" "*")"
t "the dispatcher preserves spaces, empty strings and globs to wrapper" [ "$out" = "$(printf 'wrapper\n<update>\n<my tag>\n<>\n<*>')" ]
out="$(run_dispatch status "my node" "" "*")"
t "the dispatcher preserves spaces, empty strings and globs to Go" [ "$out" = "$(printf 'go\n<status>\n<my node>\n<>\n<*>')" ]

# Exit-code propagation on both targets.
rc=0
STUB_EXIT=7 run_dispatch update >/dev/null 2>&1 || rc=$?
t "the dispatcher propagates wrapper exit code" [ "$rc" -eq 7 ]
rc=0
STUB_EXIT=9 run_dispatch status >/dev/null 2>&1 || rc=$?
t "the dispatcher propagates Go exit code" [ "$rc" -eq 9 ]

echo "--- Dockerfile ships the image contract ---"
t "the wrapper is copied to /app/urnet-tools.sh" grep -q 'COPY docker/miner/urnet-tools.sh /app/urnet-tools.sh' "$REPO/Dockerfile"
t "the dispatcher is installed as /usr/local/bin/urnet-tools" grep -q 'COPY docker/miner/urnet-tools-dispatch.sh /usr/local/bin/urnet-tools' "$REPO/Dockerfile"
t "the Go client is kept as urnet-tools-go" grep -q 'urnet_tools_bin /usr/local/bin/urnet-tools-go' "$REPO/Dockerfile"
t "proxy-health is symlinked onto PATH" grep -q 'ln -sf /app/proxy-health.sh /usr/local/bin/proxy-health' "$REPO/Dockerfile"
t "proxy-traffic is symlinked onto PATH" grep -q 'ln -sf /app/proxy-traffic.sh /usr/local/bin/proxy-traffic' "$REPO/Dockerfile"
t "logs is symlinked onto PATH" grep -q 'ln -sf /app/logs.sh /usr/local/bin/logs' "$REPO/Dockerfile"
t "urnet-tools-sh points at the wrapper" grep -q 'ln -sf /app/urnet-tools.sh /usr/local/bin/urnet-tools-sh' "$REPO/Dockerfile"
t "update_verify.sh is symlinked onto PATH" grep -q 'ln -sf /app/update_verify.sh /usr/local/bin/update_verify.sh' "$REPO/Dockerfile"
t "jwt_verify.sh is symlinked onto PATH" grep -q 'ln -sf /app/jwt_verify.sh /usr/local/bin/jwt_verify.sh' "$REPO/Dockerfile"
t "CI runs test_miner_entrypoint.sh" grep -q './docker/miner/test_miner_entrypoint.sh' "$REPO/.github/workflows/build.yml"
# The suite runs on a bare ubuntu runner: use only tools an image is expected
# to carry. ripgrep is not one of them.
rg_invocation='(^|[^[:alnum:]_])rg[[:space:]]+[^[:space:]]'
t "this test needs no ripgrep" bash -c '! grep -Eq "$2" "$1"' _ "$0" "$rg_invocation"

echo "--- jwt helpers ---"
# shellcheck source=docker/miner/jwt_verify.sh
. "$REPO/docker/miner/jwt_verify.sh"
printf '%s\n' "$VALID_JWT" > "$tmp/v.jwt"
t "jwt_verify accepts a valid token" validate_jwt_file "$tmp/v.jwt"
printf '%s\n' "$EXPIRED_JWT" > "$tmp/e.jwt"
t "jwt_verify rejects an expired token" sh -c "! validate_jwt_file '$tmp/e.jwt'"
t "jwt_expired detects an expired token" jwt_expired "$tmp/e.jwt"
t "jwt_expired does not fire on a valid token" sh -c "! jwt_expired '$tmp/v.jwt'"
printf 'not-a-jwt\n' > "$tmp/n.jwt"
t "jwt_expired does not fire on an unparseable token" sh -c "! jwt_expired '$tmp/n.jwt'"
t "jwt_verify rejects an nbf in the future" sh -c "printf '%s\n' '$hdr.$(b64url "{\"exp\":$((now + 3600)),\"nbf\":$((now + 3600))}").sig' > '$tmp/nbf.jwt' && ! validate_jwt_file '$tmp/nbf.jwt'"

echo "--- jwt_verify.sh is shared with docker/scripts ---"
t "the two jwt_verify.sh copies are identical" cmp -s "$REPO/docker/scripts/jwt_verify.sh" "$REPO/docker/miner/jwt_verify.sh"
# shellcheck source=docker/scripts/jwt_verify.sh
. "$REPO/docker/scripts/jwt_verify.sh"
t "the shared helper accepts a valid token" validate_jwt_file "$tmp/v.jwt"
t "the shared helper rejects an expired token" sh -c "! validate_jwt_file '$tmp/e.jwt'"
t "the shared helper does not treat an unparseable token as expired" sh -c "! jwt_expired '$tmp/n.jwt'"

echo ""
if [ -s "$tmp/refuse.log" ]; then
  echo "refusal diagnostics:"
  cat "$tmp/refuse.log"
fi
echo "Results: $pass passed, $fail failed"
exit $((fail > 0))
