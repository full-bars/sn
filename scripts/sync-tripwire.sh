#!/usr/bin/env bash
# sync-tripwire.sh [repo-dir] [ref] [--base <base-ref>]
#
# Fails (exit 1) when <ref> carries changes ruled out for upstream syncs and
# runtime intake branches:
#   1. github.com/urnetwork/quic-go replaced with a local checkout path
#      (such as ../quic-go) or required at an unpinned v0.0.0 without a
#      commit-pinned module replacement.
#   2. Any of the four upstream sn commits that move the extender role out of
#      the direct slot into a proxy slot (f1f7ed05c6, e3cfcb0abb, 39aecf4f86,
#      8126b3cf4d), whether merged as an ancestor or cherry-picked with -x.
#
# Read-only. Uses only standard git and POSIX/GNU tools.

set -euo pipefail

usage() {
  cat <<'EOF' >&2
Usage: sync-tripwire.sh [repo-dir] [ref] [--base <base-ref>]
EOF
}

repo_dir="."
ref="HEAD"
base_ref=""

positional=()
while [ "$#" -gt 0 ]; do
  case "$1" in
    --base)
      if [ "$#" -lt 2 ]; then
        echo "TRIPWIRE: --base requires an argument" >&2
        exit 2
      fi
      base_ref="$2"
      shift 2
      ;;
    -h|--help)
      usage
      exit 0
      ;;
    --)
      shift
      while [ "$#" -gt 0 ]; do
        positional+=("$1")
        shift
      done
      ;;
    -*)
      echo "TRIPWIRE: unknown option: $1" >&2
      usage
      exit 2
      ;;
    *)
      positional+=("$1")
      shift
      ;;
  esac
done

if [ "${#positional[@]}" -ge 1 ]; then
  repo_dir="${positional[0]}"
fi
if [ "${#positional[@]}" -ge 2 ]; then
  ref="${positional[1]}"
fi
if [ "${#positional[@]}" -gt 2 ]; then
  echo "TRIPWIRE: too many arguments" >&2
  usage
  exit 2
fi

if ! git -C "$repo_dir" rev-parse --verify "${ref}^{commit}" >/dev/null 2>&1; then
  echo "TRIPWIRE: invalid ref '$ref' in '$repo_dir'" >&2
  exit 2
fi

bad=0
say() {
  echo "TRIPWIRE: $*"
  bad=1
}

gomod="$(git -C "$repo_dir" show "${ref}:go.mod" 2>/dev/null || true)"

if [ -n "$gomod" ]; then
  # Inspect replace directives targeting github.com/urnetwork/quic-go.
  has_pinned_module_replace=0
  while IFS= read -r line; do
    # Strip trailing comments and leading whitespace.
    clean="${line%%//*}"
    clean="$(printf '%s' "$clean" | sed -e 's/^[[:space:]]*//' -e 's/[[:space:]]*$//')"
    [ -n "$clean" ] || continue

    if printf '%s\n' "$clean" | grep -Eq '^(replace[[:space:]]+)?github\.com/urnetwork/quic-go([[:space:]]+[^[:space:]]+)?[[:space:]]+=>[[:space:]]+'; then
      rhs="$(printf '%s\n' "$clean" | sed -E 's/^.*=>[[:space:]]+//')"
      # Reject local path replaces (../quic-go, ./..., /...).
      if printf '%s\n' "$rhs" | grep -Eq '^(\.|/)'; then
        say "go.mod replaces github.com/urnetwork/quic-go with local path '$rhs' (forbidden)"
      # Reject unpinned v0.0.0 module replace.
      elif printf '%s\n' "$rhs" | grep -Eq '^github\.com/urnetwork/quic-go[[:space:]]+v0\.0\.0([[:space:]]|$)'; then
        say "go.mod replaces github.com/urnetwork/quic-go with unpinned v0.0.0"
      # Accept commit-pinned pseudo-version or semver module replace.
      elif printf '%s\n' "$rhs" | grep -Eq '^github\.com/urnetwork/quic-go[[:space:]]+v[0-9]+\.[0-9]+\.[0-9]+-[0-9]{14}-[0-9a-f]{12}([[:space:]]|$)' || \
           printf '%s\n' "$rhs" | grep -Eq '^github\.com/urnetwork/quic-go[[:space:]]+v[0-9]+\.[0-9]+\.[0-9]+([[:space:]]|$)'; then
        has_pinned_module_replace=1
      else
        say "go.mod replaces github.com/urnetwork/quic-go with unrecognized target '$rhs'"
      fi
    fi
  done <<< "$gomod"

  # Reject unpinned v0.0.0 requirement unless a commit-pinned module replace pins it.
  if printf '%s\n' "$gomod" | grep -Eq '^[[:space:]]*(require[[:space:]]+)?github\.com/urnetwork/quic-go[[:space:]]+v0\.0\.0([[:space:]]|$)'; then
    if [ "$has_pinned_module_replace" -ne 1 ]; then
      say "go.mod requires github.com/urnetwork/quic-go at unpinned v0.0.0 without a commit-pinned replace"
    fi
  fi
fi

# Check the four forbidden upstream sn commits that move the extender role into a proxy slot.
forbidden_commits=(
  "f1f7ed05c6"
  "e3cfcb0abb"
  "39aecf4f86"
  "8126b3cf4d"
)

commit_messages=""
if [ -n "$base_ref" ]; then
  if git -C "$repo_dir" rev-parse --verify "${base_ref}^{commit}" >/dev/null 2>&1; then
    commit_messages="$(git -C "$repo_dir" log --format='%B' "${base_ref}..${ref}" 2>/dev/null || true)"
  else
    echo "TRIPWIRE: invalid --base ref '$base_ref' in '$repo_dir'" >&2
    exit 2
  fi
fi

for c in "${forbidden_commits[@]}"; do
  if git -C "$repo_dir" cat-file -e "${c}^{commit}" 2>/dev/null && \
     git -C "$repo_dir" merge-base --is-ancestor "$c" "$ref" 2>/dev/null; then
    say "contains upstream sn commit $c (extender role moves to a proxy slot)"
  fi
  if [ -n "$commit_messages" ] && printf '%s\n' "$commit_messages" | grep -Eiq "cherry picked from commit ${c}"; then
    say "cherry-picks forbidden upstream sn commit $c (extender role moves to a proxy slot)"
  fi
done

if [ "$bad" -eq 0 ]; then
  echo "TRIPWIRE: clean ($ref in $repo_dir)"
fi
exit "$bad"
