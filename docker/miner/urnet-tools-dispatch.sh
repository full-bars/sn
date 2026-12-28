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
# `--state-dir`, `--pid`, `--interval`, `--theme` with values, plus boolean
# flags such as `-f`/`--force` and `-n`/`--dry-run`) are skipped before
# choosing the command so a leading flag cannot bypass the wrapper or the
# container refusal. A bare `help` or root `-h`/`--help` prints a menu of the
# commands this container serves; `idle-update --help`/`-h` prints the
# container's seconds-based options; `help <cmd>` and other `<cmd> --help`/`-h`
# forms route to the Go client.
#
# The wrapper reads its first argument as the operation
# (docker/miner/urnet-tools.sh: operation="${1:-}"), so a command that stays on
# the wrapper must have the operation first. Leading flags are therefore
# handled here before the wrapper is called:
#   - a flag the target operation parses (--tag for update, --threshold and
#     --window for idle-update) is moved after the operation, with the
#     --flag=value form split into the two words the wrapper reads; a repeated
#     or empty value option is refused;
#   - a Go-client provider selector (--unit, --user, --network, --network-id,
#     --state-dir, --pid) names a provider on the host, which the
#     single-provider container does not have, so it is refused both before
#     and after the wrapper command;
#   - the Go view option --interval has no effect on a wrapper command, so it
#     is refused under its own name both before and after the wrapper command;
#   - any other leading flag (including bare or assigned -f/--force) is refused.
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

go_go() {
    exec "$go_binary" "$@"
}

# set/unset/rename/fast-auth are confirm-gated in the Go client, which needs a
# terminal for the prompt. The container has one provider and scripts run
# `docker exec` without a TTY; the old wrapper never prompted either. Pass -f
# unless the caller already did. -n/--dry-run still wins inside the Go client.
go_go_container() {
    case "$command" in
        set|unset|rename|set-node-name|fast-auth|fastauth) ;;
        *) go_go "$@" ;;
    esac
    for arg in "$@"; do
        case "$arg" in
            -f|--force|-y|--yes) go_go "$@" ;;
        esac
    done
    go_go "$@" -f
}

# One line on stderr, then exit. A flag that cannot be honoured is never
# dropped silently.
refuse() {
    printf 'urnet-tools: %s\n' "$*" >&2
    exit 2
}

# --interval refreshes the Go top view. The wrapper operations do not parse
# it, so it is refused under its own name rather than as a provider selector.
refuse_view_option() {
    refuse "$1 refreshes the Go top view and is not an option of '$2' in the container; run 'urnet-tools $2' without it"
}

# Flags that take the next word as their value.
takes_value() {
    case "$1" in
        --unit|--user|--network|--network-id|--state-dir|--pid|--interval|\
        --theme|--tag|--threshold|--window)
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

leading_selectors_only() {
    left=$1
    shift
    while [ "$left" -gt 0 ]; do
        opt=$1
        shift
        left=$((left - 1))
        case "$opt" in
            --unit|--user|--network|--network-id|--state-dir|--pid)
                [ "$left" -gt 0 ] || return 1
                shift
                left=$((left - 1))
                ;;
            --unit=*|--user=*|--network=*|--network-id=*|--state-dir=*|--pid=*|--no-logo) ;;
            *) return 1 ;;
        esac
    done
    return 0
}

go_proxy_with_leading_selectors() {
    left=$1
    shift
    tail_count=$(($# - left))
    i=$left
    while [ "$i" -gt 0 ]; do
        set -- "$@" "$1"
        shift
        i=$((i - 1))
    done
    if [ "$tail_count" -ge 2 ]; then
        cmd=$1
        shift
        case "$1" in
            -?*)
                rest_count=$((tail_count - 1))
                while [ "$rest_count" -gt 0 ]; do
                    set -- "$@" "$1"
                    shift
                    rest_count=$((rest_count - 1))
                done
                set -- "$cmd" "$@"
                ;;
            *)
                sub=$1
                shift
                rest_count=$((tail_count - 2))
                while [ "$rest_count" -gt 0 ]; do
                    set -- "$@" "$1"
                    shift
                    rest_count=$((rest_count - 1))
                done
                set -- "$cmd" "$sub" "$@"
                ;;
        esac
    fi
    exec "$go_binary" "$@"
}

# Options that only configure the Go live views.
view_option() {
    case "$1" in
        --interval)
            return 0
            ;;
    esac
    return 1
}

# The commands this container serves. The Go client's menu also lists install,
# lifecycle and host commands that the container refuses, so a bare help
# request answers from this list instead. `help <command>` still reaches the
# Go client, which owns the per-command pages.
container_help() {
    cat <<'EOF'
urnet-tools in this container

Provider:
  status                    service status and provider version
  auth <code>               authenticate the provider
  choose-network <api> <connect>
                            set the API and connect endpoints
  rename <name>             set the dashboard display name
  usage [graphs]            billable and control traffic
  sn-status [--json]        Subnet 25 status
  extender [status|on|off]  extender role status and control
  top                       live full-screen view
  direct [on|off|status]    direct IP providing
  show-ip [on|off|status]   public IP on the dashboard label
  metrics [status|on|off|listen <ip:port|auto>]
                            Prometheus endpoint
  history [limit]           provider command audit trail
  logs [N]                  recent provider logs
  version                   provider version

Proxies, sessions and settings:
  proxy <subcommand>        add, paste, clear, remove, remove-dead, scan, doctor,
                            refresh, health, traffic, trim, audit, ids,
                            exclude, summary, add-source, remove-source
  session save|load <file>  move the identity to another host
  set <key> [<value>|off]   runtime setting
  fast-auth [on|off|status] auth rate limiter bypass
  optimize                  kernel and container hints

Updates:
  update [--tag TAG]        update the provider binary
  idle-update [--window S]  update in a quiet traffic window

Lifecycle and host commands run on the host (urnet-docker, docker start,
docker stop, docker restart). `update` changes the provider binary in this
container; replacing the image is a separate operation. help <command>
prints the Go client page for that command.
EOF
    exit 0
}

container_idle_update_help() {
    cat <<'EOF'
Usage: urnet-tools idle-update [--threshold BYTES_PER_SECOND] [--window SECONDS]
Defaults: --threshold 5120, --window 300
Both options require non-negative integer values; --window is seconds.
EOF
    exit 0
}

command=""
subcommand=""
leading=1        # still before the command word
leading_count=0  # argv words consumed before the command word
has_leading=0
skip_value=0
for arg in "$@"; do
    if [ "$skip_value" -eq 1 ]; then
        skip_value=0
        if [ "$leading" -eq 1 ]; then
            leading_count=$((leading_count + 1))
        fi
        continue
    fi
    case "$arg" in
        -h|--help)
            # Help before the command word is the root help, which answers
            # from the container menu. After it the flag belongs to the
            # command, and the Go client owns that page (except idle-update,
            # which runs on the shell wrapper with seconds-based options).
            if [ "$leading" -eq 1 ]; then
                container_help
            fi
            if [ "$command" = idle-update ]; then
                container_idle_update_help
            fi
            exec "$go_binary" "$@"
            ;;
    esac
    if [ "$leading" -eq 1 ]; then
        case "$arg" in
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
    if [ -z "$command" ]; then
        command="$arg"
    elif [ -z "$subcommand" ]; then
        # A flag after the command word is not the subcommand, and neither is
        # the value of such a flag.
        case "$arg" in
            -?*)
                case "$arg" in
                    *=*) ;;
                    *)
                        if takes_value "$arg"; then
                            skip_value=1
                        fi
                        ;;
                esac
                ;;
            *) subcommand="$arg" ;;
        esac
    fi
done

case "$command" in
    update|idle-update)
        ;;
    help)
        # A bare `help` prints the container menu; `help <command>` keeps the
        # Go client, which owns the per-command pages.
        if [ -z "$subcommand" ]; then
            if [ "$has_leading" -eq 1 ]; then
                refuse "$1 is not an option of 'help' in the container; run 'urnet-tools help' without it"
            fi
            container_help
        fi
        exec "$go_binary" "$@"
        ;;
    uninstall|reinstall|self-update|selfupdate|auto-update|autoupdate|auto-start|autostart|install-service|self-heal|selfheal|do-restart|__do-restart)
        printf "urnet-tools: '%s' is not supported in Docker; run urnet-docker on the host instead.\n" "$command" >&2
        exit 1
        ;;
    *)
        if [ "$command" = proxy ] && [ "$has_leading" -eq 1 ] && leading_selectors_only "$leading_count" "$@"; then
            go_proxy_with_leading_selectors "$leading_count" "$@"
        fi
        go_go_container "$@"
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
                [ "$command" = update ] || \
                    refuse "$name is not an option of '$label' in the container; run 'urnet-tools $label' without it"
                [ -n "$value" ] || \
                    refuse "$name requires a value; run 'urnet-tools $label' with $name <value>"
                [ "$carry_tag_set" -eq 0 ] || \
                    refuse "$name is repeated; run 'urnet-tools $label' with one $name"
                carry_tag="$value"
                carry_tag_set=1
                ;;
            --threshold)
                [ "$command" = idle-update ] || \
                    refuse "$name is not an option of '$label' in the container; run 'urnet-tools $label' without it"
                [ -n "$value" ] || \
                    refuse "$name requires a value; run 'urnet-tools $label' with $name <value>"
                [ "$carry_threshold_set" -eq 0 ] || \
                    refuse "$name is repeated; run 'urnet-tools $label' with one $name"
                carry_threshold="$value"
                carry_threshold_set=1
                ;;
            --window)
                [ "$command" = idle-update ] || \
                    refuse "$name is not an option of '$label' in the container; run 'urnet-tools $label' without it"
                [ -n "$value" ] || \
                    refuse "$name requires a value; run 'urnet-tools $label' with $name <value>"
                [ "$carry_window_set" -eq 0 ] || \
                    refuse "$name is repeated; run 'urnet-tools $label' with one $name"
                carry_window="$value"
                carry_window_set=1
                ;;
            --interval)
                refuse_view_option "$name" "$label"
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

# Host provider selectors and Go view options have no meaning on wrapper
# commands inside the single-provider container, whether placed before or
# after the command word. Repeated or empty value options for update /
# idle-update are also refused across both positions.
skip_next=0
need_value_opt=""
seen_tag=0
seen_threshold=0
seen_window=0
for arg in "$@"; do
    if [ "$skip_next" -eq 1 ]; then
        skip_next=0
        if [ -n "$need_value_opt" ]; then
            [ -n "$arg" ] || \
                refuse "$need_value_opt requires a value; run 'urnet-tools $label' with $need_value_opt <value>"
            need_value_opt=""
        fi
        continue
    fi
    case "$arg" in
        --)
            break
            ;;
        -?*)
            name="$arg"
            has_eq=0
            val=""
            case "$arg" in
                *=*)
                    name="${arg%%=*}"
                    val="${arg#*=}"
                    has_eq=1
                    ;;
                *)
                    if takes_value "$arg" && ! host_selector "$arg"; then
                        skip_next=1
                    fi
                    ;;
            esac
            if host_selector "$name"; then
                refuse "$name selects a provider on the host and has no meaning in the container; run 'urnet-tools $label' without it"
            fi
            if view_option "$name"; then
                refuse_view_option "$name" "$label"
            fi
            case "$name" in
                --tag)
                    if [ "$command" = update ]; then
                        if [ "$has_eq" -eq 1 ]; then
                            [ -n "$val" ] || refuse "$name requires a value; run 'urnet-tools $label' with $name <value>"
                        else
                            need_value_opt="$name"
                        fi
                        [ "$seen_tag" -eq 0 ] || refuse "$name is repeated; run 'urnet-tools $label' with one $name"
                        seen_tag=1
                    fi
                    ;;
                --threshold)
                    if [ "$command" = idle-update ]; then
                        if [ "$has_eq" -eq 1 ]; then
                            [ -n "$val" ] || refuse "$name requires a value; run 'urnet-tools $label' with $name <value>"
                        else
                            need_value_opt="$name"
                        fi
                        [ "$seen_threshold" -eq 0 ] || refuse "$name is repeated; run 'urnet-tools $label' with one $name"
                        seen_threshold=1
                    fi
                    ;;
                --window)
                    if [ "$command" = idle-update ]; then
                        if [ "$has_eq" -eq 1 ]; then
                            [ -n "$val" ] || refuse "$name requires a value; run 'urnet-tools $label' with $name <value>"
                        else
                            need_value_opt="$name"
                        fi
                        [ "$seen_window" -eq 0 ] || refuse "$name is repeated; run 'urnet-tools $label' with one $name"
                        seen_window=1
                    fi
                    ;;
            esac
            ;;
    esac
done
if [ -n "$need_value_opt" ]; then
    refuse "$need_value_opt requires a value; run 'urnet-tools $label' with $need_value_opt <value>"
fi

exec "$wrapper" "$@"
