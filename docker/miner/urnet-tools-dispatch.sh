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
# `-n`/`--dry-run`) are skipped before choosing the command so leading flags
# cannot bypass the wrapper or the container refusal. All original arguments
# are preserved verbatim. Help forms (`-h`, `--help`, `help <cmd>`,
# `<cmd> --help`, `<cmd> -h`) always route to the Go client.
#
# URNET_TOOLS_WRAPPER / URNET_TOOLS_GO_BINARY override the two paths (used by
# the offline contract test).
set -eu

wrapper="${URNET_TOOLS_WRAPPER:-/app/urnet-tools.sh}"
go_binary="${URNET_TOOLS_GO_BINARY:-/usr/local/bin/urnet-tools-go}"

command=""
skip_value=0
for arg in "$@"; do
    if [ "$skip_value" -eq 1 ]; then
        skip_value=0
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
    case "$arg" in
        -h|--help)
            exec "$go_binary" "$@"
            ;;
        --unit|--user|--network|--network-id|--state-dir)
            skip_value=1
            continue
            ;;
        --unit=*|--user=*|--network=*|--network-id=*|--state-dir=*)
            continue
            ;;
        -*)
            continue
            ;;
    esac
    command="$arg"
done

case "$command" in
    update|idle-update)
        exec "$wrapper" "$@"
        ;;
    uninstall|reinstall|self-update|selfupdate|auto-update|autoupdate|auto-start|autostart|install-service|self-heal|selfheal|do-restart|__do-restart)
        printf "urnet-tools: '%s' is not supported in Docker; run urnet-docker on the host instead.\n" "$command" >&2
        exit 1
        ;;
    *)
        exec "$go_binary" "$@"
        ;;
esac
