#!/bin/sh
# urnet-tools dispatcher for the sn miner image.
#
# The Go client (cmd/urnet-tools, installed as urnet-tools-go) stays the
# container's urnet-tools for every command except:
#   - `update` and `idle-update`, which route to the verified shell update
#     wrapper (/app/urnet-tools.sh) so a container can be updated the way
#     urnet-docker expects — it sed-patches /app/urnet-tools.sh from the host
#     and runs `docker exec <c> urnet-tools update` (cli_docker.go).
#   - host-only commands (`uninstall`, `reinstall`, `self-update`,
#     `auto-update`, `auto-start`, `install-service`, `self-heal`,
#     `do-restart`/`__do-restart` and their Cobra aliases), which are refused
#     in the container and point the operator to `urnet-docker` on the host.
#
# Global persistent flags (`--unit`, `--user`, `--network`, `--network-id`,
# `--state-dir` with values, plus boolean flags such as `-f`/`--force` and
# `-n`/`--dry-run`) are skipped before choosing the command so a leading flag
# cannot bypass the wrapper or the container refusal. Help forms (`-h`,
# `--help`, `help <cmd>`, `<cmd> --help`, `<cmd> -h`) always route to the Go
# client.
#
# The wrapper reads its first argument as the operation
# (docker/miner/urnet-tools.sh: operation="${1:-}"), so a command that stays on
# the wrapper must have the operation first. Leading flags are therefore
# handled here before the wrapper is called:
#   - a flag the target operation parses (--tag for update, --threshold and
#     --window for idle-update) is moved after the operation, with the
#     --flag=value form split into the two words the wrapper reads;
#   - a Go-client provider selector (--unit, --user, --network, --network-id,
#     --state-dir, --pid) names a provider on the host, which the
#     single-provider container does not have, so it is refused;
#   - any other leading flag is refused.
# A refused flag is never dropped silently: it prints one line to stderr and
# exits 2, and neither side is run. A Go-bound command keeps its arguments in
# the original order, because the Go client accepts its global flags before
# the command word.
#
# URNET_TOOLS_WRAPPER / URNET_TOOLS_GO_BINARY override the two paths (used by
# the offline contract test).
set -eu

wrapper="${URNET_TOOLS_WRAPPER:-/app/urnet-tools.sh}"
go_binary="${URNET_TOOLS_GO_BINARY:-/usr/local/bin/urnet-tools-go}"

# One line on stderr, then exit. A flag that cannot be honoured is never
# dropped silently.
refuse() {
    printf 'urnet-tools: %s\n' "$*" >&2
    exit 2
}

# Flags that take the next word as their value.
takes_value() {
    case "$1" in
        --unit|--user|--network|--network-id|--state-dir|--pid|--interval|\
        --tag|--threshold|--window)
            return 0
            ;;
    esac
    return 1
}

# Selectors that name a provider instance on the host.
host_selector() {
    case "$1" in
        --unit|--user|--network|--network-id|--state-dir|--pid)
            return 0
            ;;
    esac
    return 1
}

command=""
leading=1        # still before the command word
leading_count=0  # argv words consumed before the command word
has_leading=0
skip_value=0
for arg in "$@"; do
    if [ "$skip_value" -eq 1 ]; then
        skip_value=0
        leading_count=$((leading_count + 1))
        continue
    fi
    if [ -n "$command" ]; then
        case "$arg" in
            -h|--help)
                exec "$go_binary" "$@"
                ;;
        esac
        continue
    fi
    if [ "$leading" -eq 1 ]; then
        case "$arg" in
            -h|--help)
                exec "$go_binary" "$@"
                ;;
            -?*)
                has_leading=1
                leading_count=$((leading_count + 1))
                case "$arg" in
                    *=*) ;;
                    *)
                        if takes_value "$arg"; then
                            skip_value=1
                        fi
                        ;;
                esac
                continue
                ;;
        esac
        leading=0
    fi
    command="$arg"
done

case "$command" in
    update|idle-update)
        ;;
    uninstall|reinstall|self-update|selfupdate|auto-update|autoupdate|auto-start|autostart|install-service|self-heal|selfheal|do-restart|__do-restart)
        printf "urnet-tools: '%s' is not supported in Docker; run urnet-docker on the host instead.\n" "$command" >&2
        exit 1
        ;;
    *)
        exec "$go_binary" "$@"
        ;;
esac

label="$command"
if [ "$has_leading" -eq 1 ]; then
    carry_tag=""
    carry_tag_set=0
    carry_threshold=""
    carry_threshold_set=0
    carry_window=""
    carry_window_set=0
    left="$leading_count"
    while [ "$left" -gt 0 ]; do
        opt="${1:-}"
        shift
        left=$((left - 1))
        name="$opt"
        value=""
        case "$opt" in
            *=*)
                name="${opt%%=*}"
                value="${opt#*=}"
                ;;
            *)
                if takes_value "$opt" && [ "$left" -gt 0 ]; then
                    value="${1:-}"
                    shift
                    left=$((left - 1))
                fi
                ;;
        esac
        case "$name" in
            --tag)
                if [ -n "$value" ] && [ "$command" = update ]; then
                    carry_tag="$value"
                    carry_tag_set=1
                else
                    refuse "$name is not an option of '$label' in the container; run 'urnet-tools $label' without it"
                fi
                ;;
            --threshold)
                if [ -n "$value" ] && [ "$command" = idle-update ]; then
                    carry_threshold="$value"
                    carry_threshold_set=1
                else
                    refuse "$name is not an option of '$label' in the container; run 'urnet-tools $label' without it"
                fi
                ;;
            --window)
                if [ -n "$value" ] && [ "$command" = idle-update ]; then
                    carry_window="$value"
                    carry_window_set=1
                else
                    refuse "$name is not an option of '$label' in the container; run 'urnet-tools $label' without it"
                fi
                ;;
            *)
                if host_selector "$name"; then
                    refuse "$name selects a provider on the host and has no meaning in the container; run 'urnet-tools $label' without it"
                fi
                refuse "$name is not an option of '$label' in the container; run 'urnet-tools $label' without it"
                ;;
        esac
    done
    op="$1"
    shift
    if [ "$carry_window_set" -eq 1 ]; then
        set -- --window "$carry_window" "$@"
    fi
    if [ "$carry_threshold_set" -eq 1 ]; then
        set -- --threshold "$carry_threshold" "$@"
    fi
    if [ "$carry_tag_set" -eq 1 ]; then
        set -- --tag "$carry_tag" "$@"
    fi
    set -- "$op" "$@"
fi

exec "$wrapper" "$@"
