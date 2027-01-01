package miner

import (
	"bufio"
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"encoding/pem"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"runtime"
	"runtime/debug"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"golang.org/x/term"

	"github.com/docopt/docopt-go"

	"github.com/urfoundation/sn/miner/bandwidth"
	"github.com/urfoundation/sn/protocol"
	"github.com/urnetwork/connect"
	"github.com/urnetwork/sdk"

	"github.com/urfoundation/sn/clientauth"
	"github.com/urfoundation/sn/operatorlist"
)

const DefaultApiUrl = "https://api.bringyour.com"
const DefaultConnectUrl = "wss://connect.bringyour.com"

// this value is set via the linker, e.g.
// -ldflags "-X main.Version=$WARP_VERSION-$WARP_VERSION_CODE"
var Version string

func init() {
	if startupLongRunningInvocation() {
		// One-shot commands keep the default SIGPIPE behavior, so a pipe to head ends them.
		protectLogPipes()
	}
	prepareHotswapStderr()
	// debug.SetGCPercent(10)

	// Must run before initGlog(): initGlog reads URNETWORK_PROFILE/
	// URNETWORK_RAMLOGS from the environment to make its one-shot,
	// unrepeatable decision about redirecting stdout/stderr to a ramlog.
	// See startup_env_seed.go for why this cannot just be a later call in
	// provide() the way every other control-socket key works.
	seedEnvFromControlState()
	initGlog()
	if startupLongRunningInvocation() {
		startLogNotes()
	}

	// initPprof()
}

// startupLongRunningInvocation reports whether this process is the
// long-running provider command. Both init callers pass the full argv,
// because isLongRunningSubcommand reads the subcommand at index 1.
func startupLongRunningInvocation() bool {
	return isLongRunningSubcommand(os.Args)
}

// isLongRunningSubcommand reports whether args invoke the long-running
// provide (or auth-provide) command, as opposed to a one-shot CLI subcommand
// like `proxy remove-dead` or `proxy summary`. Used to decide whether
// stdout/stderr should be redirected into the ramlog: doing so for one-shot
// commands left them producing no visible output to the caller at all, since
// the redirect is process-wide, not scoped to `provide`.
//
// -h/--help/--version are excluded even on `provide`/`auth-provide`: this
// runs from init(), before docopt.ParseArgs gets a chance to handle those
// flags and exit, so a terminating invocation like `provide --help` would
// otherwise have its usage/version text redirected into the ramlog too.
func isLongRunningSubcommand(args []string) bool {
	if len(args) < 2 {
		return false
	}
	// `start` is the friendly alias of `provide`, rewritten only after this runs
	if args[1] != "provide" && args[1] != "auth-provide" && args[1] != "start" {
		return false
	}
	for _, arg := range args[2:] {
		switch arg {
		case "-h", "--help", "--version":
			return false
		}
	}
	return true
}

// ramlogsRequested reports whether the environment selects the /dev/shm
// ramlog: URNETWORK_RAMLOGS=1 asks for it directly, and the lowmem and eco
// profiles carry it. The v33 provider reads the same two variables with the
// same meaning (provider/main.go initGlog).
func ramlogsRequested() bool {
	profile := os.Getenv("URNETWORK_PROFILE")
	return profile == "lowmem" || profile == "eco" || os.Getenv("URNETWORK_RAMLOGS") == "1"
}

// ramlogRedirectRequested is the whole initGlog decision: the ramlog is
// selected (profile or env) AND this invocation is the long-running provider.
// Everything else keeps the default routing on stderr — the terminal, docker
// logs or the journal — where the select lines ([net][s]select), the proxy
// pipeline and the rest of the glog/tlog output are read. A one-shot
// subcommand keeps the terminal even with URNETWORK_RAMLOGS=1: the redirect
// is process-wide, so redirecting `proxy summary` would leave it silent to
// its caller.
func ramlogRedirectRequested(args []string) bool {
	return ramlogsRequested() && isLongRunningSubcommand(args)
}

func initGlog() {
	flag.Set("logtostderr", "true")
	flag.Set("stderrthreshold", "INFO")
	flag.Set("v", "0")

	// The default routing is stderr, and it stays that way for every
	// invocation that does not ask for the ramlog. Only the long-running
	// provide (or auth-provide) invocation redirects stdout/stderr into
	// /dev/shm/urnetwork.log, and only when the profile or URNETWORK_RAMLOGS
	// selects it (v33 provider/main.go initGlog).
	if ramlogRedirectRequested(os.Args) {
		fmt.Fprintf(os.Stderr, "[ramlogs] Logs redirected to RAM — view with: urnet-tools logs\n")
		initSHMLogger()
	}
}

// mainUsage returns the docopt usage string. Package-level (rather than
// inline in `main`) so tests can parse argv against the real usage.
// Docopt needs two spaces between an option declaration and its description.
func mainUsage() string {
	return fmt.Sprintf(
		`Connect provider.

The default URLs are:
    api_url: %s
    connect_url: %s

A network saved with "provider choose_network" replaces these defaults;
"provider choose_network --show" prints the network actually in effect.
"provide --all-operators" ignores both and mines every operator in the
operator list, by default %[3]s.

Usage:
    provider setup [--auth-code-file=<path>] [--yes] [--no-service] [--system] [-v...]
    provider status [--json] [-v...]
    provider doctor [-v...]
    provider service install [--system [--as=<user>]] [-v...]
    provider service uninstall [--system] [-v...]
    provider service (start | stop | restart | status) [--system] [-v...]
    provider service logs [--follow] [--system] [-v...]
    provider update [--check | --status | --on | --off | --auto] [-v...]
    provider auth ([<auth_code>] | --user_auth=<user_auth> [--password=<password>]) [-f]
    	[--api_url=<api_url>]
    	[--max-memory=<mem>]
    	[-v...]
    provider auth --operator=<domain> ([<auth_code>] | --user_auth=<user_auth> [--password=<password>] | --hotkey_seed_file=<path>) [-f]
        [--operators-url=<url>]
        [-v...]
    provider provide --all-operators [--operators-url=<url>] [--operators-refresh=<duration>]
        [--auto-register --hotkey_seed_file=<path> | --hotkey_seed_file=<path>]
        [--port=<port>] [--max-memory=<mem>] [--allow-client-registration]
        [--no-port-mapping]
        [--no-fleet-auto-sign]
        [-v...]
    provider operators [--operators-url=<url>] [-v...]
    provider provide [--port=<port>]
		[--close-report-domain=<path>]
		[--whole-work-capture=<path> --whole-work-capture-sha256=<hash>]
		[--require-whole-work-capture]
		[--original-contract-capture=<path> --original-contract-capture-sha256=<hash>]
		[--require-original-contract-capture]
		[--allow-client-registration | --adopt-legacy-provider-key]
		[--no-legacy-import]
		[--legacy-import-budget=<dur>]
		[--quarantine-rejected-sign-in]
        [--no-port-mapping] [--proxy_file=<proxy_file>] [--file=<file>]
		[--no-fleet-auto-sign]
        [--api_url=<api_url>]
        [--connect_url=<connect_url>]
        [--proxy_url=<proxy_url>]... [--url=<url>]... [--URL=<URL>]...
        [--proxy_url_refresh=<dur>] [--proxy_url_max=<n>]
        [--proxy_dead_cleanup_scope=<scope>] [--proxy_dead_cleanup_interval=<dur>]
        [--wallet=<coldkey_ss58> [--provider-jwt=<path>] [--wallet-from-epoch=<epoch> --wallet-through-epoch=<epoch>] [--coldkey_seed_file=<path> | --message=<text> --signature=<hex>]]
		[--test-egress-source-ip=<source_ip>]
        [--max-memory=<mem>]
        [-v...]
    provider auth-provide ([<auth_code>] | --user_auth=<user_auth> [--password=<password>]) [-f]
		[--close-report-domain=<path>]
		[--whole-work-capture=<path> --whole-work-capture-sha256=<hash>]
		[--require-whole-work-capture]
		[--original-contract-capture=<path> --original-contract-capture-sha256=<hash>]
		[--require-original-contract-capture]
		[--allow-client-registration | --adopt-legacy-provider-key]
		[--no-legacy-import]
		[--legacy-import-budget=<dur>]
		[--no-fleet-auto-sign]
    	[--port=<port>]
        [--no-port-mapping] [--proxy_file=<proxy_file>] [--file=<file>]
        [--api_url=<api_url>]
        [--connect_url=<connect_url>]
        [--proxy_url=<proxy_url>]... [--url=<url>]... [--URL=<URL>]...
        [--proxy_url_refresh=<dur>] [--proxy_url_max=<n>]
        [--proxy_dead_cleanup_scope=<scope>] [--proxy_dead_cleanup_interval=<dur>]
        [--wallet=<coldkey_ss58> [--provider-jwt=<path>] [--wallet-from-epoch=<epoch> --wallet-through-epoch=<epoch>] [--coldkey_seed_file=<path> | --message=<text> --signature=<hex>]]
		[--test-egress-source-ip=<source_ip>]
        [--max-memory=<mem>]
        [-v...]
    provider wallet set <coldkey_ss58> [--provider-jwt=<path> | --legacy-network-wallet] [--wallet-from-epoch=<epoch> --wallet-through-epoch=<epoch>] [--coldkey_seed_file=<path> | (--message=<text> | --message-file=<path>) --signature=<hex>]
        [--api_url=<api_url>]
        [-v...]
    provider wallet challenge <coldkey_ss58> [--provider-jwt=<path> | --legacy-network-wallet] [--wallet-from-epoch=<epoch> --wallet-through-epoch=<epoch>]
        [--api_url=<api_url>]
        [-v...]
    provider wallet sign <coldkey_ss58> [--port=<port>] [--no-open]
        [--api_url=<api_url>]
        [-v...]
    provider wallet status
        [--api_url=<api_url>]
        [-v...]
    provider wallet hotkey challenge <coldkey_ss58> --hotkey_seed_file=<path>
        [--wallet-from-epoch=<epoch> --wallet-through-epoch=<epoch>] [--operators-url=<url>]
        [-v...]
    provider wallet hotkey set <coldkey_ss58> --hotkey_seed_file=<path>
        [--coldkey_seed_file=<path> | (--message=<text> | --message-file=<path>) --signature=<hex>]
        [--wallet-from-epoch=<epoch> --wallet-through-epoch=<epoch>] [--operators-url=<url>]
        [-v...]
    provider wallet hotkey status [--hotkey_seed_file=<path>] [--operators-url=<url>] [-v...]
    provider sn-status [--json]
        [--api_url=<api_url>]
        [-v...]
    provider claim [--store-client=<key> | --provider-jwt=<path> | --legacy-coldkey=<coldkey_ss58>] [--epoch=<epoch>] [--rpc=<rpc_url>]... [--key_file=<key_file>] [--dry-run]
        [--api_url=<api_url>]
        [-v...]
    provider claim-daemon --config=<path>
        [--durable-volumes=<path> --durable-volumes-sha256=<hash>]
        [-v...]
    provider claim-daemon-v2 --config=<path> [--v1-config=<path>] [--threshold-rao=<rao>] [--claim-now]
        [--durable-volumes=<path> --durable-volumes-sha256=<hash>]
        [-v...]
    provider fleet init --chain_id=<n> --coordinator=<0xhex> --hotkey=<hotkey> [--netuid=<n>] [--fleet_id=<0xhex>] [--generation=<n>] [--client_seed_file=<path>] [--client_id=<hex>] [--member=<client_id>:<client_key>]...
        [-v...]
    provider fleet manifest --manifest=<path>
        [-v...]
    provider fleet register --manifest=<path> --hotkey_seed_file=<path> --coldkey_seed_file=<path> --substrate=<ws_url>...
        [--burn_limit_rao=<n>] [--fee_limit_rao=<n>] [--apply | --dry-run]
        [--provisional-runtime-compatibility=<profile> --runtime-observation-dir=<path>]
        [--mainnet-runtime-authority=<path> --mainnet-runtime-authority-sha256=<hex>]
        [--durable-volumes=<path> --durable-volumes-sha256=<hash>]
        [-v...]
    provider fleet publish --manifest=<path> --substrate=<ws_url>... --hotkey_seed_file=<path>
        [--provisional-runtime-compatibility=<profile> --runtime-observation-dir=<path>]
        [--mainnet-runtime-authority=<path> --mainnet-runtime-authority-sha256=<hex>]
        [--durable-volumes=<path> --durable-volumes-sha256=<hash>]
        [-v...]
    provider fleet bind --manifest=<path> --client_id=<hex> --client_seed_file=<path> --hotkey_seed_file=<path> --valid_from_epoch=<e> --valid_to_epoch=<e> --rpc=<rpc_url>... --relayer_key_file=<path> [--dry-run]
        [--mainnet-runtime-authority=<path> --mainnet-runtime-authority-sha256=<hex>]
        [--durable-volumes=<path> --durable-volumes-sha256=<hash>]
        [-v...]
    provider fleet sign --manifest=<path> [--client_id=<hex>] [--client_seed_file=<path>] [--hotkey_seed_file=<path>] --valid_from_epoch=<e> --valid_to_epoch=<e>
        [-v...]
    provider fleet status --manifest=<path> --client_id=<hex> --substrate=<ws_url>... --rpc=<rpc_url>...
        [--provisional-runtime-compatibility=<profile> --runtime-observation-dir=<path>]
        [--mainnet-runtime-authority=<path> --mainnet-runtime-authority-sha256=<hex>]
        [--durable-volumes=<path> --durable-volumes-sha256=<hash>]
        [-v...]
    provider fleet revoke --manifest=<path> --client_id=<hex> --client_seed_file=<path> --effective_epoch=<e> --rpc=<rpc_url>... --relayer_key_file=<path> [--dry-run]
        [--mainnet-runtime-authority=<path> --mainnet-runtime-authority-sha256=<hex>]
        [--durable-volumes=<path> --durable-volumes-sha256=<hash>]
        [-v...]
    provider head-status [--manifest=<path>] [--client_id=<hex>] [--substrate=<url>...] [--rpc=<url>...] [--json]
        [--provisional-runtime-compatibility=<profile> --runtime-observation-dir=<path>]
        [--mainnet-runtime-authority=<path> --mainnet-runtime-authority-sha256=<hex>]
        [-v...]
    provider fleet storage request --mount_path=<path> --filesystem_uuid=<uuid> --filesystem_type=<type>
        --former-writers-stopped --no-previous-owner-state --evidence=<text>
        [-v...]
    provider fleet storage plan --request=<path> --request-sha256=<hash>
        [-v...]
    provider fleet storage apply --plan=<path> --plan-sha256=<hash>
        [-v...]
    provider fleet leave [--api_url=<api_url>]
        [-v...]
    provider fleet reset
        [-v...]
    provider proxy auth add [<key>] <proxy_user> <proxy_password> [-f]
    provider proxy auth remove [<key>] [--all]
    provider proxy add [<key_address>...] [--proxy_file=<proxy_file>] [-f]
    provider proxy remove [<key_address>...] [--all]
    provider proxy remove --match=<pattern> [--yes] [--preview]
    provider proxy clear
    provider proxy add-source <url>
    provider proxy paste [--file=<file>]
    provider proxy remove-source <url>
    provider proxy refresh [--force]
    provider proxy trim <count> [--preview]
    provider proxy summary
    provider proxy exclude [<pattern>] [--remove]
    provider proxy remove-dead [--degraded[=<duration>]] [--auth-failures=<N>] [--source=<source>] [--yes] [--preview]
    provider proxy activity
    provider direct [<state>]
    provider logs [-n <lines>]
    provider print-network-id <file>
    provider choose_network <api_url> <connect_url>
    provider choose_network --reset
    provider choose_network --show

Options:
	--close-report-domain=<path>       Optional original client-key policy domain for signed close evidence; absence or refusal leaves evidence unknown without stopping providing.
	--whole-work-capture=<path>        Exact public launch profile for independently signed whole-work requests and retained private outboxes.
	--whole-work-capture-sha256=<hash>  Independently reviewed sha256: digest of that original launch profile.
	--require-whole-work-capture       Refuse startup without the complete original capture profile; never allocate replacement client keys.
	--original-contract-capture=<path>  Exact approved original request/admission source profile with prepared private custody.
	--original-contract-capture-sha256=<hash>  Independently reviewed sha256: digest of the original contract source profile.
	--require-original-contract-capture  Refuse startup without the complete original contract source profile and retained provider identity.
    --durable-volumes=<path>          Exact external storage declaration; fleet writes require the owner-local schema,
                                      which provider fleet storage prepares.
    --durable-volumes-sha256=<hash>   Reviewed sha256: digest; claim daemons require the daemon-volume schema.
    --auth-code-file=<path>          With setup, read the auth code from this file instead of asking.
    --yes                            Take the default answer to every question: with setup, no prompts; with
                                     'proxy remove-dead', skip the per-category confirmation prompts.
    --no-service                     With setup, don't install the background service.
    --system                         With setup and service, a system-wide service run as root, with its
                                     state in /var/lib/urnetwork. Needs sudo.
    --as=<user>                      With service install --system (Linux), run the system service as this
                                     user, with their state folder and binary and only the right to bind
                                     ports below 1024, such as the extender's TCP 443. Needs sudo.
    --json                           Output in JSON format for scripts and monitoring (status and other
                                     commands that support it).
    --follow                         With service logs, keep printing new lines.
    --check                          With update, only say whether a newer release is out.
    --status                         With update, show the automatic update settings.
    --on                             With update, turn automatic updates on (the default).
    --off                            With update, turn automatic updates off.
    --auto                           With update, one automatic update check, as the service timer runs it.
    -h --help                        Show this help and exit.
    --version                        Show version.
    -v                               Enable verbose mode. Repeat for higher levels:
                                     one -v means level 1, -vv means level 2, and so on.
    -f                               Force overwrite the JWT token store file or proxy value, if exists.
                                     By default, existing values will not be overwritten.
    --api_url=<api_url>              Specify a custom API URL to use.
	--allow-client-registration       Permit a first provider key. New slots need no flag once the key exists.
	                                 With or without it, a new slot with a saved 3.23-fix identity gets a new
	                                 client only after the platform says the saved client does not exist.
	--adopt-legacy-provider-key       Assert the retained legacy provider key is original; refresh only, no new client allocation.
	--no-legacy-import               Disable the automatic import of 3.23-fix saved provider identities from
	                                 .client_jwts.json; no legacy file is read for import and no sn state file is
	                                 written, so startup behaves exactly as before this feature.
	--legacy-import-budget=<dur>     Total time bound for the automatic 3.23-fix identity import (default 5m;
	                                 also URNETWORK_LEGACY_IMPORT_BUDGET). On the bound the import stops loudly,
	                                 keeps every slot already proven and leaves the rest for the next start.
	--config=<path>                    Strict release-1.0 daemon/component configuration.
	--v1-config=<path>                 claim-daemon-v2: also run the unchanged v1 claim daemon of this configuration in
	                                   the same process; both use one relayer key and share its nonce admission.
	--threshold-rao=<rao>              claim-daemon-v2: claim an account once its claimable balance reaches this many
	                                   rao. Default 1900000000 (1.9 α, so a claim's planning gas is at most 10%% of it);
	                                   never below the 15200000-rao (0.0152 α) transfer floor.
	--claim-now                        claim-daemon-v2: on start, claim every account with anything claimable, once.
    --connect_url=<connect_url>      Specify a custom connect URL to use.
    <api_url>                        API URL to save (https://, or http:// only for an explicit loopback host).
    <connect_url>                    Connect URL to save (wss://, or ws:// only for an explicit loopback host).
    --reset                          With choose_network, clear the saved network and revert to the main network.
    --show                           With choose_network, print the network currently in effect and exit.
    --user_auth=<user_auth>	         Login with a username.
    --password=<password>            Login with a password. If --user_auth is used, you will be prompted for your
    				                 password anyways, if you don't specify it using this option.
    -p --port=<port>                 Status server port [default: 0].
    --max-memory=<mem>               Set the maximum amount of memory in bytes, or the suffixes b, kib, mib, gib may be used [This is a soft limit].
    --no-open                        wallet sign: do not open the browser; only print the local address.
                                     wallet sign serves the page on 127.0.0.1 only, for 15 minutes, and uses the
                                     network login saved by "provider auth". --port is the page's port: 8765 when
                                     omitted or 0 (a taken port falls back to any free one).
    --wallet-from-epoch=<epoch>     First prospective earning epoch in the signed provider mapping.
    --wallet-through-epoch=<epoch>  Last inclusive earning epoch; at most 65536 epochs.
                                     Omit both to use the next epoch through the finite 65536-epoch window.
                                     With wallet hotkey: the global consent's epochs. Omitted, generation 1 earns
                                     from epoch 0 and a later one from the operators' current epoch plus 1, each
                                     through 65535 epochs later.
    --store-client=<key>            claim: use the client token of this identity from the provider state
                                     directory's .client_jwts.json identity store. <key> is the proxy address
                                     the identity was minted for, or "direct"; with several identities at one
                                     address pass the full key (the address, \x1f, then the user). Exactly one
                                     of --store-client, --provider-jwt and --legacy-coldkey.
    --provider-jwt=<path>           Select one retained provider JWT; default: .provider.jwt in the provider state directory.
    --legacy-network-wallet         Explicit network-wallet compatibility; never selects a provider wallet.
    --legacy-coldkey=<coldkey_ss58>   Read a legacy network-only proof for this original committed coldkey.
                                     Uses the network JWT; never substitutes the current network wallet.
    --wallet=<coldkey_ss58>          Also set the subnet claim wallet at startup, same as provider wallet set.
                                     A failure is logged and does not block providing.
    --coldkey_seed_file=<path>       With --wallet / wallet set / wallet hotkey set: the coldkey's 32-byte sr25519 seed (raw, or 64 hex
                                     chars with an optional 0x prefix) in a private file that is never created here.
                                     The CLI fetches the wallet challenge and signs it, proving the coldkey; refused
                                     unless the seed derives <coldkey_ss58>. The seed never leaves the host.
                                     With fleet register: the same seed grammar for the fleet coldkey that signs
                                     register_limit (the hotkey's owner); keep it off the mining hosts.
    --message=<text>                 With --wallet / wallet set: the challenge printed by "provider wallet challenge",
                                     signed elsewhere (a literal \n stands for a newline). Needs --signature.
                                     With wallet hotkey set: the statement "provider wallet hotkey challenge" printed.
    --message-file=<path>            With wallet set / wallet hotkey set: read the message from this file, the one
                                     "provider wallet challenge" or "provider wallet hotkey challenge" saves it in,
                                     so no shell changes it on the way. Instead of --message; needs --signature.
    --signature=<hex>                The coldkey's 64-byte sr25519 signature over --message, hex (0x optional), made
                                     in the "substrate" signing context over the exact UTF-8 text (LF line endings,
                                     no trailing newline) or over that text wrapped in <Bytes>...</Bytes> (what a
                                     Polkadot extension signRaw of type "bytes" signs). Without --coldkey_seed_file
                                     or --message/--signature the set is sent unsigned, which the main network refuses.
    --burn_limit_rao=<n>             fleet register: maximum registration burn in rao passed to register_limit;
                                     the runtime rejects a higher live burn. Omitted: the burn observed at the read.
    --fee_limit_rao=<n>              fleet register: maximum native transaction fee in rao, checked with
                                     payment_queryInfo before broadcast [default: 10000000].
    --apply                          fleet register: sign, journal and broadcast. Without it the command is a dry
                                     run that reads the live burn economics and quotes the signed extrinsic.
	--no-fleet-auto-sign                 provide: this device never signs a Top 200 fleet binding by itself, and
	                                     never asks for one. It stays in the pool. Without it, a device signs only
	                                     a binding of its own client id and key, under a hotkey its network's
	                                     coldkey authorized. The same as URNETWORK_FLEET_AUTO_SIGN=0, which a
	                                     service keeps when it's installed with it. provider fleet leave ends a
	                                     binding the device already signed.
	--quarantine-rejected-sign-in        When the network rejects the saved sign-in, set it aside and exit 75 so
	                                     the --all-operators supervisor signs in again and restarts this provider.
	--no-port-mapping                    Don't ask the router (UPnP, NAT-PMP or PCP) to forward the extender's
	                                     TCP 443, UDP 443 and UDP 4053 to this device, which the miner does by
	                                     default behind a router. The same as URNETWORK_PORT_MAPPING=0.
	--test-egress-source-ip=<source_ip>  Integration-harness-only IPv4 loopback source bound to both
	                                     platform control and provider exit sockets.
    <coldkey_ss58>                   Subnet claim wallet: an ss58 coldkey address (prefix 42).
    --epoch=<epoch>                  Epoch to fetch the subnet pool claim for. Defaults to the last
                                     finalized epoch, which is the epoch before the current one.
    --rpc=<rpc_url>                  EVM json-rpc endpoint used to check the payout root on-chain.
                                     May be repeated; endpoints are tried in order until one answers.
	--substrate=<ws_url>               Substrate websocket endpoint; repeatable ordered failover.
	--provisional-runtime-compatibility=<profile>  Explicit testnet consumed-runtime profile.
	--runtime-observation-dir=<path>   Absolute durable directory required with the provisional profile.
	--mainnet-runtime-authority=<path>  Independently reviewed exact mainnet fleet runtime authority document.
	--mainnet-runtime-authority-sha256=<hex>  Approved SHA-256 of the exact authority bytes (64 lowercase hex digits).
	--manifest=<path>                  Canonical urnetwork-fleet-manifest-v1 JSON file; fleet init prints one.
	--chain_id=<n>                     fleet init: EVM chain id of the fleet coordinator.
	--coordinator=<0xhex>              fleet init: 20-byte fleet coordinator contract address.
	--hotkey=<hotkey>                  fleet init: fleet hotkey public key as 0x 32-byte hex or ss58.
	--netuid=<n>                       fleet init: subnet netuid; default 25.
	--fleet_id=<0xhex>                 fleet init: 32-byte fleet id; default 32 random bytes.
	--generation=<n>                   fleet init: manifest generation; default 1.
	--member=<client_id>:<client_key>  fleet init: one member, the client id as 16-byte hex or uuid and the
	                                   client key as a 0x 32-byte Ed25519 public key; repeatable. Also
	                                   with --client_seed_file and --client_id it adds this device.
	                                   fleet init reads only local files and sends nothing. Its stdout is the
	                                   manifest alone, to save as the --manifest file (fleet init ... > fleet.json);
	                                   the commitment_sha256 and members lines go to stderr.
	--client_id=<hex>                  Stable 16-byte UR client identity from the fleet manifest. fleet sign:
	                                   optional with --client_seed_file (the member holding that key).
	--client_seed_file=<path>          Raw or hex 32-byte Ed25519 client key seed (a provider's is
	                                   .provider.key in its state directory, e.g. ~/.urnetwork/.provider.key).
	                                   fleet sign signs locally and prints the {binding, client_signature}
	                                   payload the ur.io Top 200 page takes, plus hotkey_signature with
	                                   --hotkey_seed_file; it sends nothing and never prints a seed.
	--hotkey_seed_file=<path>          Hex/raw 32-byte sr25519 hotkey seed in a private file that is never created
	                                   here: the fleet hotkey, or the miner hotkey that signs in to operators
	                                   as a TAO wallet (--auto-register, auth --operator) and signs the hotkey
	                                   wallet consent and each operator's delegation (wallet hotkey).
	--all-operators                    provide: run one provider per operator in the operator list, each in its
	                                   own state directory operators/<domain> below the provider state directory.
	                                   Excludes --api_url, --connect_url, --provider-jwt, the wallet, capture,
	                                   close-report and test egress flags, and --adopt-legacy-provider-key.
	                                   With --hotkey_seed_file and a hotkey wallet chain, every authenticated
	                                   operator gets the chain and a delegation to its head at start and hourly.
	--operators-url=<url>              The operator list (https, or http only for loopback); default %[3]s.
	                                   Only a list signed by the subnet owner's key is taken, never one older than
	                                   the list held. The last good copy is kept as operators.yml in the provider
	                                   state directory, and each operator's endpoints are pinned at first use.
	--operators-refresh=<duration>     How often --all-operators refetches the operator list, as a Go duration
	                                   of at least 1m; default 1h. Providers follow the list as it changes.
	--auto-register                    With --all-operators: sign in with the hotkey of --hotkey_seed_file to each
	                                   operator that has no jwt, creating the hotkey's network there at the first
	                                   sign-in; no chain transaction. New operator directories need a new provider
	                                   client, so every provider also gets --allow-client-registration.
	--operator=<domain>                auth: authenticate to this operator from the operator list and write its
	                                   jwt in operators/<domain> below the provider state directory.
	--valid_from_epoch=<e>             First settlement epoch in which a binding is active.
	--valid_to_epoch=<e>               Last settlement epoch in which a binding is active.
	--effective_epoch=<e>              Future epoch at which a fleet revocation takes effect.
	--relayer_key_file=<path>          EVM transaction relayer key; it receives no binding ownership.
	--mount_path=<path>                fleet storage request: the exact mount point of the filesystem holding the
	                                   state directory. On macOS the data volume is /System/Volumes/Data, so set
	                                   URNETWORK_STATE_DIR to the physical path below it.
	--filesystem_uuid=<uuid>           fleet storage request: that filesystem's uuid, in lowercase.
	--filesystem_type=<type>           fleet storage request: ext4, xfs or btrfs on Linux, apfs on macOS.
	--former-writers-stopped           fleet storage request: you state that nothing else writes these journal
	                                   directories and no other machine signs with this fleet's keys.
	--no-previous-owner-state          fleet storage request: you state that these signers have no earlier mainnet
	                                   fleet journal anywhere. A retained journal can't be prepared as new.
	--evidence=<text>                  fleet storage request: what you checked to say both; kept in the request files.
	--request=<path>                   fleet storage plan: the request file fleet storage request printed.
	--request-sha256=<hash>            fleet storage plan: its sha256: digest, as printed.
	--plan=<path>                      fleet storage apply: the plan file fleet storage plan printed.
	--plan-sha256=<hash>               fleet storage apply: its sha256: digest, as printed.
    --key_file=<key_file>            Path to a hex-encoded 32-byte secp256k1 EVM private key. When given,
                                     claim signs and submits the settlement-vault claim (via the
                                     sn/miner/onchain path) instead of only printing the calldata.
    --dry-run                        With --key_file / --relayer_key_file, stop at the eth_call preflight and
                                     send nothing; for fleet register the explicit dry run (the default).
                                     Without a key the claim command only verifies, so it has no effect.
    <key>                            Authentication key
    <proxy_user>                     SOCKS5 user
    <proxy_password>                 SOCKS5 password
    <key_address>                    SOCKS5 server as host:port, host:port:user:pass, host:port::, or key@host:port
    --proxy_file=<proxy_file>        A path to a file where each line contains on entry as host:port, host:port:user:pass, host:port::, or key@host:port.
                                     With provide/auth-provide it selects the file-backed proxy source that the
                                     running provider reads again on reload; also PROXY_FILE.
    --file=<file>                    Alias for --proxy_file (provide/auth-provide); with 'proxy paste', the input file.
    <url>                            A proxy list URL, for 'proxy add-source' and 'proxy remove-source'.
    <count>                          Max number of running proxies to keep, for 'proxy trim'. 0/off clears the cap.
    --match=<pattern>                Case-insensitive substring matched against proxy hosts (never port or
                                     credentials). Removes matches from the proxy list, proxy file, and URL
                                     cache, and excludes the pattern from future URL fetches. See 'proxy exclude'.
    <pattern>                        Host substring for 'proxy exclude' (add). With --remove, deletes the pattern.
                                     With no pattern, 'proxy exclude' lists the active patterns.
    --force                          With 'proxy refresh', bypass the 8-hour warmup protection gate.
    --preview                        With 'proxy trim' or 'proxy remove-dead', list what would change and write nothing.
    --remove                         With 'proxy exclude', delete the pattern instead of adding it.
    --auth-failures=<N>              With 'proxy remove-dead', also remove proxies with at least N auth failures
                                     per day of uptime.
    --source=<source>                With 'proxy remove-dead', only consider proxies from this source: url, file, or internal.
    --proxy_url=<proxy_url>          Fetch SOCKS5 proxies from this URL (repeatable). Also --url / --URL / PROXY_URL (comma-separated).
                                     List lines are host:port, host:port:user:pass, socks5://host:port or socks5://user:pass@host:port.
    --proxy_url_refresh=<dur>        How often to re-fetch the --proxy_url sources and add new entries (default 1h).
                                     Also PROXY_URL_REFRESH. Minimum 10s.
    --proxy_url_max=<n>              Cap on total proxies sourced from --proxy_url (default 500). 0 = unlimited.
                                     Also PROXY_URL_MAX.
    --proxy_dead_cleanup_scope=<scope>  Automatic dead-proxy cleanup scope: none, url, or all (default url).
                                     Also PROXY_DEAD_CLEANUP_SCOPE.
    --proxy_dead_cleanup_interval=<dur>  How often automatic cleanup runs, when the scope is not none
                                     (default 6h). Also PROXY_DEAD_CLEANUP_INTERVAL. Minimum 1m.
    <state>                          Direct IP providing state: on | off | status. If omitted, reports current state.
    -n <lines>                       Number of lines to show from the end of the log [default: 0].`,
		DefaultApiUrl,
		DefaultConnectUrl,
		operatorlist.DefaultUrl,
	)
}

// parseLegacyImportBudget returns the total proving budget of the automatic
// 3.23-fix identity import: --legacy-import-budget when given, else
// URNETWORK_LEGACY_IMPORT_BUDGET, else 0 (the package default, 5m). A
// malformed value is refused at parse time, like --max-memory: an operator
// who asked for a specific bound must not silently get another.
func parseLegacyImportBudget(opts docopt.Opts) (time.Duration, error) {
	source := "--legacy-import-budget"
	value, _ := opts.String(source)
	if strings.TrimSpace(value) == "" {
		source = "URNETWORK_LEGACY_IMPORT_BUDGET"
		value = strings.TrimSpace(os.Getenv(source))
	}
	if value == "" {
		return 0, nil
	}
	budget, err := time.ParseDuration(value)
	if err != nil || budget <= 0 {
		return 0, fmt.Errorf("%s=%s is not a positive duration, for example 5m", source, value)
	}
	return budget, nil
}

// Run is the miner CLI entry point (the executable lives at cli/miner). It takes
// the argument slice (os.Args[1:]) so it can be driven from tests. The miner is
// the subnet's provider: it runs the provide/proxy/auth flows plus the on-chain
// wallet / claim / fleet actions (formerly connect/provider).
func Run(args []string) {
	defer recoverCliPanic(args, os.Stderr)
	if code, done := minerServiceRun(args); done {
		os.Exit(code)
	}
	typed := args
	args, done, code := cliFront(args, os.Stdout, os.Stderr)
	if done {
		os.Exit(code)
	}
	// docopt alone would answer these with the whole usage text
	if err := operatorArgsError(args); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	args, degradedDuration := liftDegradedDuration(args)
	opts, err := cliParser(args, typed, os.Stdout, os.Stderr).ParseArgs(mainUsage(), args, RequireVersion())

	if err != nil {
		panic(err)
	}
	restoreDegradedDuration(opts, degradedDuration)
	initTlsHelloForCommand()
	// every command that dials the platform checks its servers as the setting
	// says, so this comes before the first strategy
	initPlatformAuthForCommand(commandPlatformUrls(opts))
	providing, _ := opts.Bool("provide")
	authProviding, _ := opts.Bool("auth-provide")
	if providing || authProviding {
		path, _ := opts.String("--whole-work-capture")
		digest, _ := opts.String("--whole-work-capture-sha256")
		required, _ := opts.Bool("--require-whole-work-capture")
		profile, err := ReadProviderWorkCaptureProfile(context.Background(), path, digest, required)
		allowRegistration, _ := opts.Bool("--allow-client-registration")
		if err != nil || profile != nil && allowRegistration {
			// Complete-profile refusal precedes auth-provide authentication and
			// the optional startup wallet write as well as provider allocation.
			fmt.Fprintln(os.Stderr, "whole-work launch requires its reviewed profile, original provider identity and private outbox; no provider started")
			os.Exit(1)
		}
		contractPath, _ := opts.String("--original-contract-capture")
		contractDigest, _ := opts.String("--original-contract-capture-sha256")
		contractRequired, _ := opts.Bool("--require-original-contract-capture")
		contractProfile, err := ReadProviderContractCaptureProfile(context.Background(), contractPath, contractDigest, contractRequired)
		if err != nil || contractProfile != nil && allowRegistration {
			fmt.Fprintln(os.Stderr, "original contract launch requires its approved source profile and retained provider identity; no provider started")
			os.Exit(1)
		}
		// Host limits are graded once, before any provider starts. A node with
		// a file-descriptor ceiling too low for its sockets, or a conntrack
		// table too small for them, looks healthy until it silently stops
		// accepting clients. The check only reads, never exits, and reports
		// nothing on a tuned host (system_audit.go).
		startStartupHostAudit()
	}

	// docopt sets one flag per word, so a longer command that reuses a word sets
	// that word's flag too: service status, fleet status and wallet hotkey
	// status all set "status". A command group named on the line keeps its own
	// subcommand, and only the rest reach the front commands below.
	group := false
	for _, owner := range []string{"fleet", "wallet"} {
		if chosen, _ := opts.Bool(owner); chosen {
			group = true
		}
	}
	for _, command := range []struct {
		name string
		run  func(docopt.Opts, io.Writer, io.Writer) int
	}{
		// service first: its subcommands reuse the words status and start
		{"service", serviceCmd},
		{"setup", setupCmd},
		{"status", func(opts docopt.Opts, stdout io.Writer, _ io.Writer) int { return statusCmd(opts, stdout) }},
		{"doctor", func(opts docopt.Opts, stdout io.Writer, _ io.Writer) int { return doctorCmd(opts, stdout) }},
		{"update", updateCmd},
	} {
		if chosen, _ := opts.Bool(command.name); chosen && !group {
			os.Exit(command.run(opts, os.Stdout, os.Stderr))
		}
	}

	if proxy, _ := opts.Bool("proxy"); proxy {
		if auth, _ := opts.Bool("auth"); auth {
			if add, _ := opts.Bool("add"); add {
				exitOnProxyError("proxy auth add", proxyAuthAdd(opts))
			} else if remove, _ := opts.Bool("remove"); remove {
				exitOnProxyError("proxy auth remove", proxyAuthRemove(opts))
			}
		} else if addSource, _ := opts.Bool("add-source"); addSource {
			proxyAddSource(opts)
		} else if paste, _ := opts.Bool("paste"); paste {
			proxyPaste(opts)
		} else if removeSource, _ := opts.Bool("remove-source"); removeSource {
			proxyRemoveSource(opts)
		} else if exclude, _ := opts.Bool("exclude"); exclude {
			proxyExclude(opts)
		} else if add, _ := opts.Bool("add"); add {
			exitOnProxyError("proxy add", proxyAdd(opts))
		} else if removeDead, _ := opts.Bool("remove-dead"); removeDead {
			proxyRemoveDead(opts)
		} else if remove, _ := opts.Bool("remove"); remove {
			exitOnProxyError("proxy remove", proxyRemove(opts))
		} else if clear, _ := opts.Bool("clear"); clear {
			proxyClear(opts)
		} else if refresh, _ := opts.Bool("refresh"); refresh {
			proxyRefresh(opts)
		} else if activity, _ := opts.Bool("activity"); activity {
			proxyActivity()
		} else if summary, _ := opts.Bool("summary"); summary {
			proxySummary()
		} else if trim, _ := opts.Bool("trim"); trim {
			proxyTrim(opts)
		}
	} else if wallet, _ := opts.Bool("wallet"); wallet {
		if hotkey, _ := opts.Bool("hotkey"); hotkey {
			hotkeyWalletCmd(opts)
		} else if set, _ := opts.Bool("set"); set {
			walletSet(opts)
		} else if challenge, _ := opts.Bool("challenge"); challenge {
			walletChallenge(opts)
		} else if sign, _ := opts.Bool("sign"); sign {
			walletSign(opts)
		} else if status, _ := opts.Bool("status"); status {
			walletStatus(opts)
		}
	} else if snStatus, _ := opts.Bool("sn-status"); snStatus {
		snStatusCmd(opts)
	} else if headStatus, _ := opts.Bool("head-status"); headStatus {
		os.Exit(headStatusCmd(opts, os.Stdout))
	} else if claim_, _ := opts.Bool("claim"); claim_ {
		claim(opts)
	} else if claimDaemon, _ := opts.Bool("claim-daemon"); claimDaemon {
		if err := runClaimDaemon(minerStorageContext(context.Background(), opts), fleetOpt(opts, "--config")); err != nil {
			fmt.Fprintf(os.Stderr, "claim-daemon: %v\n", err)
			os.Exit(1)
		}
	} else if claimDaemonV2, _ := opts.Bool("claim-daemon-v2"); claimDaemonV2 {
		if err := runClaimDaemonV2Command(minerStorageContext(context.Background(), opts), opts); err != nil {
			fmt.Fprintf(os.Stderr, "claim-daemon-v2: %v\n", err)
			os.Exit(1)
		}
	} else if fleet_, _ := opts.Bool("fleet"); fleet_ {
		// a refusal is an answer, not a crash: its message and exit 1, whatever
		// stderr is. As a panic it became a stack trace off a terminal
		if err := fleetCommand(opts); err != nil {
			writeCliError(os.Stderr, err.Error())
			os.Exit(1)
		}
	} else if auth_, _ := opts.Bool("auth"); auth_ {
		if _, err := opts.String("--operator"); err == nil {
			operatorAuthCmd(opts)
		} else {
			if err := auth(opts); err != nil {
				fmt.Printf("%s\n", err)
				os.Exit(1)
			}
		}
	} else if provide_, _ := opts.Bool("provide"); provide_ {
		if allOperators, _ := opts.Bool("--all-operators"); allOperators {
			provideAllOperatorsCmd(opts)
		} else {
			provideWith(opts, 0 < len(typed) && typed[0] == "start")
		}
	} else if authProvide, _ := opts.Bool("auth-provide"); authProvide {
		if err := auth(opts); err != nil {
			fmt.Printf("%s\n", err)
			os.Exit(1)
		}
		provide(opts)
	} else if logs, _ := opts.Bool("logs"); logs {
		providerLogs(opts)
	} else if printNetworkId, _ := opts.Bool("print-network-id"); printNetworkId {
		printNetworkIdCmd(opts)
	} else if chooseNetwork, _ := opts.Bool("choose_network"); chooseNetwork {
		if err := chooseNetworkCmd(opts); err != nil {
			fmt.Printf("%s\n", err)
			os.Exit(1)
		}
	} else if direct_, _ := opts.Bool("direct"); direct_ {
		cmdDirect(opts)
	} else if operators, _ := opts.Bool("operators"); operators {
		operatorsCmd(opts)
	}
}

// Authentication shares the selected state directory with provider startup and claims.
// A custody refusal is the host's directory, not an invariant: it is returned
// as a command failure with the store's own actionable message.
func auth(opts docopt.Opts) error {
	jwtPath, err := providerStatePath("jwt")
	if err != nil {
		panic(err)
	}
	if !confirmJwtOverwrite(opts, jwtPath) {
		return nil
	}

	apiUrl, err := resolveApiUrl(opts)
	if err != nil {
		return fmt.Errorf("network config error: %s", err)
	}

	// auth is short lived: only an explicit --max-memory sizes it
	maxMemory, err := parseProviderMaxMemory(opts)
	if err != nil {
		return err
	}
	applyProviderProcessMemory(newProviderAuthMemoryPlan(maxMemory))

	event := connect.NewEventWithContext(context.Background())
	event.SetOnSignals(syscall.SIGINT, syscall.SIGQUIT, syscall.SIGTERM)

	ctx, cancel := context.WithCancel(event.Ctx())
	defer cancel()

	byJwt, err := networkLogin(ctx, opts, apiUrl, terminalLoginPrompts())
	if err != nil {
		// a rejected code or an unreachable API is an answer, not a crash
		return fmt.Errorf("sign-in failed: %w", err)
	}
	if byJwt != "" {
		if err := clientauth.WriteNetworkTokenWithContext(ctx, jwtPath, byJwt); err != nil {
			return fmt.Errorf("network token was not written: %w", err)
		}
		fmt.Printf("Jwt written to %s\n", jwtPath)
		if cliIsTerminal(os.Stdout) {
			signIn := readMinerSignIn()
			if signIn.networkName != "" {
				fmt.Printf("Signed in to network %q.\n", signIn.networkName)
			}
			fmt.Println("Next: provider start")
		}
	}
	return nil
}

// Without -f, an existing jwt is replaced only when the user answers y.
func confirmJwtOverwrite(opts docopt.Opts, jwtPath string) bool {
	if _, err := os.Stat(jwtPath); errors.Is(err, os.ErrNotExist) {
		return true
	}
	if force, _ := opts.Bool("-f"); force {
		return true
	}
	fmt.Printf("%s exists. Overwrite? [yN]\n", jwtPath)
	reader := bufio.NewReader(os.Stdin)
	confirm, _ := reader.ReadString('\n')
	return strings.ToLower(strings.TrimSpace(confirm)) == "y"
}

// Reads what the command line left out of a login. Tests replace the terminal.
type loginPrompts struct {
	password func() (string, error)
	authCode func() (string, error)
}

// contractProxyDescription labels the path a contract ran on. The miner has no
// proxy index, so the slot index and the address carry the same information the
// relay's proxy[i] label did, and the direct slot says so.
func contractProxyDescription(slot uint64, proxyAddr string) string {
	if proxyAddr == "" {
		return "proxy[0] (direct)"
	}
	return fmt.Sprintf("proxy[%d] (%s)", slot, redactedProxyAddress(proxyAddr))
}

func terminalLoginPrompts() loginPrompts {
	stdin := int(syscall.Stdin)
	return loginPrompts{
		password: func() (string, error) {
			fmt.Print("Enter password: ")
			passwordBytes, err := readHiddenInterruptible(stdin)
			if err != nil {
				return "", err
			}
			fmt.Printf("\n")
			return string(passwordBytes), nil
		},
		authCode: func() (string, error) {
			return readAuthCode(os.Stdin, os.Stdout, term.IsTerminal(stdin), func() ([]byte, error) {
				return readHiddenInterruptible(stdin)
			})
		},
	}
}

// The network jwt from a user and password, or else from an auth code,
// prompting for the password or code when the command line has none.
func networkLogin(ctx context.Context, opts docopt.Opts, apiUrl string, prompts loginPrompts) (string, error) {
	// a command runs outside the provider: it never uses a relay, so when the
	// platform gives no answer it prints the steps to try instead
	ctx, lookupFailed := connect.WithPlatformLookupReport(ctx)
	clientStrategy := connect.NewClientStrategyWithDefaults(ctx)
	defer clientStrategy.Close()
	api := sdk.NewApi(ctx, clientStrategy, apiUrl)
	defer func() {
		_ = api.CloseAndWait(context.Background())
	}()

	if userAuth, err := opts.String("--user_auth"); err == nil {
		// an absent --password is not a string, so it prompts too
		password, err := opts.String("--password")
		if err != nil || password == "" {
			password, err = prompts.password()
			if err != nil {
				return "", err
			}
		}
		loginResult, err := api.AuthLoginWithPasswordSyncWithContext(ctx, &sdk.AuthLoginWithPasswordArgs{
			UserAuth: userAuth,
			Password: password,
		})
		if err != nil {
			printAuthSteps(os.Stderr, err, lookupFailed())
			return "", err
		}
		if loginResult.Error != nil {
			return "", fmt.Errorf("%s", loginResult.Error.Message)
		}
		if loginResult.VerificationRequired != nil {
			return "", fmt.Errorf("Verification required for %s. Use the app or web to complete account setup.", loginResult.VerificationRequired.UserAuth)
		}
		if loginResult.Network == nil {
			return "", errors.New("login returned no network")
		}
		return loginResult.Network.ByJwt, nil
	}

	authCode, _ := opts.String("<auth_code>")
	if authCode == "" {
		var err error
		authCode, err = prompts.authCode()
		if err != nil {
			return "", err
		}
	}
	authCodeLoginResult, err := api.AuthCodeLoginSyncWithContext(ctx, &sdk.AuthCodeLoginArgs{
		AuthCode: authCode,
	})
	if err != nil {
		printAuthSteps(os.Stderr, err, lookupFailed())
		return "", err
	}
	if authCodeLoginResult.Error != nil {
		return "", fmt.Errorf("%s", authCodeLoginResult.Error.Message)
	}
	return authCodeLoginResult.Jwt, nil
}

// testEgressDialContext returns the narrow source-bind seam used by
// sim-testnet to run several independently attributable provider exits on one
// Linux host. Requiring an IPv4 loopback address makes the flag incapable of
// selecting a production interface or exporting traffic outside the host.
func testEgressDialContext(opts docopt.Opts) (*connect.DialContextSettings, error) {
	raw, err := opts.String("--test-egress-source-ip")
	if err != nil || strings.TrimSpace(raw) == "" {
		return nil, nil
	}
	settings, err := testEgressDialContextForIP(raw)
	if err != nil {
		return nil, fmt.Errorf("--test-egress-source-ip must be an IPv4 loopback address")
	}
	return settings, nil
}

// applyProviderMemoryTarget installs one provider's device target (see
// newProviderMemoryPlan). A nonpositive target deliberately preserves the
// SDK's positive per-device default: replacing it with zero would make
// unrelated SOCKS-backed providers share Connect's process-wide transport
// budget.
func applyProviderMemoryTarget(
	settings *sdk.DeviceLocalSettings,
	deviceMemoryTargetByteCount connect.ByteCount,
) {
	if deviceMemoryTargetByteCount <= 0 {
		return
	}
	settings.MemoryTargetByteCount = sdk.ByteCount(deviceMemoryTargetByteCount)
}

func provide(opts docopt.Opts) {
	provideWith(opts, false)
}

// provideWith is provide, or provider start when start is set: start asks
// before registering a new device and, in a terminal, reports in plain lines.
func provideWith(opts docopt.Opts, start bool) {
	// Pet systemd's watchdog before anything can block. A unit that sets
	// WatchdogSec= kills a service that never checks in, so without this a
	// healthy provider is restarted at every interval (Result=timeout).
	startSystemdWatchdog()
	if !providePreflight(opts, start, os.Stdin, os.Stdout, os.Stderr) {
		os.Exit(minerExitNeedsSetup)
	}
	// SIGUSR1 goroutine dump (goroutine_dump.go): a stuck provider can be
	// diagnosed even when the control socket and pprof are unavailable.
	defer startGoroutineDumpSignal(os.Stderr)()
	var ui *startTerminalUi
	if start && cliIsTerminal(os.Stdout) && cliIsTerminal(os.Stderr) && cliVerbosity(os.Args[1:]) == 0 && os.Getenv("PROVIDER_DEBUG") == "" {
		ui = newStartTerminalUi(os.Stdout)
	}
	var out io.Writer = os.Stdout
	if ui != nil {
		out = ui
	}
	port, _ := opts.Int("--port")

	apiUrl, err := resolveApiUrl(opts)
	if err != nil {
		fmt.Printf("network config error: %s\n", err)
		os.Exit(1)
	}

	connectUrl, err := resolveConnectUrl(opts)
	if err != nil {
		fmt.Printf("network config error: %s\n", err)
		os.Exit(1)
	}
	// A bad option value ends the command here, before any provider state is
	// touched.
	testEgressDialer, err := testEgressDialContext(opts)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	maxMemory, err := parseProviderMaxMemory(opts)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	legacyImportBudget, err := parseLegacyImportBudget(opts)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}

	// HotSwap candidate: a child spawned by a handoff inherits the parent's
	// IPC channel (fd 3 on Unix, the named pipe in the environment on Windows).
	// It runs its pre-flight here, before any provider state is touched, and
	// announces READY only once the account token and the API host check out;
	// the parent answers TAKEOVER when it is ready to yield. A failed
	// pre-flight exits 2 so a supervisor restart is the visible outcome rather
	// than a second provider starting while the parent still holds the
	// identities.
	hotSwapIPC, isHotSwapCandidate := getHotSwapChildIPC()
	if isHotSwapCandidate {
		if err := runHotSwapChildHandshake(hotSwapIPC, opts, apiUrl); err != nil {
			fmt.Fprintf(os.Stderr, "[hotswap] candidate pre-flight failed: %s\n", err)
			hotSwapIPC.Close()
			if errors.Is(err, errProviderStoreNewer) {
				os.Exit(providerStartupRefusedExitCode)
			}
			os.Exit(2)
		}
	}

	ctx, stopSignals := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGQUIT, syscall.SIGTERM)
	defer stopSignals()
	// on Windows, the service's supervisor asks through an inherited event
	ctx, stopService := minerServiceStopContext(ctx)
	defer stopService()

	// A hot swap execs in place: the pid survives and the previous image's
	// proxy.lock would read as held-by-a-live-holder, blocking every lock
	// consumer until the max age ages it out. Clear it before the manager
	// loops or any command can take the lock.
	cleanStaleSelfProxyLock()
	// The manager owns the desired proxy set (the legacy <state>/proxy config
	// plus any URL-sourced cache) and keeps the state current while the
	// providers run.
	// The baseline recorder writes its start mark when the manager starts, so a
	// persisted `set baseline off` has to be in force before then. This is a
	// read-only peek at the same file the full load below uses, so the queued
	// overrides and the load's error reporting stay exactly as they were.
	applyPersistedBaselineFlag()

	proxyManager := newProxyManager(proxyManagerConfigFromOpts(opts, apiUrl))
	allProxySettings, _, err := proxyManager.start(ctx)
	if err != nil {
		fmt.Fprintf(os.Stderr, "proxy state error: %s\n", err)
		os.Exit(1)
	}
	// The direct slot is part of the run, not a fallback for a run with no
	// proxies: it carries the host's own egress and it is the only slot that can
	// hold the extender role. See withDirectSlot.
	allProxySettings = withDirectSlot(allProxySettings, isDirectEnabled())
	// Registered BEFORE proxyManager.stop() on purpose: defers run LIFO, so
	// this final drain runs AFTER the manager's loops have quiesced. A reload
	// or trim evaluation inside desired()→noteTrimSelection while the manager
	// is stopping queues a line after the flusher's own ctx.Done drain has
	// already returned, and the startup drain below is long past; registering
	// the drain after the stop defer would run it first and lose that line.
	defer writeDeferredCrit()
	defer proxyManager.stop()
	// The manager's desired() read is side-effect free, so the h3 ranking over
	// what this run serves is noted here, on the apply path: it must be in
	// place before any identity below builds its transport, and a count set
	// later ranks this real set instead of an empty one. No relauncher is
	// published yet, so nothing is restarted: this is the startup half.
	applyH3CandidateSet(allProxySettings, resolveH3Mode(globalControlState, currentProxyResolution()))
	// Startup holds no reload lock, so any critical-log line the cap lookup
	// queued (an unparseable proxy_trim) is written straight away here rather
	// than waiting for a reload that may be hours away.
	writeDeferredCrit()
	// Lines queued AFTER startup have no other consumer: the control socket's
	// oom-cap apply and every reload that calls noteTrimSelection can queue
	// one, and the startup drain above runs only once. Flush on a cadence and
	// once when ctx ends; the deferred drain registered before
	// proxyManager.stop() above covers whatever the manager queues while it
	// is stopping.
	go runDeferredCritFlusher(ctx, deferredCritFlushInterval)
	providerCount := len(allProxySettings)
	if providerCount == 0 {
		providerCount = 1
	}

	// sized per provider (provider_memory.go); an absent --max-memory has no
	// ceiling: the target is derived from the host memory
	memoryPlan := newProviderMemoryPlan(
		maxMemory,
		hostMemoryByteCount(),
		providerCount,
	)
	applyProviderProcessMemory(memoryPlan)
	// v33's pool auto-size runs before any provider is built; see
	// applyPoolAutoSize for the pinned-connect adaptation.
	applyPoolAutoSize(maxMemory)

	applyProvideSwitches(opts)
	explicitClientRegistration := providerClientRegistrationAllowed(opts)
	allowClientRegistration := explicitClientRegistration
	adoptLegacyProviderKey, _ := opts.Bool("--adopt-legacy-provider-key")
	noLegacyImport, _ := opts.Bool("--no-legacy-import")
	// internal: an operator child of provide --all-operators --auto-register
	quarantineRejectedSignIn, _ := opts.Bool("--quarantine-rejected-sign-in")
	domainPath, _ := opts.String("--close-report-domain")
	domainHash, domainErr := ReadProviderCloseReportDomain(domainPath)
	if domainErr != nil {
		fmt.Fprintf(os.Stderr, "signed close evidence unavailable: %v\n", domainErr)
	}
	settings := providerRunSettings{apiUrl: apiUrl, connectUrl: connectUrl, port: port, proxySettings: allProxySettings, proxySourceOf: proxyManager.proxySourceOf(), memoryPlan: memoryPlan, maxMemory: maxMemory, testEgressDialer: testEgressDialer, allowClientRegistration: allowClientRegistration, explicitClientRegistration: explicitClientRegistration, adoptLegacyProviderKey: adoptLegacyProviderKey, noLegacyImport: noLegacyImport, legacyImportBudget: legacyImportBudget, quarantineRejectedSignIn: quarantineRejectedSignIn, identityRecovery: newIdentityRecovery(), hotSwapIPC: hotSwapIPC, hotSwapCandidate: isHotSwapCandidate, opts: opts}
	settings.identityRecovery.noReplace = adoptLegacyProviderKey
	settings.noFleetAutoSign, _ = opts.Bool("--no-fleet-auto-sign")
	// Exit DNS check (exit_dns.go) and finding log for the running miner.
	settings.exitDnsCheck = defaultMinerExitDnsCheckSettings()
	settings.findingLog = os.Stderr
	settings.wallet, _ = opts.String("--wallet")
	if settings.wallet != "" {
		settings.walletProof, err = snWalletProofFromOpts(opts)
		if err != nil {
			fmt.Fprintf(os.Stderr, "subnet wallet not set: %v; continuing to provide\n", err)
			settings.wallet = ""
		}
	} else if misuse := snProvideWalletMisuse(opts); misuse != "" {
		fmt.Fprintln(os.Stderr, misuse)
	}
	settings.closeReportDomainHash = domainHash
	settings.workCapturePath, _ = opts.String("--whole-work-capture")
	settings.workCaptureSha256, _ = opts.String("--whole-work-capture-sha256")
	settings.requireWorkCapture, _ = opts.Bool("--require-whole-work-capture")
	settings.contractCapturePath, _ = opts.String("--original-contract-capture")
	settings.contractCaptureSha256, _ = opts.String("--original-contract-capture-sha256")
	settings.requireContractCapture, _ = opts.Bool("--require-original-contract-capture")
	// The startup disk audit is bounded (256 MiB and 3 s) and runs in its own
	// goroutine, so startup never waits for it. It writes disk-bench.json into
	// the state dir, which is what the metrics seam reports on the next scrape;
	// nothing on this path reads the result back.
	startStartupDiskAudit()
	// A complete-profile launch must report refusal to its supervisor, and a
	// child that set its rejected network sign-in aside says so by its exit
	// code. The owned run has joined every child before this exit decision.
	settings.shutdownRequested = &atomic.Bool{}
	if ui != nil {
		ui.begin()
	}
	err = settings.run(ctx, out)
	shutdownRequested := settings.shutdownRequested.Load()
	if ui != nil {
		ui.finish(err, ctx.Err() != nil || shutdownRequested)
	}
	if code, ok := providerRunExitCode(err); ok {
		stopSignals()
		// A refused or quarantined startup is a fatal exit: the process is
		// about to disappear with the evidence of what the run saw. The
		// bundle is bounded and best effort, and cannot change the code. A
		// shutdown timeout already wrote its bundle before the defers ran.
		if !errors.Is(err, errProviderShutdownTimeout) {
			captureIncidentBundle(incidentTriggerFatal, fmt.Sprintf("exit %d: %v", code, err), nil)
		}
		if errors.Is(err, errProviderStartupRefused) {
			// The documented startup_recovery_required JSON is emitted by the
			// run, but its diagnostic stream is best effort (a redirected
			// regular-file stdout refuses it). Name the refusal on stderr too:
			// a refused startup that leaves no trace reads as a clean exit.
			fmt.Fprintf(os.Stderr, "provider startup refused: %v\n", err)
			if hint := registrationRefusalHint(err); hint != "" {
				fmt.Fprintln(os.Stderr, hint)
			}
		}
		exitProviderRun(code)
		// The exit seam only returns under test.
		return
	}
	if err != nil && ctx.Err() == nil && (settings.requireWorkCapture || settings.workCapturePath != "" || settings.workCaptureSha256 != "" || settings.requireContractCapture || settings.contractCapturePath != "" || settings.contractCaptureSha256 != "") {
		stopSignals()
		captureIncidentBundle(incidentTriggerFatal, "capture launch refused: "+err.Error(), nil)
		fmt.Fprintln(os.Stderr, "provider original capture launch refused; restore approved profiles, retained identity and prepared custody")
		exitProviderRun(1)
		return
	}
	if code, ok := providerRunFailureExitCode(ctx, shutdownRequested); ok {
		// Every end of the run that nobody asked for is a failure, with or
		// without an error: a slot that a reload started reports its error to
		// the log only. A service unit runs provide with Restart=on-failure,
		// so exiting 0 leaves the miner stopped; start already told its
		// service this way.
		stopSignals()
		if err == nil {
			fmt.Fprintf(os.Stderr, "provider stopped without a stop request; exiting %d so the service restarts it\n", code)
			critLog("SHUTDOWN: the run ended without a stop request; exiting %d", code)
		}
		exitProviderRun(code)
		return
	}
}

// Explicit registration also permits deliberate retained-key rotation. A
// separate custody check permits self-registration for a signed-in directory
// without provider history; it does not grant rotation authority.
func providerClientRegistrationAllowed(opts docopt.Opts) bool {
	if allow, _ := opts.Bool("--allow-client-registration"); allow {
		return true
	}
	return clientRegistrationEnvAllowed(os.Getenv("ALLOW_CLIENT_REGISTRATION"))
}

// ALLOW_CLIENT_REGISTRATION is parsed in docker/miner/provider_env.sh, which
// turns Y into the flag and deliberately leaves `auto` (the image default) as
// a bare environment value, so the gate reads the same spellings here. `auto`
// permits: shipping it is our statement that a container registers. Unset,
// empty, false-like and unrecognised values refuse (the shell rejects an
// unrecognised value at startup, so refusing is the matching fail-closed).
func clientRegistrationEnvAllowed(value string) bool {
	switch strings.ToLower(strings.TrimSpace(value)) {
	case "1", "true", "yes", "y", "on", "auto":
		return true
	}
	return false
}

// replayStartupControlSettings applies the process-state control settings that
// must be in force before any provider builds its transport. Normal startup
// calls it after loadControlState and mergePendingOverridesAtStartup; a hot
// swap successor calls it again after reloading the state the parent may have
// changed while the candidate was taking over.
func (self providerRunSettings) replayStartupControlSettings(controlState *controlState) {
	_ = applyControlLiveSideEffect("tls_hello", onOffLabel(resolveTlsHelloChrome(controlState)))
	_ = applyControlLiveSideEffect("platform_auth", resolvePlatformAuth(controlState))
	// The backup DoH servers are process state in the pinned connect and are
	// on by default. The persisted value is replayed before any provider
	// starts a lookup, so an off applies to the first lookup after a restart.
	replayDnsBackupAtStartup(controlState)
	applyConnectionPolicy(controlState, self.hotSwapCandidate)
	// The profile tiers' Go runtime knobs (profiles/memory, PM-04) and the
	// once-per-start resource check are one ordered step
	// (applyStartupMemoryTuning). That step replays a persisted
	// `set gomemlimit` and `set gogc` first, so the operator's pins survive a
	// restart and the tiers skip their defaults for them (the provider's
	// applyPersistedRuntimeTuning, in the miner's order: after the memory plan
	// and the control-state load, before applyProfileProcessTuning). The check
	// then reads the soft limit actually in force, and runs before the launch
	// loop with the pool size this start opens (`proxy trim` already applied).
	// Warnings only: nothing here changes a limit or refuses a start.
	applyStartupMemoryTuning(self.maxMemory, len(self.proxySettings))
	// Apply the resolved h3 setting once, before any provider builds its
	// transport, so a later live change compares against the mode the running
	// identities were actually built with (the v33 startup replay). The proxy
	// resolution is still Pending here; a settled direct-only node picks its
	// default up on the first settle (see h3_direct_default.go).
	replayH3ModeAtStartup(controlState)
	// The measured-cost preference is a live-applied key, so its persisted
	// value has to be replayed here or a restart loses it and the scheduler
	// (smart_dialer_scheduler.go) starts with no preference to feed.
	replaySmartDialerAtStartup(controlState)
	// The p2p source controls are process state in the pinned connect, so a
	// restart resets them to the library defaults unless the persisted values
	// are replayed before any provider builds a transport.
	replayP2PSourcePolicyAtStartup(controlState)
	// The log level is process state in connect, so a restart returns to
	// normal unless the persisted level is replayed before anything logs.
	replayLogLevelAtStartup(controlState)
}

// Each invocation owns its output, status server and provider children. The
// finite CLI setup above retains its existing output and validation behavior.
func (self providerRunSettings) run(parent context.Context, writer io.Writer) (returnErr error) {
	output, err := newProviderDiagnostics(parent, writer)
	if err != nil {
		return err
	}
	hooks, _ := parent.Value(providerDiagnosticHooksKey{}).(providerDiagnosticHooks)
	defer func() {
		closeErr := output.close()
		returnErr = errors.Join(returnErr, closeErr)
		if hooks.afterClose != nil {
			hooks.afterClose(output, closeErr)
		}
	}()
	if hooks.afterCreate != nil {
		hooks.afterCreate(output)
	}
	ctx, rawCancel := context.WithCancel(parent)
	ctx = withHotSwapStop(ctx, parent, self.shutdownRequested)
	go runSystemdProxyStatus(ctx)
	// Measure what this host can reach, off the critical path. The activation
	// budget charges a pass for the posts it will really spend, so a host
	// without IPv6 must not be charged for a second family it cannot use.
	go superviseLoop(ctx, newLoopRef("host_capability"), func() { watchHostCapability(ctx) }, nil)
	// joined before run returns: the recorder writes its last history on stop
	vitalsDone := make(chan struct{})
	go func() {
		defer close(vitalsDone)
		superviseLoop(ctx, newLoopRef("vitals"), func() { runVitals(ctx) }, nil)
	}()
	defer func() {
		rawCancel()
		flushClientLimitLogOnExit(5 * time.Second)
		// a stalled state disk must not hold up shutdown
		select {
		case <-vitalsDone:
		case <-time.After(5 * time.Second):
		}
	}()
	// Record what first cancelled the run for the SIGNAL line in events.log:
	// whichever caller cancels first (signal handler goroutine, control-socket
	// shutdown, quarantine, or a failed worker) leaves its stack, the same
	// first-canceller record the v33 provider keeps in provideSetupSignals.
	cancelSource := &runCancelSource{}
	cancel := func() {
		cancelSource.record()
		rawCancel()
	}
	defer cancel()
	// The retention event writer is process-wide and started lazily from the
	// ingest path, so it cannot take this context as an argument. Register it
	// here, before any provider is built: a cancelled run then ends the
	// writer's supervisor, which is what closes its done channel — otherwise a
	// panicking writer would sit in the supervisor's backoff while shutdown or
	// the hotswap drain waits for it.
	setRetentionEventRunContext(ctx)
	// The control surface's run state: start time, the previous run's marker
	// (restart reason and version), and a clean-exit marker for the next
	// start. Declared before the child machinery so a clean return marks the
	// run; a crash or kill leaves no marker, which reads as "unclean".
	beginControlRun(time.Now())
	drainTimedOut := false
	defer func() {
		// A run that returns a non-nil error skips finishControlRun below; the
		// caller then leaves through os.Exit, which skips whatever the caller
		// deferred. Write the counts here, bounded, so the failures of a run
		// that is already dying are recorded instead of disappearing with it.
		// On a clean return this is a no-op: finishControlRun flushes the same
		// store a few lines later.
		flushPersistentErrorsAtExit()
		// A refusal decided during shutdown is kept before the process ends.
		waitExtenderRefusalsDurable("shutdown")
		// A run that ends on its own leaves no clean-exit marker, the same as
		// a crash: the process exits non-zero (providerRunFailureExitCode).
		requested := self.shutdownRequested != nil && self.shutdownRequested.Load()
		unasked := self.shutdownRequested != nil && parent.Err() == nil && !requested && !hotSwapDrainStarted()
		asked := parent.Err() != nil || requested || hotSwapDrainStarted()
		if runStoppedCleanly(returnErr, asked, unasked, drainTimedOut) {
			finishControlRun("clean")
			// events.log keeps the clean shutdown across a reboot that wipes
			// /dev/shm; the line matches the v33 provide teardown.
			critLogBounded(exitLogWait, "PROVIDER EXIT: normal shutdown (code=0)")
		}
	}()
	// A store that opens with a newer stamp refuses the start; one that cannot
	// be opened degrades it. A hotswap candidate cannot open the store while the
	// parent holds the lock, so it judged the parent's stamp before READY.
	if !self.hotSwapCandidate {
		if err := providerStartupStoreVerdict(ctx); err != nil {
			return err
		}
		initializeLifetimeStores()
	}
	if err := configureExtenderPrivate(); err != nil {
		output.observe(providerStartupRecoveryRequired, 0, false, err, 0, nil)
		return err
	}
	// Refusing an oversized list would end every start the same way, so the
	// run keeps what fits and serves.
	var overBound int
	var slotIdentities providerSlotIdentities
	self.proxySettings, slotIdentities, overBound = limitProviderSlots(self.proxySettings, self.proxySourceOf, protocol.MaxProviderProgressMembers)
	if 0 < overBound {
		importantLogf("[provider] WARNING: more than %d slots are configured. %d are left out of this start (URL proxies first); a later proxy reload may add them. Trim the proxy list to choose which run.\n", protocol.MaxProviderProgressMembers, overBound)
	}
	if err := validateProviderRegistrationSlots(self.proxySettings); err != nil {
		output.observe(providerStartupRecoveryRequired, 0, false, err, 0, nil)
		return startupRefusal(ctx, err)
	}
	providers := self.proxySettings
	if len(providers) == 0 {
		providers = []*connect.ProxySettings{nil}
	}
	// Publish the launched proxy slots to the control surface (P2b): the
	// running provider is the only process that knows its running set, which
	// is what `proxy trim --preview` asks it for. The direct slot has no key.
	controlRuntime.setRunningProxies(providerSlotKeys(providers))
	workProfile, err := ReadProviderWorkCaptureProfile(ctx, self.workCapturePath, self.workCaptureSha256, self.requireWorkCapture)
	if err != nil {
		output.observe(providerWorkCaptureRequired, 0, false, err, 0, nil)
		return err
	}
	contractProfile, err := ReadProviderContractCaptureProfile(ctx, self.contractCapturePath, self.contractCaptureSha256, self.requireContractCapture)
	if err != nil {
		output.observe(providerContractCaptureRequired, 0, false, err, 0, nil)
		return err
	}
	captureEvent := providerWorkCaptureRequired
	if contractProfile != nil {
		captureEvent = providerContractCaptureRequired
	}
	captureLaunch := workProfile != nil || contractProfile != nil
	if captureLaunch {
		slots := make([]string, 0, len(providers))
		for _, proxy := range providers {
			slots = append(slots, providerRegistrationSlot(slotIdentities, proxy))
		}
		if err := workProfile.validateRole(self.apiUrl, slots, self.closeReportDomainHash); err != nil {
			output.observe(providerWorkCaptureRequired, 0, false, err, 0, nil)
			return err
		}
		if err := contractProfile.validateRole(self.apiUrl, slots, self.closeReportDomainHash, workProfile); err != nil {
			output.observe(providerContractCaptureRequired, 0, false, err, 0, nil)
			return err
		}
	}
	progressMembers := make([]providerProgressConfigMember, 0, len(providers))
	for _, proxy := range providers {
		progressMembers = append(progressMembers, providerProgressConfigMember{Slot: providerRegistrationSlot(slotIdentities, proxy), ApiUrl: self.apiUrl, ConnectUrl: self.connectUrl})
	}
	progress, err := newProviderProgressOwner("standalone", progressMembers)
	if err != nil {
		return err
	}
	defer progress.close()
	// Per-slot sessions: the control snapshot counts connected/ready slots
	// through this owner.
	controlRuntime.setProviderProgress(progress)
	// Findings the running miner reports in its status file (miner_findings.go).
	findings := newMinerFindings()
	// provider status reads this; it stops before progress closes
	// what the extender slot's router port mapping comes to (S10)
	portMapping := newMinerPortMappingHolder(minerPortMappingEnabled())
	defer startMinerStatusFile(ctx, progress, findings, portMapping)()
	// Exit DNS check (exit_dns.go): with a direct slot, check that the DNS
	// over HTTPS servers clients use answer from this host. A proxy-only run
	// checks nothing: its exits leave through proxies the host cannot check.
	if self.exitDnsCheck != nil {
		if _, hasDirect := directSlotIndex(providers); hasDirect {
			exitDns := &minerExitDnsCheck{settings: self.exitDnsCheck, dohUrls: connect.DefaultDnsResolverSettings().RemoteDohUrlsIpv4, proxied: 1 < len(providers), findings: findings, report: func(finding minerFinding) {
				output.observeGuided(providerExitDnsBlocked, 0, false, nil, 0, nil, "", finding.guidance())
				writeMinerFindingBlock(self.findingLog, finding)
			}}
			defer exitDns.start(ctx)()
		}
	}
	requestShutdown := wrapProviderShutdownFn(cancel, self.shutdownRequested)
	// The status listener has no shutdown command: its cancel runs when the
	// server closes at the end of every run, so it must not record a requested
	// shutdown. Only the control socket's shutdownFn is the operator's stop.
	status := newProviderStatusServer(self.port, output, cancel, progress)
	defer func() { returnErr = errors.Join(returnErr, status.close()) }()

	// The control socket is the daemon surface the unmodified urnet-tools and
	// urnet-docker clients drive. It starts beside the status server,
	// before any provider child runs, so a command that arrives during startup
	// is served. The control state is the miner's record of every socket-set
	// setting; the queue urnet-tools wrote while the provider was stopped is
	// merged once here.
	controlState, loadErr := loadStartupControlState()
	if loadErr != nil && !errors.Is(loadErr, errControlStateCorrupt) {
		output.observe(providerStartupRecoveryRequired, 0, false, loadErr, 0, nil)
		return startupRefusal(ctx, loadErr)
	}
	queueMergedAt := time.Now()
	prepareStartupOverrides(controlState, loadErr, self.hotSwapCandidate)
	globalControlState = controlState
	self.replayStartupControlSettings(controlState)
	defer stopSmartDialerScheduler()
	unregSmartDialer := RegisterCoordinatorCloser(stopSmartDialerScheduler)
	defer unregSmartDialer()
	initControlAuditRing()
	// A HotSwap successor labels its start entry "hotswap". A Docker in-place
	// execve successor is not a spawned candidate (no IPC descriptor) but the
	// env marker survives the exec, so both kinds are labelled. The persist
	// gate is armed only for a spawned candidate: its ring was loaded before
	// the parent's final flush and must not clobber it until the takeover
	// merge.
	recordProcessStart(self.hotSwapCandidate || os.Getenv(EnvHotSwapExec) == "1", self.hotSwapCandidate)
	controlState.shutdownFn = requestShutdown
	// The control socket is also the handoff's process-level switch: the
	// retiring parent quiesces (closes) it at the commit point and the
	// successor binds its own once the path is free. A spawned candidate does
	// not bind here — the parent still holds the socket — and binds from its
	// takeover continuation instead.
	controlSocket := &hotSwapControlSocketOwner{ctx: ctx, state: controlState}
	setActiveHotSwapControlSocket(controlSocket)
	defer func() { setActiveHotSwapControlSocket(nil) }()
	if !self.hotSwapCandidate {
		if err := controlSocket.start(); err != nil {
			output.observe(providerStatusFailed, 0, false, err, 0, nil)
			return err
		}
		// A Docker in-place execve successor completed its takeover
		// at exec; stamp it now that this image bound the socket so
		// the version reply can prove the handoff to update
		// verification.
		if os.Getenv(EnvHotSwapExec) == "1" {
			markHotSwapTakeover()
		}
		// The window urnet-tools queues into: a set that finds no socket yet
		// waits for the next restart unless the provider reads the queue again
		// once it is listening (hotSwapControlSocketOwner.start does). Log the
		// measured gap so the number is visible on a real host.
		tlog("[control] control socket listening %s after the queue merge\n", time.Since(queueMergedAt).Round(time.Millisecond))
	}
	// A scan started over the control socket follows this context. Close the
	// socket and join any running scan before the v6 pin controller stops and
	// before final state flushes, while keeping safe cleanup on early returns.
	var stopControlAndScanOnce sync.Once
	stopControlAndScan := func() {
		stopControlAndScanOnce.Do(func() {
			controlSocket.finish()
			globalProxyScanRunner.stopAndWait()
		})
	}
	defer stopControlAndScan()
	// The handoff trigger: SIGUSR2 on Unix and the control socket's hotswap
	// command both run the parent-side handoff. A spawned candidate starts its
	// own listener and trigger in the takeover continuation, once the parent
	// has yielded.
	if !self.hotSwapCandidate {
		startHotSwapSignalListener(ctx, cancel, self.opts)
		setHotSwapTrigger(func() error {
			return hotSwapHandoff(ctx, cancel, self.opts)
		})
	}
	// /metrics: URNETWORK_METRICS binds a fixed address; otherwise the
	// persisted `metrics` setting rules and defaults to on. The listener
	// starts beside the control socket so a scrape during startup already
	// answers; the byte counters appear once the registry is published below.
	// A HotSwap candidate skips the bind: the parent still holds the address
	// until it yields, and the candidate's takeover continuation rebinds it
	// once the parent releases the listener at the handoff commit point.
	startMetricsAtStartup(controlState, self.hotSwapCandidate)
	defer func() { _ = stopMetrics() }()
	// pprof: URNETWORK_PPROF only (the provider's enable path), loopback only,
	// off by default. A HotSwap candidate's bind is retried in the background
	// because the parent still holds the port for the whole drain
	// (profile_listen.go).
	startProfilingAtStartup(ctx)
	defer func() { _ = stopProfiling() }()
	// One rate sample per second feeds the snapshot's throughput history.
	// Supervised: this same loop also drives the swap-thrash watchdog, so a
	// panic in a sample must restart it rather than end the process's only
	// always-on sampler (loop_supervisor.go). It is also joined at exit, like
	// every other supervised loop: the join cancels the run through the raw
	// cancel func first, so a shutdown never waits on a sampler whose context
	// nobody has ended yet, and the SIGNAL line still names the real first
	// canceller rather than this join.
	controlSamplerDone := make(chan struct{})
	go func() {
		defer close(controlSamplerDone)
		superviseLoop(ctx, newLoopRef("control_sampler"), func() { controlRuntime.runSampler(ctx) }, nil)
	}()
	defer func() {
		rawCancel()
		<-controlSamplerDone
	}()
	// The health heartbeat (v33 health_heartbeat.go): once immediately, then
	// every URNETWORK_HEALTH_INTERVAL (5m default, 1m floor), it publishes this
	// process's own health into the status file the proxy health cadence already
	// writes, so an external monitor can tell a wedged process (a heartbeat that
	// stopped advancing) from a quiet one. Supervised and joined like the
	// sampler: a panic restarts the pulse rather than ending it, and the join
	// cancels the run first so a shutdown never waits on a sleeping tick.
	//
	// The history-store prune is a second loop at the same cadence, not a step
	// in the pulse: it reads three files, and a slow read there must not hold
	// the stamp an external monitor judges this process by. It is joined with
	// the same bounded grace, so a prune stuck in a syscall cannot hang exit.
	heartbeatStart := controlRuntime.startedAtSnapshot()
	if heartbeatStart.IsZero() {
		heartbeatStart = time.Now()
	}
	// why the platform holds clients; nothing waits for it
	go connect.HandleError(func() { runHeldWhy(ctx, self.apiUrl) })
	healthHeartbeatDone := make(chan struct{})
	go func() {
		defer close(healthHeartbeatDone)
		superviseLoop(ctx, newLoopRef("health_heartbeat"), func() {
			runHealthHeartbeat(ctx, heartbeatStart, os.Getenv("URNETWORK_PROFILE"))
		}, nil)
	}()
	defer func() {
		rawCancel()
		joinHealthLoop(healthHeartbeatDone, "health heartbeat")
	}()
	proxyHistoryPruneDone := make(chan struct{})
	go func() {
		defer close(proxyHistoryPruneDone)
		superviseLoop(ctx, newLoopRef("proxy_history_prune"), func() {
			runProxyHistoryPruneLoop(ctx, healthHeartbeatConfiguredInterval())
		}, nil)
	}()
	defer func() {
		rawCancel()
		joinHealthLoop(proxyHistoryPruneDone, "proxy history prune")
	}()
	publishObservedPublicIPFromEnv()
	// Startup barrier. The control socket is bound and control state is
	// loaded, so the miner is self-managing; the proxy launch below is retry
	// loops that supervise themselves. READY must not wait for any proxy: see
	// announceStartupComplete. A HotSwap candidate does not own the unit yet
	// and signals after its takeover (hotSwapTakeoverCandidate).
	if !self.hotSwapCandidate {
		announceStartupComplete()
	}
	// systemd's watchdog runs from the start of the unit's life: feed it
	// through the whole of startup, not only once the proxy list is loaded.
	// Inert without WATCHDOG_USEC and without a self-exit supervisor
	// (liveness_watchdog.go).
	startLivenessWatchdog(ctx)
	// The streak's wait belongs to a fresh start whose node is actually
	// restarting. A HotSwap candidate must authenticate immediately so the
	// handoff can take over, and the parent still owns the persisted state.
	if !self.hotSwapCandidate {
		if err := runAuthBackoffWait(ctx); err != nil {
			return err
		}
	}
	keyPath, err := providerStatePath(".provider.key")
	if err != nil {
		output.observe(providerStartupRecoveryRequired, 0, false, err, 0, nil)
		return startupRefusal(ctx, err)
	}
	// Fork-only: automatically import 3.23-fix saved identities before the key
	// gate runs. Slots whose saved identity could not be proven are allowed to
	// register a new client below, exactly like 3.23-fix mints fresh when its
	// own reuse fails; the original 3.23-fix files are never written.
	stateDir := filepath.Dir(keyPath)
	legacyImport := runLegacyProviderImport(ctx, legacyImportOptions{
		stateDir:       stateDir,
		networkJwtPath: filepath.Join(stateDir, "jwt"),
		providers:      self.proxySettings,
		identities:     &slotIdentities,
		disabled:       self.noLegacyImport,
		explicitAdopt:  self.adoptLegacyProviderKey,
		captureLaunch:  captureLaunch,
		recorder:       output,
		budget:         self.legacyImportBudget,
		newProver: func(wait legacyImportProofDialWait) (legacyImportProver, func(), error) {
			return newSdkLegacyImportProver(ctx, self.apiUrl, wait)
		},
	})
	// A directory that already holds this provider's key registers clients for
	// its new slots with no flag; a first key still needs it, or the census of
	// a signed-in new device. A slot with a saved 3.23-fix identity is not new.
	_, keyErr := os.Stat(keyPath)
	newSlotsPermitted := keyErr == nil && !captureLaunch && !self.adoptLegacyProviderKey
	legacySlotSaved := legacySavedSlots(stateDir)
	clientGone := self.clientGone
	if clientGone == nil {
		clientGone = newLegacyClientGoneCheck()
	}
	keyOwner, err := clientauth.OpenProviderClientKey(ctx, keyPath, clientauth.ProviderClientKeyOptions{AllowCreate: self.explicitClientRegistration && !captureLaunch, AdoptLegacyKey: self.adoptLegacyProviderKey, SelfRegister: !captureLaunch && !self.adoptLegacyProviderKey && !self.explicitClientRegistration})
	if err != nil {
		if ctx.Err() == nil {
			output.observe(providerStartupRecoveryRequired, 0, false, err, 0, nil)
		}
		return startupRefusal(ctx, err)
	}
	defer func() { returnErr = errors.Join(returnErr, keyOwner.Close()) }()
	setHotSwapKeyCustody(keyOwner)
	defer setHotSwapKeyCustody(nil)
	if backup := keyOwner.RotationBackupName(); backup != "" {
		// The operator asked for a new durable identity; the replaced key file
		// must stay recoverable and the replacement must be visible.
		fmt.Fprintf(os.Stderr, "provider client key rotated: a fresh seed replaces the unusable retained key; the replaced file is preserved as %s\n", backup)
	}
	// v33 accepted the all-zero seed as a real key and the server can hold its
	// public key, so the retained identity is used. It is publicly known,
	// though, and the operator must rotate deliberately once the migration has
	// preserved the existing identities. stderr, like the startup refusal:
	// this warning must survive a diagnostic sink the exporter had to refuse.
	warnZeroProviderSeed(os.Stderr, keyOwner.Seed())
	networkJwtPath, err := providerStatePath("jwt")
	if err != nil {
		output.observe(providerStartupRecoveryRequired, 0, false, err, 0, nil)
		return startupRefusal(ctx, err)
	}
	var quarantined atomic.Bool
	// A saved client login is removed only when the platform confirms that the
	// client does not exist, over the slot's own route.
	removalRoutes := newRemovalRouteTable()
	removalRoutes.remember(slotIdentities, providers)
	defer clientauth.SetRemovalCheckContext(newRemovalCheck(ctx, self.apiUrl, networkJwtPath, removalRoutes.routeFor))()
	stopRenewal := startNetworkTokenRenewal(ctx, self.apiUrl, networkTokenRenewalProxy(providers), self.testEgressDialer, networkJwtPath, output, self.quarantineRejectedSignIn, func(clientauth.NetworkTokenQuarantine) {
		// the supervisor signs in again once this child has exited
		quarantined.Store(true)
		cancel()
	})
	// joinRenewal stops and joins the renewal watcher exactly once. The final
	// quarantine verdict below must be read after the watcher's goroutine has
	// finished: its rejection handling runs on that goroutine, so deciding the
	// exit code without joining first races the very callback that sets the
	// verdict (a rejected sign-in could look like an ordinary run failure).
	var stopRenewalOnce sync.Once
	var stopRenewalErr error
	joinRenewal := func() error {
		stopRenewalOnce.Do(func() { stopRenewalErr = stopRenewal() })
		return stopRenewalErr
	}
	defer func() { returnErr = errors.Join(returnErr, joinRenewal()) }()

	// Bandwidth registry tracks per-proxy byte counters for billing.
	// The wrapped dial counts TCP egress; UDP/QUIC egress in this lane is
	// not wrapped (see bandwidth.WrapDialContextSettings).
	bwRegistry := bandwidth.NewRegistry()
	// The control socket's snapshot and traffic replies read these counters.
	controlRuntime.setBandwidthRegistry(bwRegistry)

	// The IPv6 pin of the proxied slots (proxy_v6_pin_controller.go): one
	// controller for the run, its verdicts in their own file. A hot-swap
	// candidate reads the file but writes it only from its takeover on
	// (hotswap.go), so the parent's last verdicts are merged, not clobbered.
	v6LedgerPath := mustStatePathQuiet("v6-ledger.json")
	v6Verdicts := loadV6Ledger(v6LedgerPath, nil)
	v6Pins := newV6PinController(v6Verdicts, newV6LedgerPersister(v6LedgerPath, v6Verdicts, !self.hotSwapCandidate))
	setProcessV6Pins(v6Pins)
	defer setProcessV6Pins(nil)
	startClientIPv6Count(ctx, v6Verdicts)
	stopV6Pins := v6Pins.start(ctx)
	defer func() {
		stopControlAndScan()
		stopV6Pins()
	}()

	// events.log records the start of this run - version, pid, host - once
	// its identity is staged and before any provider child starts, the same
	// line the v33 provider writes from provideSetupMemory.
	providerStartupCritLog()
	// carrier counts still waiting for their window are written when the run ends
	defer flushExtenderCarrierSummary()

	// READY=1 marks startup complete for a Type=notify unit, and this is the
	// same point the 3.23-fix provider sends it. It deliberately does NOT wait
	// for any proxy to authenticate: proxy auth can back off for hours or fail
	// during an API outage, and gating READY on it makes systemd time the start
	// job out (90s) and SIGTERM a healthy provider. Proxy health is reported
	// continuously through STATUS= instead. notifySystemdReady was ported from
	// the relay with no caller, which is why the unit never left "activating".
	if err := notifySystemdReady(); err != nil {
		tlog("[systemd] READY=1 notify failed: %s\n", err)
	}

	// events.log records the shutdown cause too: the first canceller's stack,
	// or v33's parent-cancellation text when the startup signal handler
	// cancelled the parent context before this run's own cancellers ran.
	go func() {
		<-ctx.Done()
		tlog("[provider] shutting down: main context cancelled\n")
		critLog("SIGNAL: context cancelled — draining goroutines\nsource:\n%s", cancelSource.text())
	}()

	// The operator budgets activation posts per client per hour, and one pass
	// posts once per family, so the direct slot asks the persisted budget
	// before each launch. The client is the identity the direct slot provides
	// under. A held launch still provides; it just does not listen or activate,
	// and the gate's line says when the role comes back. The gate keeps the
	// startup verdict for the first launch and re-decides every relaunch, so a
	// `provider direct on` after a hold honours it, and one after the hold
	// expired is let back in without a restart.
	var extenderGate *extenderActivationGate
	if _, directPresent := directSlotIndex(providers); directPresent {
		extenderGate = newExtenderActivationGate()
		if isDirectEnabled() && extenderSettingEnabled(globalControlState) {
			extenderGate.decideAtStart()
		}
	}
	// The bring-up narration: per-slot auth outcomes and, while slots are
	// pending, the running/pending/failed heartbeat. Declared before the
	// worker closure; started once the launch list is fixed below. A direct
	// slot the operator has turned off launches no worker at all (the handle
	// parks it, direct_slot.go), so it must not leave the tally pending.
	bringUpSlots := len(providers)
	if !isDirectEnabled() {
		if _, ok := directSlotIndex(providers); ok {
			bringUpSlots--
		}
	}
	bringUp := newProviderBringUpTracker(bringUpSlots)
	// Publish the tracker so the /metrics scrape and the status payload report
	// the same client-id provenance the heartbeat prints, and fold in the
	// identities the automatic legacy import already adopted: a slot it took a
	// saved identity over for reached its outcome before the key gate, so the
	// summary reports that count beside the mints this start produces.
	setProviderBringUpTracker(bringUp)
	bringUp.adoptIdentities(legacyImport.adopted)
	// Slots that completed authentication at least once during this run, kept
	// apart from the tracker because a slot that later fails leaves "running".
	var authenticatedSlots atomic.Int64
	// join is what the run waits on before it ends: the launched slots, the
	// slots a reload starts later and the retries scheduled for failed ones.
	join := newSlotJoin()
	// reloader is built below, once the launch set is known; the retrier only
	// resolves it when a retry actually runs.
	var reloader *minerProxyReloader
	retrier := newProxyRetrier(ctx, join, func(retryCtx context.Context) error {
		if reloader == nil {
			return nil
		}
		_, err := reloader.reloadContext(retryCtx)
		return err
	})
	retryFailedProxy := retrier.retry
	provideSlot := func(slotCtx context.Context, index uint64, proxySettings *connect.ProxySettings, replaceIdentity *recoveryTurn) (returnErr error) {
		// Registered before every cleanup defer below, so it runs after them,
		// the lifetime fold included: the in-place handoff waits on this count
		// before its final flush.
		slotFoldPending.Add(1)
		defer slotFoldPending.Add(-1)
		display := providerSlotDisplay(proxySettings)
		defer func() {
			// Registered first, this runs after every real cleanup below.
			// Keep cleanup causes even when an SDK/operation panics.
			if cause := recover(); cause != nil {
				// The recover is the only record of this panic: the process
				// keeps running, so the runtime prints nothing. Take the
				// bounded evidence bundle before the cause is folded away.
				captureIncidentBundle(incidentTriggerPanic,
					fmt.Sprintf("provider slot %d panicked: %v", index, cause), debug.Stack())
				if original, ok := cause.(error); ok {
					returnErr = errors.Join(returnErr, original)
				} else {
					returnErr = errors.Join(returnErr, errors.New("provider worker panicked"))
				}
			}
		}()
		proxyCtx, proxyCancel := context.WithCancel(slotCtx)
		defer proxyCancel()
		// The direct slot's offline notice: it watches whether the connection
		// that carries traffic is up, once the slot has a device to ask.
		var trafficReady atomic.Pointer[func() bool]
		if proxySettings == nil {
			authWatch, stopWatch := context.WithCancel(proxyCtx)
			watched := make(chan struct{})
			go func() {
				defer close(watched)
				globalOfflineNotice.watch(authWatch, func() bool {
					check := trafficReady.Load()
					return check != nil && (*check)()
				})
			}()
			defer func() { stopWatch(); <-watched }()
		}
		if proxySettings == nil {
			// The startup head start reads this launch's extender verdict. Start
			// it undecided, and withdraw it if the launch returns without
			// publishing one (an authentication or wallet failure comes before
			// the budget is consulted), so the hold does not wait out its cap
			// for an attempt that cannot happen (extender_head_start.go).
			resetExtenderHeadStartRole()
			defer withdrawExtenderHeadStartRoleIfUndecided()
		}

		// A handoff's commit point (the parent's yieldCoordinatorSession) drops
		// this slot's platform session so the successor's connections under the
		// same client_id become the residents. Cancelling the slot's context
		// ends its serve loop; the deferred teardown then closes the device and
		// API session, which is the miner's equivalent of the v33 provider's
		// per-proxy platformTransport.Close() closer.
		unregSlotCloser := RegisterCoordinatorCloser(proxyCancel)
		defer unregSlotCloser()

		// One place assembles the slot's client strategy settings: its proxy,
		// the test-egress seam (direct slots only), the counters it is
		// charged to, and the network space's QUIC endpoint. See
		// slotClientStrategySettings. The closure keeps the run's side
		// effects on them — the leg observer's log sink and the earnings
		// publication below.
		lifetimeFoldMu.Lock()
		clientStrategySettings, bw, proxyAddr := slotClientStrategySettings(
			proxySettings, bwRegistry, self.testEgressDialer,
		)
		if proxySettings == nil {
			lifetimeBillableBaselines.prev["direct:0"] = readLifetimeTrafficBaseline(bw)
			delete(lifetimeBillableBaselines.departed, "direct:0")
		}
		lifetimeFoldMu.Unlock()
		// Observe before authentication starts: the platform dials that run
		// during bring-up go through this strategy, so a leg failure there is
		// the same evidence as one during steady state.
		proxyLegId := fmt.Sprintf("direct:%d", index)
		if proxySettings != nil {
			proxyLegId = proxySettings.Key()
		}
		clientStrategySettings.Log = withProxyLegObserver(clientStrategySettings.Log, proxyLegId)
		// Name the slot in its select lines, and report its first successful
		// dial: the evidence that this proxy is talking to the control plane.
		slotDisplay := providerSlotDisplay(proxySettings)
		clientStrategySettings.Log = withSlotSelectLabel(clientStrategySettings.Log, slotSelectLabel(index, proxyAddr), func(dur time.Duration, via string) {
			bringUp.controlReached(index, slotDisplay, dur, via)
		})
		// Report the slot's control-dial results to the tracker so the
		// not-connected tally can count the last failure class.
		clientStrategySettings.Log = &bringUpDialObserver{Logger: clientStrategySettings.Log, tracker: bringUp, index: index}
		// The one strategy the run itself drives for this identity. The slot's
		// API and its device keep the strategies the SDK builds from these
		// same settings (the space builds one, and a non-hosted device shares
		// it), which the run cannot name; this one carries the dials the run
		// makes itself — the wallet proof and the client-identity renewal — and
		// it is what the smart dialer probes (see smart_dialer_scheduler.go).
		// One strategy per slot, built where the slot's settings are assembled,
		// so the measured transport order and the dial actually taken are the
		// same dialer set.
		if proxySettings != nil {
			// Publish the same counter for the earnings recording loop
			// (proxy_manager_earnings_loop.go), which folds it into the earned
			// history and the earn tracker once a minute. Registered before
			// clientStrategy so teardown closes all slot transports before
			// unpublish folds final lifetime counters and withdraws the slot.
			publishProxyEarnBandwidth(proxySettings.Key(), bw)
			defer unpublishProxyEarnBandwidth(proxySettings.Key(), bw)
		} else {
			defer func() { foldLifetimeSlotTraffic("direct:0", bw, time.Now()) }()
		}
		clientStrategySettings.SetPlatformNames(self.apiUrl, self.connectUrl)
		applyApiAltUrl(clientStrategySettings, self.apiUrl)
		if proxySettings == nil {
			if err := applyPrivateExtendersToSettings(clientStrategySettings); err != nil {
				return err
			}
			clientStrategySettings.SetExtenderFallback(globalConnectionRecovery)
		}
		clientStrategy := connect.NewClientStrategy(proxyCtx, clientStrategySettings)
		defer clientStrategy.Close()
		networkSpace := sdk.NewNetworkSpaceWithUrls(proxyCtx, self.apiUrl, self.connectUrl, clientStrategySettings)
		defer networkSpace.Close()
		if proxySettings == nil && clientStrategySettings.ExtenderDirectory != nil {
			setRecoveryExtenderDirectory(clientStrategySettings.ExtenderDirectory)
			defer setRecoveryExtenderDirectory(nil)
		}
		api := networkSpace.GetApi()
		// Authentication refusal also joins the API before the shared key owner
		// is released; later callback cleanup may join this same owner again.
		defer func() {
			returnErr = errors.Join(returnErr, api.CloseAndWait(context.Background()))
			if hook, ok := ctx.Value(providerRegistrationHooksKey{}).(providerRegistrationHooks); ok && hook.afterApiJoined != nil {
				hook.afterApiJoined()
			}
		}()

		networkJwtPath, err := providerStatePath("jwt")
		if err != nil {
			panic(err)
		}
		clientJwtPath, err := providerClientJwtPath(slotIdentities, proxySettings)
		if err != nil {
			panic(err)
		}

		seed := keyOwner.Seed()
		// Fork hook: the v33 auth admission gate (proxy_manager_admission_gate.go)
		// orders this identity's wait for a shared auth slot, weighted by its
		// LIFETIME failure count (v33 main.go's admitFailureCount), so a
		// chronically dead address cannot re-enter the lottery at full
		// "untried" priority every time the URL requeue brings it back. The
		// gate waits on the shared auth rate limiter itself, and the hold
		// keeps the in-flight concurrency slot for as long as an attempt
		// runs. It wraps the client-identity acquisition below — a stored-JWT
		// reuse costs no API round trip, but a renewal or fresh mint does,
		// and those are what the shared limiter governs. That acquisition
		// retries an unreachable api without a limit, so it gives the slot
		// back while it waits (proxyAdmissionHold).
		admitFailureCount := 0
		if proxySettings != nil {
			admitFailureCount = globalProxyFailureHistory.FailureCount(proxySettings.Key())
		}
		admission, admitErr := admitProviderSignIn(proxyCtx, globalProxyAdmissionGate, admitFailureCount)
		if admitErr != nil {
			// A cancelled wait never reached the API, so it is not evidence
			// about the API's rate and must not be reported to the limiter
			// (v33 returns waitErr down the same path).
			if proxyCtx.Err() == nil {
				output.observe(providerAuthenticationRecoveryEvent(admitErr), index, true, admitErr, 0, nil)
				bringUp.authFailed(index, display, admitErr, providerAuthRetryToken(providerAuthGiveUpInfo{}))
			}
			if proxySettings != nil {
				if launchCancelled(proxyCtx, admitErr) {
					recordProxyLaunchCancelled(proxySettings.Key(), time.Now())
				} else {
					recordProxyLaunchFailure(proxySettings.Key(), proxyLaunchFailureReason(admitErr, proxySettings), time.Now())
				}
			}
			return admitErr
		}
		// Covers a panic in the acquisition; the ordinary release is below.
		defer admission.release()
		// A capture launch must present the client identity its profile
		// recorded for this slot, and that profile only compares the identity
		// when the device is built (provider_work_capture.go apply) — after a
		// mint would have registered a replacement and written it over the
		// slot's credential. Creation authority is withheld here instead, so
		// the slot either presents the retained client or refuses, and the
		// recorded client is carried into the registration attempt so a
		// durable operation that never bound a client is refused before it is
		// submitted as a new allocation.
		slot := providerRegistrationSlot(slotIdentities, proxySettings)
		retained := captureLaunchRetainedIdentity(workProfile, contractProfile, slot)
		captureRefusal := captureLaunchIdentityRefusal(workProfile, contractProfile, slot)
		// The flag, the new-device census and a retained key allocate. A saved
		// 3.23-fix identity can be a client the operator still owns, so a slot
		// with one and no login of its own gets a new client only once the
		// platform says the saved one does not exist (legacy_client_gone.go).
		// The flag does not change that: the container default, --auto-register
		// and setup all set it with nobody deciding about this slot.
		savedEntry, saved := legacySlotSaved(legacyImportStoreKey(proxySettings))
		slotMayCreate := self.allowClientRegistration || keyOwner.SelfRegistering() ||
			newSlotsPermitted && !saved
		allowCreate := providerSlotCreatePermitted(slotMayCreate, false, captureRefusal)
		mintPermitted := func(mintCtx context.Context) bool {
			if !saved || captureRefusal != nil || !allowCreate && !newSlotsPermitted {
				return allowCreate
			}
			// a slot that already holds its own login is not new
			if _, err := os.Stat(clientJwtPath); !errors.Is(err, os.ErrNotExist) {
				return allowCreate
			}
			return clientGone.confirm(mintCtx, self.apiUrl, networkJwtPath, stateDir, savedEntry, clientStrategy, slotDisplay)
		}
		// Fork hook: the ported v33 hot-restart reuse (client_jwt_hotrestart.go)
		// sits in front of the durable-registration mint. With hot restart on
		// (the v33 default), a stored client JWT for this proxy identity is
		// reused — or renewed with the same client_id when expired — so a
		// restart keeps the identity's server-side reliability history. With
		// hot restart off, the fresh mint below registers a new client with a
		// new client_id and never reads the retained credential (v33 off).
		identityKey := jwtStoreKey(proxySettings)
		// A slot whose client the platform rejected has no credential and a
		// tombstone. Only a granted recovery turn (replaceIdentity) may register
		// a new one; a capture launch must present its recorded client.
		identityRejected := self.identityRecovery != nil && captureRefusal == nil && retained == nil && clientIdentityRejected(clientJwtPath)
		replaceRejected := func(mintCtx context.Context) (string, connect.Id, error) {
			if replaceIdentity == nil {
				return "", connect.Id{}, &clientauth.RegistrationRefusedError{Code: "client_revoked"}
			}
			reserved := recoverySlot{networkJwtPath: networkJwtPath, clientJwtPath: clientJwtPath, key: identityKey, turn: replaceIdentity}
			var release func()
			defer func() {
				if release != nil {
					release()
				}
			}()
			check := func(account string, marker []byte) (string, error) {
				if replaceIdentity.sent {
					return "", errProviderSlotRestart
				}
				restored, unlock, err := self.identityRecovery.checkReplacement(mintCtx, reserved, account, marker, func(ctx context.Context, id connect.Id) (string, error) {
					return renewClientJWTFn(ctx, self.apiUrl, account, id, minerProviderDescription(), clientStrategy)
				})
				release = unlock
				return restored, err
			}
			token, id, err := authenticateProviderReplacement(mintCtx, api, networkJwtPath, clientJwtPath, keyOwner, slot, check, self.registrationRetry, output, index)
			if replaceIdentity.sent {
				self.identityRecovery.noteResult(reserved, err)
			} else if err == nil {
				// A same-ID reissue can serve for the rest of this launch.
				self.identityRecovery.giveBackTurn(reserved)
			}
			return token, id, err
		}
		provideCfg := clientJWTProvideConfig{
			Replacement:            identityRejected,
			Api:                    api,
			NetworkJwtPath:         networkJwtPath,
			ClientJwtPath:          clientJwtPath,
			KeyOwner:               keyOwner,
			ProxySettings:          proxySettings,
			IdentityKey:            identityKey,
			ApiUrl:                 self.apiUrl,
			ClientStrategySettings: clientStrategySettings,
			ClientStrategy:         clientStrategy,
			// A capture launch's recorded client must be the one this slot
			// presents, and the store is consulted before custody: an entry
			// for another client is never reused or written over the slot.
			Retained: retained,
			Mint: func(mintCtx context.Context) (string, connect.Id, error) {
				if identityRejected {
					return replaceRejected(mintCtx)
				}
				return authenticateProvider(mintCtx, api, networkJwtPath, clientJwtPath, keyOwner, slot, mintPermitted(mintCtx), self.registrationRetry, retained, output, index, func(outcome clientauth.IdentityOutcome, reason string) {
					// The registration path is the only observer of what happened
					// to this slot's identity; hand it to the start's aggregate
					// rather than re-deriving it from the credential or a line.
					bringUp.identityOutcome(index, slotDisplay, outcome, reason)
				})
			},
			FreshMint: func(mintCtx context.Context) (string, connect.Id, error) {
				if identityRejected {
					return replaceRejected(mintCtx)
				}
				return authenticateProviderFresh(mintCtx, api, networkJwtPath, clientJwtPath, keyOwner, slot, mintPermitted(mintCtx), self.registrationRetry, output, index)
			},
		}
		provideCtx := withProxyAdmissionHold(proxyCtx, admission)
		var byClientJwt string
		var clientId connect.Id
		var reused bool
		deferredFailures := 0
	provideLoop:
		for {
			if err = admission.reacquire(proxyCtx, deferredFailures); err != nil {
				break
			}
			attemptCtx, lookupFailedAttempt := connect.WithPlatformLookupReport(provideCtx)
			byClientJwt, clientId, reused, err = provideClientJWT(attemptCtx, provideCfg)
			if proxySettings == nil {
				// The direct slot's sign-in: the offline notice counts the
				// failures and says whether encrypted DNS was the cause.
				if err != nil && proxyCtx.Err() == nil {
					globalOfflineNotice.failedAttempt(lookupFailedAttempt())
				} else if err == nil {
					globalOfflineNotice.signedIn()
				}
			}
			admission.release()
			if err == nil || proxyCtx.Err() != nil {
				break
			}
			var damaged *damagedStoredIdentity
			if self.identityRecovery != nil && captureRefusal == nil && retained == nil && errors.As(err, &damaged) {
				account, readErr := readNetworkJWT(networkJwtPath)
				if readErr == nil {
					renewFn := func(rctx context.Context, bearer string, clientID connect.Id) (string, error) {
						checkCtx, cancel := context.WithTimeout(rctx, proxyJWTRenewTimeout)
						defer cancel()
						token, renewErr := renewClientJWTFn(checkCtx, self.apiUrl, bearer, clientID, minerProviderDescription(), clientStrategy)
						globalAuthRateLimiter.ReportResult(renewErr)
						return token, renewErr
					}
					decision, salvaged, confirmErr := handleDamagedSavedIdentity(
						provideCtx, damaged, account, networkJwtPath, identityKey, loadGlobalClientJWTStore(), renewFn, sessionRecoverySleep,
						func() bool {
							latest, latestErr := readNetworkJWT(networkJwtPath)
							return latestErr == nil && latest == account && identityCurrent(proxyCtx, identityKey) && !isHotSwapDraining.Load()
						},
					)
					switch decision {
					case salvagedDamagedIdentity:
						tlog("[identity] %s: saved login renewed after a gone reply (client_id %s)\n", proxyKeyDisplay(identityKey), salvaged.ClientID)
						continue
					case retryDamagedIdentity:
						tlog("[identity] %s: saved login confirmation deferred (%s), keeping saved identity\n", proxyKeyDisplay(identityKey), redactLaunchError(fmt.Sprint(confirmErr), proxySettings))
						deferredFailures++
						retryDelay := startupRenewalRetryDelay(confirmErr, deferredFailures)
						if wait := self.identityRecovery.currentWait(recoverySlot{networkJwtPath: networkJwtPath, key: identityKey}); wait > retryDelay {
							retryDelay = wait
						}
						select {
						case <-proxyCtx.Done():
							err = proxyCtx.Err()
							break provideLoop
						case <-time.After(retryDelay):
							continue
						}
					case replaceDamagedIdentity:
						// The second answer confirmed the platform no longer has this
						// client. Record the rejection so the slot heals under the
						// recovery budget instead of registering here.
						rejectErr := damaged.reject(provideCtx, loadGlobalClientJWTStore(), identityKey, keyOwner, networkJwtPath, account)
						if rejectErr != nil {
							tlog("[identity] %s: could not record a confirmed missing client: %v\n", proxyKeyDisplay(identityKey), rejectErr)
							err = errProviderSlotRestart
							break provideLoop
						}
						recoveryConfirmed.Add(1)
						noteRecoveryRejected(identityKey)
						err = errProviderSlotRestart
						break provideLoop
					}
				}
			}
			var deferred *storedRenewalFailure
			if errors.As(err, &deferred) {
				tlog("[identity] %s: saved login renewal deferred (%s), keeping saved identity\n", proxyKeyDisplay(identityKey), redactLaunchError(fmt.Sprint(deferred.error), proxySettings))
				deferredFailures++
				retryDelay := startupRenewalRetryDelay(deferred.error, deferredFailures)
				if wait := self.identityRecovery.currentWait(recoverySlot{networkJwtPath: networkJwtPath, key: identityKey}); wait > retryDelay {
					retryDelay = wait
				}
				select {
				case <-proxyCtx.Done():
					err = proxyCtx.Err()
					break provideLoop
				case <-time.After(retryDelay):
					continue
				}
			}
			break
		}
		admission.release()
		if self.identityRecovery != nil && errors.Is(err, errProviderSlotRestart) {
			return errProviderSlotRestart
		}
		captureDenied := false
		if err != nil {
			// Creation withheld for a capture launch surfaces as the
			// registration path's refusal: name the identity the profile
			// expects so the operator reads the cause rather than an off
			// switch that no longer exists, and record it where the capture
			// launch's own admission failures go.
			var refused *clientauth.RegistrationRefusedError
			captureDenied = captureRefusal != nil && errors.As(err, &refused)
			// The first real use of an identity the import adopted on a stored
			// proof: if the platform refuses it, the proof is withdrawn and the
			// slot re-proves immediately with a fresh mint rather than deferring
			// to the next start.
			if clientauth.IsClientRevoked(err) {
				if noteErr := noteLegacyImportProofRejected(filepath.Dir(clientJwtPath), filepath.Base(clientJwtPath), "client_revoked"); noteErr != nil {
					tlog("⚠️ [import] could not withdraw a rejected stored proof for %s: %v\n", display, noteErr)
				}
				if !captureDenied {
					tlog("⚠️ [import] stored proof for %s was revoked; re-proving existing identity immediately\n", display)
					if reprovedJwt, reprovedId, reprovedErr := reproveRevokedStoredProof(proxyCtx, api, networkJwtPath, clientJwtPath, keyOwner, slot, retained, output, index, func(outcome clientauth.IdentityOutcome, reason string) {
						bringUp.identityOutcome(index, slotDisplay, outcome, reason)
					}); reprovedErr == nil {
						byClientJwt = reprovedJwt
						clientId = reprovedId
						reused = true
						err = nil
					} else {
						tlog("⚠️ [import] immediate existing identity re-proof failed for %s: %v\n", display, reprovedErr)
					}
				}
			}
		}
		if err != nil {
			if captureDenied {
				err = fmt.Errorf("%w: %w", captureRefusal, err)
			}
			// Record why this proxy is not running, for proxy.state. The give-up
			// accounting below is untouched by it.
			if proxySettings != nil {
				if launchCancelled(proxyCtx, err) {
					recordProxyLaunchCancelled(proxySettings.Key(), time.Now())
				} else {
					recordProxyLaunchFailure(proxySettings.Key(), proxyLaunchFailureReason(err, proxySettings), time.Now())
				}
			}
			// Fork hook: the ported v33 give-up/backoff accounting
			// (proxy_manager_auth.go) records this identity's failed
			// authentication, and gives up on it once it reaches the ceiling.
			// Its result names the retry half of the per-slot auth line below.
			// A removed identity or a full account says nothing about the
			// proxy, so neither counts against it.
			var giveUp providerAuthGiveUpInfo
			if !identityRejected && !clientauth.IsClientRevoked(err) {
				giveUp = noteProviderAuthFailure(proxySettings, err)
			}
			// Fork hook: the shared limiter learns from the completed
			// attempt (v33 main.go reports after the failure accounting, so
			// a first-ever success is already "proven" when it lands).
			reportProviderAuthResult(proxySettings, err)
			if proxyCtx.Err() == nil {
				// Creation switched off is an operator decision with its own
				// single line (authFailed), not a custody event: it must not
				// also raise startup_recovery_required. A capture launch's
				// withheld creation is the opposite: it is exactly the custody
				// decision that launch refused.
				if captureDenied {
					output.observe(captureEvent, index, true, err, 0, nil)
				} else if !clientauth.IsRegistrationDisabled(err) {
					output.observe(providerAuthenticationRecoveryEvent(err), index, true, err, 0, nil)
				}
				// a rejected identity and a failed proxy are both tried again by
				// this run, so the line must not say they wait for a restart
				recovers := self.identityRecovery != nil && workProfile == nil && contractProfile == nil &&
					(clientIdentityRejected(clientJwtPath) || errors.Is(err, errProviderSlotRestart) || errors.Is(err, clientauth.ErrRemovalNotConfirmed))
				reloadsAgain := proxySettings != nil && reloader != nil && retrier.canRetry(proxySettings.Key())
				bringUp.authFailed(index, display, err, providerSlotRetryText(providerAuthRetryToken(giveUp), recovers, reloadsAgain))
			}
			return err
		}
		authenticatedSlots.Add(1)
		// The proxy is authenticated and starting: whatever the last failure
		// was, it is no longer why this proxy is down.
		if proxySettings != nil {
			recordProxyLaunchSuccess(proxySettings.Key(), time.Now())
			// A signed-in slot that then serves for the minimum period ends
			// the outage: a later failure gets its own retry allowance instead
			// of inheriting a spent one.
			retrier.reset(proxySettings.Key())
		}
		// A successful login ends the streak. This is the running-provider
		// path too: a reload that authenticates must clear it, never add to it.
		if previous := recordAuthSuccess(authBackoffNow()); previous.ConsecutiveFailures > 0 {
			logAuthRecoveredBanner(previous, authBackoffNow())
		}
		if reused {
			bringUp.authReused(index, clientId, display)
		} else {
			bringUp.authNew(index, clientId, display)
		}
		// Fork hook: a completed authentication proves the identity and clears
		// its failure/give-up history.
		noteProviderAuthSuccess(proxySettings)
		reportProviderAuthResult(proxySettings, nil)

		// The smart dialer ranks transports it has measured, and the
		// first-choice transport always wins where it works, so the others are
		// never dialed and never measured. This identity joins its EGRESS PATH
		// in the process's one probe scheduler (smart_dialer_scheduler.go): a
		// path is probed once however many identities share it, and the
		// scheduler owns the startup grace, the traffic-idle gate and the
		// process budget. Registered only now, after this identity
		// authenticated: an identity that never gets through auth, or sits in
		// slow retry, must not be a probe target.
		//
		// The path is the proxy's address, not the slot label: a reload hands
		// the same proxy a new slot index, and the address is what the dial
		// outcome belongs to.
		probeAddr, probeViaSocks := "", false
		if proxySettings != nil {
			probeAddr, probeViaSocks = proxySettings.Address, true
		}
		stopSmartDialerIdentity := startSmartDialerIdentity(clientStrategy, bw, self.apiUrl, int(index), probeAddr, probeViaSocks)
		// Registered after the strategy's own close, so it runs first: a round
		// dialing with this strategy is joined before the strategy goes away.
		defer stopSmartDialerIdentity()

		// Each authenticated slot owns its optional wallet set. A fresh or
		// proxy provider never borrows the direct provider's credential.
		if self.wallet != "" {
			proof := snWalletProof{}
			if self.walletProof != nil {
				proof = *self.walletProof
			}
			if proof.credentials.jwtFile == "" {
				proof.credentials.jwtFile = clientJwtPath
			}
			proof.credentials.original = byClientJwt
			// The slot's own strategy, not a throwaway: the same dialer set the
			// smart dialer probes, so the wallet's route is the measured one.
			walletErr := snSetWallet(proxyCtx, clientStrategy, self.apiUrl, self.wallet, &proof)
			if hooks, ok := proxyCtx.Value(providerRegistrationHooksKey{}).(providerRegistrationHooks); ok && hooks.afterWallet != nil {
				if err := hooks.afterWallet(walletErr); err != nil {
					return errors.Join(walletErr, err)
				}
			}
			if walletErr != nil {
				fmt.Fprintf(os.Stderr, "provider %d subnet wallet not set: %v; continuing to provide\n", index, walletErr)
			}
		}

		// A rejected identity stops this slot and no other. A capture launch is
		// complete or nothing, so it keeps stopping the run.
		slotStop := context.CancelFunc(proxyCancel)
		if workProfile != nil || contractProfile != nil {
			slotStop = cancel
		}
		callbacks := &providerAuthenticationCallbacks{diagnostics: output, provider: index, clientJwtPath: clientJwtPath, networkJwtPath: networkJwtPath, identityKey: identityKey, cancel: slotStop, custody: keyOwner}
		boundRefresh := &providerBoundRefresh{original: byClientJwt, callbacks: callbacks}
		refreshSub := api.AddJwtRefreshListener(boundRefresh)
		integritySub := api.AddClientRefreshIntegrityListener(boundRefresh)
		logoutSub := api.AddAuthLogoutListener(callbacks)
		if hooks, ok := slotCtx.Value(providerRegistrationHooksKey{}).(providerRegistrationHooks); ok && hooks.afterCallbacks != nil {
			hooks.afterCallbacks(index, callbacks)
		}
		defer func() {
			// Callbacks can cancel, but only this enclosing owner joins them.
			returnErr = errors.Join(returnErr, api.CloseAndWait(context.Background()))
			refreshSub.Close()
			integritySub.Close()
			logoutSub.Close()
			returnErr = errors.Join(returnErr, callbacks.failure())
		}()

		certPem, keyPem := loadProviderTlsCertAndKey()
		extenderKeySeed, _ := readProviderExtenderKeySeed(slotIdentities, proxySettings)
		settings := ProviderDeviceSettings(self.closeReportDomainHash)
		// Contract lifecycle lines name the path they ran on, so a contract
		// that never establishes traces to a proxy instead of the whole box.
		// The miner has no proxy index, so the slot index and the address
		// stand in for the relay's proxy[i] label.
		if settings.ClientSettings.ContractManagerSettings != nil {
			settings.ClientSettings.ContractManagerSettings.ProxyDescription = contractProxyDescription(index, proxyAddr)
		}
		// The transport's own logger observes control dials, so a dial that
		// fails inside this slot's proxy connect step lands on this slot's
		// leg evidence (proxy_leg.go, proxy_leg_observer.go) and the bring-up
		// tracker's failure-class tally. nil is the library's default logger;
		// naming it explicitly lets the observers wrap it.
		baseLog := settings.Log
		if baseLog == nil {
			baseLog = connect.DefaultLogger()
		}
		settings.Log = &bringUpDialObserver{
			Logger:  withProxyLegObserver(baseLog, proxyLegId),
			tracker: bringUp,
			index:   index,
		}
		// The extender role binds this host's carrier ports and publishes this
		// host's address, and it can do neither more than once per process: a
		// second space's bind fails and its record names an address the host
		// does not hold (an egress proxy's). Every slot of one run therefore
		// competes for one role, and only the direct slot can honestly hold it
		// -- the same rule the swarm members and hosted devices follow. The
		// remaining slots still provide; they just do not listen.
		// The capability is the direct slot's alone. Whether the role runs now
		// is the activation budget's answer, and that answer is held rather
		// than baked into the switch: the settings are this launch's own copy,
		// so clearing the switch here would keep the extender off for the life
		// of the process. Holding is reversible and the recheck below releases
		// it as soon as the budget allows a post (sdk HoldProvideExtenderSession).
		extenderRoleCapable := proxySettings == nil && extenderGate != nil
		settings.ProvideExtenderEnabled = extenderRoleCapable
		// The toggle applies the budget before allowing the role to start.
		settings.DefaultProvideExtender = false
		if extenderRoleCapable {
			// The activation loop's pacing survives a restart in the provider
			// state store (extender_pacing_store.go), so a restarted process
			// does not post every family at once.
			settings.ExtenderPacingStore = extenderPacingStore{}
		}
		if proxySettings == nil && (!extenderRoleCapable || !extenderSettingEnabled(globalControlState)) {
			publishExtenderHeadStartRole(false)
		}
		// A proxied identity runs one family-agnostic transport, not the
		// v4-pinned/v6-pinned/standby group: a pinned transport dials from
		// this host, and behind a SOCKS proxy that dial cannot leave the
		// proxy, so the pins exist only to fail. 3.23 gates the group the same
		// way (provider/family_transport.go, useFamilyTransports returns false
		// for a proxied identity), which is why a production 3.23 provider
		// runs one transport per proxy. The direct slot keeps the group, since
		// it dials on this host's own routes and can honestly prove both
		// families.
		settings.DisablePlatformFamilyTransports = providerDisablesFamilyTransports(proxySettings)
		settings.KeyMaterial = providerDeviceKeyMaterial(seed, certPem, keyPem, extenderKeySeed)
		applyProviderMemoryTarget(settings, self.memoryPlan.DeviceMemoryTargetByteCount)
		// The slot's udp: its proxy's relay while the proxy carries udp, and
		// tcp only when it does not (proxy_slot_udp.go). It exists only for a
		// proxied slot, so the direct slot keeps its own sockets and the
		// extender role it alone can hold.
		var slotUdp *proxySlotUdp
		if proxySettings != nil {
			slotUdp = newProxySlotUdp(
				proxyCtx,
				proxySettings,
				self.proxySlotUdpSettings(),
				globalProxyUDPCheck,
				func(mode proxySlotUdpMode, cause error, retry time.Duration) {
					reportProxySlotUdp(output, index, proxySettings, mode, cause, retry)
				},
			)
			defer slotUdp.close()
		}
		// Wrap ProviderDialContextSettings with bandwidth tracking too.
		// The SDK copies this into its buffer dial paths; only the TCP
		// DialContext is wrapped, so this counts TCP egress.
		//
		// The same settings carry the slot's H3 endpoint: the SDK hands their
		// PacketConnFactory to the provider carrier as
		// H3PacketConnFactory, which is what keeps a proxied identity's QUIC
		// on its proxy's UDP relay instead of a socket on this host. A direct
		// slot gets none, so its H3 keeps the engine's own
		// wildcard-plus-physical-egress socket. See h3_packet_conn.go.
		settings.ProviderDialContextSettings = providerSlotDialSettings(
			self.testEgressDialer, proxySettings, bw, proxyAddr, slotUdp,
		)
		// The h3 mode reaches this slot's provider carrier as one read: the
		// policy is built (and the launch row recorded) before
		// newProviderDeviceLocal, which sets it on the device right after the
		// sdk built the carrier on its own default. The row therefore never
		// claims a launch that has not happened. See h3_provider_policy.go for
		// the make-before-break window that setter opens.
		device, err := newProviderDeviceLocal(
			proxyCtx,
			networkSpace,
			clientStrategySettings,
			byClientJwt,
			fmt.Sprintf("provider %s %s", runtime.GOOS, RequireVersion()),
			settings,
			workProfile,
			providerRegistrationSlot(slotIdentities, proxySettings),
			clientId,
			h3SlotTransportSettings(proxySettings),
			contractProfile,
		)
		if err != nil {
			if proxySettings != nil {
				recordProxyLaunchFailure(proxySettings.Key(), proxyLaunchFailureReason(err, proxySettings), time.Now())
			}
			if proxySettings == nil {
				// The verdict above said the direct slot would run, and the
				// startup hold is waiting on it. This slot will never publish a
				// status, so withdraw the verdict: otherwise the hold waits out
				// its whole cap for an answer that cannot come.
				publishExtenderHeadStartRole(false)
			}
			if workProfile != nil || contractProfile != nil {
				output.observe(captureEvent, index, true, err, 0, nil)
			}
			if self.identityRecovery != nil && slotCtx.Err() == nil && callbacks.restart.Load() {
				return errProviderSlotRestart
			}
			return err
		}
		defer func() {
			returnErr = errors.Join(returnErr, device.CloseAndWait(context.Background()))
		}()
		if extenderRoleCapable {
			defer globalExtenderToggle.attach(device, extenderGate)()
		}
		if extenderRoleCapable {
			// A hot swap releases the carrier ports for its successor, in place
			// or by baton (extender_handover.go). Registered after the close
			// defer so it is cleared first: a swap must not release a device
			// that is already closing. Cleared only if still this device's, so
			// a slot relaunched in the meantime keeps its own registration.
			setExtenderRoleReleaser(device)
			defer clearExtenderRoleReleaser(device)
		}
		if proxySettings == nil {
			// The direct slot's traffic readiness for the offline notice: the
			// platform carrier has a route, or the limit says the platform
			// answered, so this node is not offline.
			dev := device
			ready := func() bool {
				if dev.GetProviderConnected() {
					return true
				}
				if st := dev.GetClientLimitStatus(); st != nil && st.Status == sdk.ClientLimitStatusExceeded {
					return true
				}
				return false
			}
			trafficReady.Store(&ready)
			defer trafficReady.Store(nil)
		}

		// Step 2: a proxied slot whose proxy has proven IPv6 egress also runs
		// an IPv6-pinned transport, so the platform records it dual-stack;
		// every other slot keeps its one transport and pays only a periodic
		// probe. The slot never waits on it. A nil proxySettings (the direct
		// slot, which keeps the family group) registers nothing. Deferred
		// after the device close, so it stops first.
		defer v6Pins.register(proxyCtx, proxySettings, display, device, networkSpace.GetPlatformUrlV6(), v6ControlPlatformUrl(networkSpace))()

		// Fork hook: drive this slot's platform transport health and billing
		// sampling from a single per-slot ticker (proxy_slot_sampler.go).
		// Collapses two per-slot 5-second tickers into one, cutting ticker
		// goroutines in half across the pool (1 per slot instead of 2).
		// Direct slot passes proxySettings == nil, so only billing is sampled.
		// Registered after the device close defer above, so the stop runs first
		// and teardown is never read as a transport drop or client leak.
		proxyKey := ""
		var proxyTransport proxyTransportState
		if proxySettings != nil {
			proxyKey = proxySettings.Key()
			proxyTransport = device
		}
		defer watchProxySlotSampler(proxyCtx, proxyKey, proxyTransport, bw, device, providerBillingSampleInterval)()
		// The live traffic reply includes diagnostics from every slot device.
		// Registered after the device close defer, so the teardown runs
		// while the device is still live.
		defer registerLiveProviderStatsSource(device)()
		defer watchProxyClientLimitHold(device, clientId, jwtStoreKey(proxySettings))()
		heldProxyId := 0
		if proxySettings != nil {
			heldProxyId = proxySettings.Index
		}
		defer globalHeldWhy.watch(clientId.String(), jwtStoreKey(proxySettings), heldProxyId, device, clientStrategy)()

		// Fork hook: count this slot's acquired contracts for
		// urnet_contracts_total. The provider reads its own per-index registry,
		// fed by a connect contract status callback
		// (provider/contract_metrics.go); the miner owns no connect client, so
		// it counts the provider contract details the SDK publishes for this
		// slot instead (contract_metrics.go). Registered for every slot,
		// including the direct identity, because every slot is a full provider
		// device with its own contract feed. Deferred after the device close, so
		// the listeners stop before the device does.
		defer registerContractOutcomes(device)()

		// one line per change, so the activation prints once it settles and
		// nothing repeats while it holds (connect/EXTENDER.md F3, G3)
		extenderStatusListener := newProviderExtenderStatusListener(output, index, extenderActivationUserId())
		if proxySettings == nil {
			extenderStatusListener.portMapping = portMapping
		}
		extenderStatusSub := device.AddExtenderProvideStatusChangeListener(extenderStatusListener)
		defer extenderStatusSub.Close()
		// The device's status watch ends here, and nothing would replace the
		// reading it published, so the reading must not outlive it: this is
		// `provider direct off` and every slot teardown.
		defer retireProviderExtenderObservation(extenderStatusListener)

		// Always-on public mode includes network and friends/family service,
		// matching the SDK's hierarchical provide contract.
		device.SetProvideControlMode(providerProvideControlMode())
		progressGeneration, err := progress.attachWithKeyRegistration(proxyCtx, providerRegistrationSlot(slotIdentities, proxySettings), device, settings.ClientKeyRegistrationRequired)
		if err != nil {
			if proxySettings != nil {
				recordProxyLaunchFailure(proxySettings.Key(), "client key registration: "+err.Error(), time.Now())
			}
			if self.identityRecovery != nil && slotCtx.Err() == nil && callbacks.restart.Load() {
				return errProviderSlotRestart
			}
			return err
		}
		defer progress.retire(providerRegistrationSlot(slotIdentities, proxySettings), progressGeneration)

		// HotSwap candidate: this process exists to take the parent's place.
		// This slot is live, so the takeover is real and must be confirmed —
		// the ACK is what lets the parent yield its coordinator session and
		// drain. The continuation (bind this process's own control socket,
		// merge the parent's final audit entries, take over the handoff
		// triggers) follows on the goroutine that sent the ACK and runs once
		// for the process.
		if self.hotSwapCandidate {
			candidateAckOnce.Do(func() { self.hotSwapTakeoverCandidate(ctx, cancel, controlSocket) })
		}

		keyMaterial := device.GetKeyMaterial()
		if !bytes.Equal(keyMaterial.GetClientKeySeed(), seed) {
			return errors.New("provider device changed its retained registration key")
		}
		persistProviderAuxiliaryKeyMaterial(output, index, slotIdentities, proxySettings, keyMaterial)
		observeProviderExtenderIdentity(output, index, keyMaterial.GetExtenderKeySeed())
		// a reviewed capture launch runs only what its profile names
		if minerFleetAutoSignEnabled() && workProfile == nil && contractProfile == nil {
			stopFleetAutoSign := startProviderFleetAutoSign(proxyCtx, device.GetApi(), clientId, seed, index, os.Stderr)
			defer stopFleetAutoSign()
		}

		if hooks, ok := proxyCtx.Value(providerRegistrationHooksKey{}).(providerRegistrationHooks); ok && hooks.afterDevice != nil {
			hooks.afterDevice()
		}
		select {
		case <-proxyCtx.Done():
		}
		if self.identityRecovery != nil && slotCtx.Err() == nil && callbacks.restart.Load() {
			return errProviderSlotRestart
		}
		return nil
	}

	if self.identityRecovery != nil {
		go superviseLoop(ctx, newLoopRef("identity_recovery_progress"), func() { self.identityRecovery.reportProgress(ctx) }, nil)
	}

	// Every launch of a slot goes through here: one that stopped on a rejected
	// identity starts again, after a recovery turn, with a new one.
	provideWithProxy := func(slotCtx context.Context, index uint64, proxySettings *connect.ProxySettings) error {
		launch := func(launchCtx context.Context, replaceIdentity *recoveryTurn) error {
			return provideSlot(launchCtx, index, proxySettings, replaceIdentity)
		}
		if self.identityRecovery == nil || workProfile != nil || contractProfile != nil {
			return launch(slotCtx, nil)
		}
		clientJwtPath, err := providerClientJwtPath(slotIdentities, proxySettings)
		if err != nil {
			return err
		}
		networkJwtPath, err := providerStatePath("jwt")
		if err != nil {
			return err
		}
		return self.identityRecovery.supervise(slotCtx, recoverySlot{
			networkJwtPath: networkJwtPath,
			clientJwtPath:  clientJwtPath,
			key:            jwtStoreKey(proxySettings),
			waiting: func() {
				// A parked slot is not running, and a parked direct slot must
				// not hold the proxies for its extender verdict.
				bringUp.slotStopped(index)
				if proxySettings == nil {
					publishExtenderHeadStartRole(false)
				}
			},
			starting: func() {
				// A parked slot left the backend slot table with its tally
				// entry; a resumed launch belongs there again.
				registerBackendSlot(int(index), proxySettings)
			},
		}, launch)
	}

	// The native direct slot's handle. Its launch stays exactly the startup
	// launch: provideWithProxy with nil settings. The handle is what the
	// control path reaches so `provider direct off` stops a slot that is
	// already serving and `provider direct on` starts it again without a
	// restart (direct_slot.go). It is not a proxy identity, so it is never
	// handed to the reloader's registry below.
	var direct *directSlot
	var proxiesLaunched atomic.Bool
	if directIndex, ok := directSlotIndex(providers); ok {
		direct = newDirectSlot(
			ctx,
			func(slotCtx context.Context, index uint64) error {
				return provideWithProxy(slotCtx, index, nil)
			},
			directIndex,
			isDirectEnabled(),
			func(index uint64) {
				output.observe(providerStarted, index, true, nil, 0, nil)
			},
		)
		// A profiled run has a fixed membership, so one failure still ends it.
		if workProfile == nil && contractProfile == nil {
			direct.othersServing = func() bool {
				// Direct launches first: until the proxy slots are launched,
				// the configured list says whether there will be any.
				if !proxiesLaunched.Load() {
					return 1 < len(providers)
				}
				return 1 < join.count()
			}
			direct.onFailure = func(index uint64, err error) {
				reportProviderSlotFailure(ctx, output, bringUp, index, err)
				bringUp.slotStopped(index)
			}
		}
	}

	// The live reloader: `proxy add`/`remove`/`trim` writes the reload trigger
	// (proxy_manager_reload.go) and this applies the new desired set to the
	// running provide without a restart. It is built before the launch loop
	// because it must adopt the slots the loop starts (seed), and only for an
	// unprofiled run: a profile run validates and registers a fixed slot set at
	// start, and a slot appearing at runtime would bypass that gate.
	if workProfile == nil && contractProfile == nil {
		// Reloaded slots continue past the configured index range, so a slot
		// added at runtime never collides with a configured slot's label.
		var reloadSlotIndex atomic.Uint64
		reloadSlotIndex.Store(uint64(len(providers)))
		reloader = newMinerProxyReloader(
			func() ([]*connect.ProxySettings, int, error) {
				return managerDesiredForReload(reloader.runningLocked)
			},
			func(settings *connect.ProxySettings) (context.CancelFunc, error) {
				// One identity per live address. provider_slot_identity.go
				// classifies an address as shared once, at start, and the slot
				// hash follows from it: a second identity at a live host:port
				// would silently re-identify the running slot, so refuse it.
				if err := reloader.reserveAddress(settings); err != nil {
					return nil, err
				}
				index := reloadSlotIndex.Add(1) - 1
				registerBackendSlot(int(index), settings)
				// The census was fixed at start (its ConfigHash is published to
				// monitors), so admit the slot outside it: it serves, its
				// progress just is not part of that census.
				progress.admitLateSlot(providerRegistrationSlot(slotIdentities, settings))
				if !join.add() {
					unregisterBackendSlot(int(index))
					return nil, errors.New("the run is ending")
				}
				slotCtx, slotCancel := context.WithCancel(ctx)
				go func() {
					defer join.done()
					err := runReloadedSlot(bringUp, index, func() error {
						return provideWithProxy(slotCtx, index, settings)
					})
					if err != nil {
						logReloadedSlotStopped(settings, index, err)
					}
				}()
				return slotCancel, nil
			},
		)
		reloader.bindRunContext(ctx)
		reloader.slotIdentity = func(settings *connect.ProxySettings) string {
			return providerRegistrationSlot(slotIdentities, settings)
		}
		reloader.spawnGeneration = func(settings *connect.ProxySettings, generation uint64) (context.CancelFunc, <-chan struct{}, error) {
			if err := reloader.reserveAddress(settings); err != nil {
				return nil, nil, err
			}
			index := reloadSlotIndex.Add(1) - 1
			registerBackendSlot(int(index), settings)
			progress.admitLateSlot(providerRegistrationSlot(slotIdentities, settings))
			if !join.add() {
				unregisterBackendSlot(int(index))
				return nil, nil, errors.New("the run is ending")
			}
			slotCtx, slotCancel := context.WithCancel(ctx)
			slotDone := make(chan struct{})
			go func() {
				defer join.done()
				err := runReloadedSlot(bringUp, index, func() error {
					return provideWithProxy(slotCtx, index, settings)
				})
				// Closed before the bookkeeping below asks the reloader for its
				// lock: a reload may be holding that lock while it waits for
				// this very worker.
				close(slotDone)
				if err != nil {
					logReloadedSlotStopped(settings, index, err)
				}
				if reloader.workerExited(settings.Key(), generation) && err != nil && slotCtx.Err() == nil {
					retryFailedProxy(settings.Key())
				}
			}()
			return slotCancel, slotDone, nil
		}
		if direct != nil {
			// The control path for the native direct slot: every reload
			// re-reads the persisted operator toggle and starts or stops the
			// slot to match. The reloader only calls it - the slot stays
			// outside the reloader's registry and its failure history
			// (direct_slot.go).
			reloader.onReload = func() {
				applyDirectToggle(direct)
			}
		}
		reloader.onChange = func(keys []string) {
			// Both describe what this run is really serving: the OOM cap counts
			// running proxies, and the control surface is what
			// `proxy trim --preview` reads.
			setOOMCapRunningProxies(len(keys))
			controlRuntime.setRunningProxies(keys)
		}
		reloader.onApplied = func(applied []*connect.ProxySettings) {
			removalRoutes.remember(slotIdentities, applied)
			// The apply half of the h3 candidate set: desired() itself is a
			// pure read, so the ranking over the set this reload just applied
			// is noted here, and a ranking that moved relaunches the
			// identities that joined or left it.
			applyH3CandidateSet(applied, resolveH3Mode(globalControlState, currentProxyResolution()))
		}
		// Publish the slot owner for proxy audit's park (proxy_manager_audit_park.go):
		// the audit loop was started by the manager before this reloader
		// existed, so it resolves the pointer per tick and parks nothing until
		// it finds one. Clearing it is stop()'s job.
		currentMinerProxyReloader.Store(reloader)
	}

	// Launch ordering (W-02): v33's warmth/earnings prioritization
	// (proxy_manager_warmth.go) decides the order the provider goroutines
	// start in and the per-tier stagger between them, so the scarce auth-mint
	// slots go to the identities that can dial with a stored client JWT or
	// renew one in a single step, and within a tier the proven earners go
	// first. The direct slot is last in this schedule (it is not a proxy and
	// carries no warmth); the launch below starts it ahead of the proxies
	// (splitDirectLaunch), so scheduled order is not launch order for direct.
	// Each slot keeps its original index (direct stays index 0), so the
	// diagnostics label a provider by the slot it was configured as, exactly
	// as before.
	// Startup grading gate readiness hook (proxy_manager_gate.go): the
	// manager's active probe loops are held until the workers launched below
	// are up, and this is the moment their clocks (plateau, deadline) start
	// from. The hook never blocks and changes nothing about the launches.
	noteProviderWorkerLaunches()
	launchSlots := scheduleProxyLaunch(providers, self.proxySourceOf, "", slotIdentities)
	// Arm the warmup signal (proxy_manager_warmup.go): the hold releases
	// once every curated worker below has passed its stagger, so the URL
	// pool and the URL fetcher wait for an uncontested curated ramp, bounded
	// by urlWarmupLaunchGrace either way.
	curatedWarmup := 0
	for _, slot := range launchSlots {
		if slot.Settings == nil {
			// The direct slot carries no proxy settings and no ramp.
			continue
		}
		if warmupIsCurated(self.proxySourceOf[slot.Settings.Key()]) {
			curatedWarmup++
		}
	}
	noteCuratedWarmupTotal(curatedWarmup)
	// Start the bring-up heartbeat once the launch list is fixed; a run with
	// no slots closes it immediately.
	bringUp.start()
	defer bringUp.shutdown()
	results := make(chan error, len(providers))
	launchSlot := func(slot proxyLaunchSlot) {
		index := slot.Index
		proxySettings := slot.Settings
		// The backend health summary counts requests against this slot, so
		// the slot carries its index and the slot table carries its name.
		registerBackendSlot(int(index), proxySettings)
		baseDelay := slot.Delay
		staggerDuration := slot.Stagger
		// A proxy slot gets its own context, handed to the reloader: the
		// reloader now owns that identity, so a later reload that drops or
		// rotates it cancels this same context instead of leaving a second
		// provider for the identity running. The direct slot carries no
		// identity and keeps the run context.
		slotCtx := ctx
		generation := uint64(0)
		slotDone := make(chan struct{})
		if proxySettings != nil && reloader != nil {
			var slotCancel context.CancelFunc
			slotCtx, slotCancel = context.WithCancel(ctx)
			generation = reloader.seedGeneration(proxySettings, slotCancel, slotDone)
		}
		join.add()
		go func() {
			defer join.done()
			var result error
			defer func() {
				if cause := recover(); cause != nil {
					// Same recover, second registration: a panic in the slot
					// goroutine before it reaches provideWithProxy.
					captureIncidentBundle(incidentTriggerPanic,
						fmt.Sprintf("provider slot %d goroutine panicked: %v", index, cause), debug.Stack())
					if original, ok := cause.(error); ok {
						result = original
					} else {
						result = errors.New("provider worker panicked")
					}
				}
				if result != nil {
					if workProfile != nil || contractProfile != nil {
						// A complete launch cannot leave its other declared members
						// running after one actual owner failed admission.
						cancel()
					}
					reportProviderSlotFailure(ctx, output, bringUp, uint64(index), result)
				}
				// Every exit leaves the running tally, clean cancellation
				// included: the reloader removes a slot by cancelling its
				// context, so its worker returns context.Canceled and nothing
				// above would mark it stopped.
				bringUp.slotStopped(uint64(index))
				if proxySettings != nil && reloader != nil && generation != 0 {
					if reloader.workerExited(proxySettings.Key(), generation) && result != nil && slotCtx.Err() == nil {
						retryFailedProxy(proxySettings.Key())
					}
				}
				results <- result
			}()
			// Registered after the cleanup above, so it runs first: a reload
			// replacing this identity waits on it while holding the reloader's
			// lock, and the cleanup asks for that lock.
			defer close(slotDone)
			// The warmth-derived base delay plus a jittered per-slot stagger,
			// then the URL warmup hold. Both wait on the slot's own context:
			// a reload that retires this identity cancels slotCtx, and a wait
			// on the run context would keep the old worker (and the
			// replacement waiting for it) alive until the delay ended.
			if !awaitSlotLaunch(slotCtx, baseDelay, staggerDuration, self.proxySourceOf, proxySettings) {
				return
			}
			if proxySettings != nil {
				output.observe(providerStarted, uint64(index), true, nil, 0, nil)
				result = provideWithProxy(slotCtx, uint64(index), proxySettings)
				return
			}
			// The direct slot keeps one handle for the whole run (direct_slot.go).
			// serve() runs provideWithProxy while the operator toggle is on,
			// stops that launch when it goes off, and parks without returning so
			// the run stays up for a later `direct on`. It narrates its own
			// provider_started on every launch.
			if direct == nil {
				return
			}
			result = direct.serve()
		}()
	}

	// The direct slot launches first, so the extender has this box to itself
	// for one activation attempt, and the proxy slots are held for at most
	// extenderHeadStartCap after it (extender_head_start.go). Both halves sit
	// after READY=1 above, so the hold can never make systemd time the start
	// job out; a failure, the cap or a shutdown releases the proxies at once.
	// The proxies keep their scheduled order, delays and stagger; only the
	// direct slot moves ahead of them.
	directLaunch, proxyLaunchSlots := splitDirectLaunch(launchSlots)
	if directLaunch != nil {
		launchSlot(*directLaunch)
	}
	if extenderSettingEnabled(globalControlState) {
		extenderHeadStartWait(ctx, extenderHeadStartSources{
			directSlot:       directLaunch != nil,
			directEnabled:    directLaunch != nil && isDirectEnabled(),
			hotSwapCandidate: self.hotSwapCandidate,
			proxies:          len(proxyLaunchSlots),
			legacyAdopted:    len(legacyImport.adopted),
			storeOpen:        providerStoreOpenDuration(),
		})
	} else {
		extenderHeadStartSkip(extenderHeadStartDisabled, "extender role off")
	}
	for _, slot := range proxyLaunchSlots {
		launchSlot(slot)
	}
	proxiesLaunched.Store(true)
	// Apply reload triggers for the rest of the run, and stop whatever it
	// started on the way out: the reloader's slots are outside the launch
	// WaitGroup, so nothing else would end them. This starts after the launch
	// loop and before the join - the slots below run until the run ends.
	//
	// The watcher itself is supervised and joined: a panic in a reload must
	// restart the watcher (a bare goroutine would take the process down), and
	// the run must not return while it is still polling a trigger for a
	// process that no longer serves. The join is registered last, so it runs
	// first (LIFO) and the watcher is stopped before its slots are cancelled;
	// it cancels through the raw cancel func, so it cannot wait on a context
	// nobody has ended.
	if reloader != nil {
		reloadWatchDone := make(chan struct{})
		reloadReconcileDone := make(chan struct{})
		// The pool controller's pressure cut cancels through this same
		// reloader (proxy_manager_pressure.go): the controller is started by
		// the proxy manager, which runs before this reloader exists, so it
		// reads the installed one when a cut fires. Clearing it on the way out
		// keeps a late tick from cancelling into a pool this run no longer
		// serves.
		setPressureShedReloader(reloader)
		defer setPressureShedReloader(nil)
		// Publish the run's per-identity relaunch facility: an h3 mode change
		// reconnects the identities whose eligibility moved through the
		// reloader (see minerH3Relauncher), without a restart. Cleared on the
		// way out so a later offline read (CLI, tests) sees no run.
		clearH3Relauncher := installProvideH3Relauncher(ctx, reloader)
		defer clearH3Relauncher()
		if reloadPath, err := proxyReloadPath(); err == nil {
			go func() {
				defer close(reloadWatchDone)
				superviseLoop(ctx, newLoopRef("reloader_watch"), func() { reloader.watch(ctx, reloadPath, 0) }, nil)
			}()
			// The reconciler writes a trigger on its own cadence so a slot
			// left out of the pool by a failure is brought back without
			// waiting for an unrelated change.
			go func() {
				defer close(reloadReconcileDone)
				superviseLoop(ctx, newLoopRef("reloader_reconcile"), func() { runReloadReconciler(ctx) }, nil)
			}()
		} else {
			close(reloadWatchDone)
			close(reloadReconcileDone)
		}
		// The quality reaper can only cancel what the reloader owns, so it is
		// installed only when the reloader is (same condition: an unprofiled
		// run). It shares the reloader's slots and stops with the run's ctx.
		// It is a long-running ticker loop, so it runs under the supervisor: a
		// panic in one pass restarts it with backoff instead of leaving the run
		// without a reaper. Built once, so a restart resumes the same reaper
		// rather than a fresh one.
		reaper := newMinerDegradedReaper(reloader)
		reaperRef := newLoopRef("degraded_reaper")
		go func() {
			superviseLoop(ctx, reaperRef, func() { reaper.run(ctx) }, nil)
		}()
		defer reloader.stop()
		defer func() {
			rawCancel()
			<-reloadWatchDone
			<-reloadReconcileDone
		}()
	}
	if err := join.waitBounded(ctx, func() {
		quiesceForRun(ctx, reloader)
	}, providerShutdownGrace, func() {
		providerShutdownArmWatchdog(providerShutdownExitCode(quarantined.Load()))
	}, tlog); err != nil {
		// A worker ignored the cancel. The exit watchdog was armed before the
		// dump, so the defers below cannot hold the process. Stop waiting:
		// `results` may still be written, so it is left open, and the exit code
		// makes the supervisor start a clean process instead of leaving this one
		// half-dead.
		drainTimedOut = true
		providerShutdownCapture(fmt.Sprintf("workers did not drain within %s", providerShutdownGrace))
		critLog("SHUTDOWN: workers did not drain within %s; exiting\n", providerShutdownGrace)
		if quarantined.Load() {
			// the early return below skips the quarantine join further down, so
			// carry the same error here for a run that exits before the watchdog
			returnErr = errors.Join(returnErr, errProviderNetworkSignInQuarantined)
		}
		cancel()
		return errors.Join(returnErr, err)
	}
	cancel()
	close(results)
	var slotResults []error
	for result := range results {
		slotResults = append(slotResults, result)
		returnErr = errors.Join(returnErr, result)
	}
	if parent.Err() == nil {
		if noSlot := noSlotAuthenticatedError(int(authenticatedSlots.Load()), len(launchSlots), slotResults); noSlot != nil {
			tlog("[provider] %v\n", noSlot)
			returnErr = errors.Join(returnErr, noSlot)
			// A HotSwap candidate is a fresh process but not a fresh node:
			// the parent is still serving, so its failure must not touch the
			// persisted streak or ask for the terminal stop.
			var noSlotErr *providerNoSlotAuthenticatedError
			if !self.hotSwapCandidate && errors.As(noSlot, &noSlotErr) && noSlotErr.credentialsRejected {
				if stopErr := authBackoffTerminal(authBackoffNow(), noSlot.Error()); stopErr != nil {
					returnErr = errors.Join(returnErr, stopErr)
				}
			}
		}
	}
	// A handed-off parent must outlive the slots the yield cancelled: the drain
	// window keeps in-flight streams alive until the successor owns the
	// traffic, and the drain owns the exit. Without this the run would return
	// the moment the last yielded slot unwinds.
	waitForHotSwapDrain()
	// Join the sign-in renewal watcher before reading its verdict, so a
	// rejection it is still processing has set `quarantined` first (see
	// joinRenewal above).
	if stopErr := joinRenewal(); stopErr != nil {
		returnErr = errors.Join(returnErr, stopErr)
	}
	if quarantined.Load() {
		returnErr = errors.Join(returnErr, errProviderNetworkSignInQuarantined)
	}
	return returnErr
}

// reportProviderSlotFailure records a slot exit that is a genuine failure: the
// diagnostics event behind provider_worker_failed, and the bring-up strike. A
// cancellation is the routine way out — the run stops a slot by cancelling its
// context, and the reloader removes one the same way, so provideWithProxy
// returns context.Canceled and the tally records the slot as stopped — so it
// is not a worker failure and must not be reported as one.
func reportProviderSlotFailure(ctx context.Context, output *providerDiagnostics, bringUp *providerBringUpTracker, index uint64, result error) {
	if result == nil || ctx.Err() != nil || errors.Is(result, context.Canceled) || errors.Is(result, context.DeadlineExceeded) {
		return
	}
	output.observe(providerWorkerFailed, index, true, result, 0, nil)
	bringUp.workerFailed(index)
}

// slotClientStrategySettings is the one place a slot's client strategy
// settings are assembled: the proxy it dials through, whether the run's
// test-egress seam applies, the bandwidth counters its traffic is charged to,
// and the network space's QUIC endpoint (networkSpaceConnectSettings).
//
// Named rather than inlined so a test can read what the run asks of the sdk
// without standing up a slot (h3_packet_conn_test.go), the same reason
// swarmMemberDeviceSettings exists. The run keeps its own side effects on the
// result: the earnings publication and the leg observer's log sink.
//
// Two rules live here, both of them the reason a proxied slot cannot be built
// by hand at a call site:
//
//   - The test-egress seam is installed only while no proxy is configured. A
//     non-nil DialContextSettings bypasses ProxySettings in connect's dial path
//     (net.go), so installing it next to a proxy would leak that slot's dials
//     around the proxy. A proxied slot therefore starts with no
//     DialContextSettings of its own.
//   - The counters are keyed by proxy IDENTITY (address, or address+user for a
//     credentialed proxy), not by the bare address: two accounts behind one
//     gateway are different paid proxies, and a counter shared between them
//     would credit each identity with the other's bytes — the earnings store
//     and the per-proxy earn tracker both key by identity, and the control
//     report's totals are per proxy. The direct slot keeps index 0.
//
// The returned bw is the counter the caller must publish for the earnings
// loop, and proxyAddr the slot's proxy address ("" for the direct slot).
func slotClientStrategySettings(
	proxySettings *connect.ProxySettings,
	bwRegistry *bandwidth.ProxyRegistry,
	testEgressDialer *connect.DialContextSettings,
) (*connect.ClientStrategySettings, *bandwidth.ProxyBandwidth, string) {
	clientStrategySettings := connect.DefaultClientStrategySettings()
	clientStrategySettings.ProxySettings = proxySettings
	if proxySettings == nil {
		clientStrategySettings.DialContextSettings = testEgressDialer
	} else {
		// Only the direct slot keeps the extender network client and the gossip
		// node. Every slot builds its own network space and the SDK starts
		// both for each one, so with hundreds of proxy identities that is
		// hundreds of directories, clients and gossip nodes on one machine.
		clientStrategySettings.DisableExtenderNetwork = true
	}
	// Count through the proxy, not around it, and give the space's own QUIC
	// dialers (the api's alt-h3/alt-whodis carriers) the slot's proxy
	// endpoint: for a proxied slot the wrap builds the H3 packet conn factory
	// from that proxy, so no QUIC dial of this network space can open a host
	// socket under the proxied identity. A direct slot gets no factory and
	// keeps the engine's own socket. See networkSpaceConnectSettings.
	bw := bwRegistry.Register(0) // direct connection by default
	proxyAddr := ""
	if proxySettings != nil {
		proxyAddr = proxySettings.Address
		bw = bwRegistry.Register(proxyIdentityBandwidthIndex(proxySettings))
	}
	clientStrategySettings.ConnectSettings = networkSpaceConnectSettings(
		clientStrategySettings.ConnectSettings, proxySettings, bw, proxyAddr,
	)
	return clientStrategySettings, bw, proxyAddr
}

// errProviderNetworkSignInQuarantined ends a run whose rejected network
// sign-in was set aside (--quarantine-rejected-sign-in).
var errProviderNetworkSignInQuarantined = errors.New("the rejected network sign-in was set aside")

// providerQuarantinedExitCode tells the supervisor that this child set its
// rejected network sign-in aside (EX_TEMPFAIL): it signs in again and starts
// the child, without the crash backoff.
const providerQuarantinedExitCode = 75

// providerStartupRefusedExitCode ends a run that stopped at startup admission
// before any provider served. A supervisor (systemd Restart=on-failure, the
// miner image's own supervisor, provide --all-operators) must see the refusal
// as a failure and retry, never as a clean completion.
const providerStartupRefusedExitCode = 1

// errProviderStartupRefused marks a run whose retained custody was refused
// before any provider served (a 3.23-fix state the automatic import could not
// prove, a missing or mismatched key identity marker, an unusable key). The
// run's own error stays unwrap-able; this sentinel only selects the exit code.
var errProviderStartupRefused = errors.New("provider startup refused")

// registrationRefusalHint says how to proceed after a refusal that needs an
// explicit decision about this device's identity. The refusal itself is a safety
// rule and unchanged; the line it prints just did not say what to do next.
func registrationRefusalHint(err error) string {
	if err == nil {
		return ""
	}
	text := err.Error()
	if strings.Contains(text, "registration parent must be owned and not writable by other users") {
		dir, dirErr := providerStateDir()
		if dirErr != nil {
			dir = "~/.urnetwork"
		}
		return fmt.Sprintf("The state folder %s belongs to another user or can be changed by other users, so the provider won't keep its keys there. Make it private to the user that runs the provider, then start it again: %s", dir, stateDirFix(dir))
	}
	if !strings.Contains(text, "requires_explicit_recovery") {
		return ""
	}
	return `If this is a new device, register it on purpose: run "provider start" in a terminal, run "provider setup", or add --allow-client-registration to "provider provide". If it already had an identity, restore its state folder from backup instead.`
}

// providerStartupRefusalError keeps the refusal cause in the error chain while
// marking the run for the nonzero startup exit.
type providerStartupRefusalError struct{ cause error }

func (self *providerStartupRefusalError) Error() string { return self.cause.Error() }
func (self *providerStartupRefusalError) Unwrap() error { return self.cause }
func (self *providerStartupRefusalError) Is(target error) bool {
	return target == errProviderStartupRefused
}

// startupRefusal marks a pre-provider startup error as a refusal. A stop
// signal already cancelling the run is a clean stop, not a refusal: it keeps
// the bare error and the ordinary exit policy.
func startupRefusal(ctx context.Context, err error) error {
	if err == nil || ctx.Err() != nil {
		return err
	}
	return &providerStartupRefusalError{cause: err}
}

// errProviderNoSlotAuthenticated ends a run in which every launched slot
// failed and none authenticated. Without it the provide command returns
// normally and the process exits 0, which Restart=on-failure never restarts.
var errProviderNoSlotAuthenticated = errors.New("no provider slot authenticated")

// providerNoSlotAuthenticatedExitCode is a retryable failure: the slots could
// not reach or complete auth, and a restart may succeed.
const providerNoSlotAuthenticatedExitCode = 1

// errProviderAuthStopped is the terminal stop after repeated authentication
// refusals. The persisted streak, not a single run, owns the decision.
var errProviderAuthStopped = errors.New("authentication stopped after repeated refusals")

type providerNoSlotAuthenticatedError struct {
	tried  int
	top    string
	topNum int
	// credentialsRejected is true only when every slot failure was a
	// credential rejection or a rate-limit refusal, never a transient network
	// or protocol failure.
	credentialsRejected bool
}

func (self *providerNoSlotAuthenticatedError) Error() string {
	return fmt.Sprintf("%v: tried %d slots, top failure (%d): %s", errProviderNoSlotAuthenticated, self.tried, self.topNum, self.top)
}
func (self *providerNoSlotAuthenticatedError) Is(target error) bool {
	return target == errProviderNoSlotAuthenticated
}

// noSlotAuthenticatedError is non-nil only when slots were launched, none ever
// authenticated, and every slot ended with an error. A run with at least one
// authenticated slot (partial failure) keeps its existing exit behaviour, as
// does a run whose slots ended cleanly.
func noSlotAuthenticatedError(authenticated, tried int, results []error) error {
	if authenticated > 0 || tried == 0 || len(results) != tried {
		return nil
	}
	counts := map[string]int{}
	credentialsRejected := true
	var order []string
	for _, result := range results {
		if result == nil {
			return nil
		}
		if !authFailureCounts(result) {
			credentialsRejected = false
		}
		reason := result.Error()
		if len(reason) > 200 {
			reason = reason[:200]
		}
		if counts[reason] == 0 {
			order = append(order, reason)
		}
		counts[reason]++
	}
	top := order[0]
	for _, reason := range order {
		if counts[reason] > counts[top] {
			top = reason
		}
	}
	return &providerNoSlotAuthenticatedError{
		tried:               tried,
		top:                 top,
		topNum:              counts[top],
		credentialsRejected: credentialsRejected,
	}
}

// providerRunExitCode is the process exit code a run's error asks for, if any.
func providerRunExitCode(err error) (int, bool) {
	if errors.Is(err, errProviderNetworkSignInQuarantined) {
		return providerQuarantinedExitCode, true
	}
	if errors.Is(err, errProviderStartupRefused) {
		return providerStartupRefusedExitCode, true
	}
	if errors.Is(err, errProviderAuthStopped) {
		return minerExitAuthStopped, true
	}
	if errors.Is(err, errProviderShutdownTimeout) {
		return providerShutdownTimeoutExitCode, true
	}
	if errors.Is(err, errProviderNoSlotAuthenticated) {
		return providerNoSlotAuthenticatedExitCode, true
	}
	return 0, false
}

func wrapProviderShutdownFn(cancel context.CancelFunc, requested *atomic.Bool) context.CancelFunc {
	return func() {
		if requested != nil {
			requested.Store(true)
		}
		if cancel != nil {
			cancel()
		}
	}
}

// runStoppedCleanly reports whether a finished run may leave the clean-exit
// marker. A stop that somebody asked for is clean even when slots report errors
// as they unwind: with hundreds of slots one almost always does, and every
// restart then read "unclean". Workers that did not drain, a quarantined
// sign-in and a run that ended on its own stay unclean.
func runStoppedCleanly(returnErr error, asked, unasked, drainTimedOut bool) bool {
	if drainTimedOut || unasked || errors.Is(returnErr, errProviderNetworkSignInQuarantined) {
		return false
	}
	return returnErr == nil || asked
}

// providerRunFailureExitCode reports the exit code for a run that ended while
// nobody asked it to stop: no signal (ctx), no control-socket shutdown and no
// hot swap handoff. Such an end is a failure whether or not the run returned an
// error: a service unit runs provide with Restart=on-failure, so exiting 0
// leaves the miner stopped.
func providerRunFailureExitCode(ctx context.Context, shutdownRequested bool) (int, bool) {
	if ctx.Err() != nil || shutdownRequested || hotSwapDrainStarted() {
		return 0, false
	}
	return 1, true
}

// exitProviderRun terminates the process with code after settings.run reported
// a failure that must end it.
//
// os.Exit skips every deferred call, including the one that runs
// finishControlRun's shutdown flush, so the failure categories counted while the
// run went down -- a startup refusal, a worker panic, a refused capture profile,
// a quarantined sign-in -- would never reach disk. Those are precisely the
// events a crash-loop investigation needs, so the pending counts are written
// here, bounded and panic-proof: a state disk that is itself the reason the node
// is dying must not keep the process alive.
//
// exitFunc is the package's exit seam (hotswap.go's test hooks), so a test can
// drive this path and observe the code without taking the test binary down.
// providerShutdownExitCode picks the code the shutdown watchdog uses when a
// drain times out. Quarantine wins: 75 is the only code the supervisor reads as
// a deliberate quarantine, and exiting 1 would make it treat the incident as a
// generic crash and restart on the wrong policy.
func providerShutdownExitCode(quarantined bool) int {
	if quarantined {
		return providerQuarantinedExitCode
	}
	return providerShutdownTimeoutExitCode
}

func exitProviderRun(code int) {
	flushPersistentErrorsAtExit()
	exitFunc(code)
}

// exitProviderRunImmediate ends the process without the persistent-error flush.
// A shutdown that has already passed its bound must not be extended by a
// best-effort write: the flush waits up to persistentErrorExitFlushTimeout, and
// the incident bundle was captured before the watchdog is armed.
func exitProviderRunImmediate(code int) {
	exitFunc(code)
}

// Resolves the shared auth, network, proxy and provider state directory.
// URNETWORK_STATE_DIR overrides ~/.urnetwork; resolution creates no files.
func providerStateDir() (string, error) {
	if override := strings.TrimSpace(os.Getenv("URNETWORK_STATE_DIR")); override != "" {
		absolute, err := filepath.Abs(override)
		if err != nil {
			return "", err
		}
		return filepath.Clean(absolute), nil
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(home, ".urnetwork"), nil
}

// Resolves one file in the selected state directory without creating it.
// applyPersistedBaselineFlag puts the resolved `set baseline` value in force
// before the proxy manager can write its start mark. The full control-state load
// runs later and is untouched; this only reads the same file plus the queue
// urnet-tools leaves while the provider is stopped, for one key.
func applyPersistedBaselineFlag() {
	early, err := loadControlState()
	if err != nil {
		return
	}
	// A queued `set baseline ...` lands on this start, so the value that takes
	// effect has to be persisted-plus-queued: a queued off must stop the
	// recorder before the start mark exists, and a queued on or clear must beat
	// a persisted off. Only baseline ops are replayed here; the queue itself is
	// consumed later by mergePendingControlOverrides, so nothing is persisted or
	// removed at this point.
	if ops, err := loadPendingControlOps(); err == nil {
		for _, op := range ops {
			if op.Key != "baseline" {
				continue
			}
			switch op.Op {
			case "set":
				_ = early.setWithValue(op.Key, op.Value, SourcePending)
			case "clear":
				_ = early.clear(op.Key)
			}
		}
	}
	v, ok := early.get("baseline")
	if !ok {
		// Cleared, or never set: recording is on by default.
		baselineEnabled.Store(true)
		return
	}
	switch strings.ToLower(strings.TrimSpace(v)) {
	case "off", "0", "false", "no":
		baselineEnabled.Store(false)
	default:
		baselineEnabled.Store(true)
	}
}

func providerStatePath(name string) (string, error) {
	dir, err := providerStateDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, name), nil
}

// providerClientJwtPath gives each independently connected proxy provider a
// stable renewable client identity without placing proxy credentials in a
// filename. The direct (non-proxy) provider keeps the simple legacy-adjacent
// name. An address configured more than once hashes the full 3.23-fix
// identity (address + user), so two usernames at one host:port get distinct
// files, never one credential holding either identity; an address configured
// once keeps its historical name byte-identical.
func providerClientJwtPath(identities providerSlotIdentities, proxySettings *connect.ProxySettings) (string, error) {
	return providerStatePath(providerClientJwtName(identities, proxySettings))
}

// providerClientJwtName is the file name of a slot's client credential in its
// state directory.
func providerClientJwtName(identities providerSlotIdentities, proxySettings *connect.ProxySettings) string {
	if proxySettings == nil {
		return ".provider.jwt"
	}
	sum := identities.hash(proxySettings)
	return fmt.Sprintf(".provider-%x.jwt", sum[:8])
}

// providerExtenderKeyPath gives each provider slot its own extender identity.
// The identity also names the space's gossip peer, and one process runs one
// gossip node per slot. A single file shared by every slot made those nodes
// present one peer id to the mesh: they ignore each other's publications, and
// the ones that reach the operator under that id supersede each other's
// address set as fast as they publish. A slot keeps one identity across
// launches so an activated extender keeps the id its record names. The name
// follows the same slot identity as the client jwt path, so two usernames at
// one host:port never share one extender identity either.
func providerExtenderKeyPath(identities providerSlotIdentities, proxySettings *connect.ProxySettings) (string, error) {
	if proxySettings == nil {
		return providerStatePath(".provider.extender.key")
	}
	sum := identities.hash(proxySettings)
	return providerStatePath(fmt.Sprintf(".provider.extender-%x.key", sum[:8]))
}

// readProviderClientKeySeed loads the Ed25519 seed for the provider
// client's long-lived identity key from `~/.urnetwork/.provider.key`.
// Returns (nil, nil) when the file does not exist — a fresh install.
// The file is the raw 32-byte seed; no encoding.
func readProviderClientKeySeed() ([]byte, error) {
	p, err := providerStatePath(".provider.key")
	if err != nil {
		return nil, err
	}
	b, err := os.ReadFile(p)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	return b, err
}

// writeProviderClientKeySeed persists the Ed25519 seed to
// `~/.urnetwork/.provider.key` with 0600 permissions (sensitive
// material — anyone with this file can impersonate the provider
// against the platform identity layer).
func writeProviderClientKeySeed(seed []byte) error {
	p, err := providerStatePath(".provider.key")
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(p), 0700); err != nil {
		return err
	}
	return os.WriteFile(p, seed, 0600)
}

// providerDeviceKeyMaterial is the identity material the provider device is
// built with. The space keeps no local state, so the extender's keys live in
// the provider state directory and ride the key material:
//   - the extender identity seed (connect/EXTENDER.md B1, G2): without it the
//     role would activate under a new key every launch and the operator would
//     revoke the old one as fast as it publishes it.
//   - the file the lag.dev measurement key is kept in (lag.dev/PLAN.md C4),
//     which the role creates at its first start and asks the operator to
//     certify. Without it the role serves no measurement name, which left
//     lag.dev with no extender to offer.
func providerDeviceKeyMaterial(clientKeySeed []byte, certPem []byte, keyPem []byte, extenderKeySeed []byte) *sdk.DeviceLocalKeyMaterial {
	keyMaterial := sdk.NewDeviceLocalKeyMaterial(clientKeySeed, certPem, keyPem)
	keyMaterial.SetExtenderKeySeed(extenderKeySeed)
	if measurementKeyFile, err := providerStatePath(providerExtenderMeasurementKeyFileName); err == nil {
		keyMaterial.SetExtenderMeasurementKeyFile(measurementKeyFile)
	}
	return keyMaterial
}

// The provider state file of the extender's lag.dev measurement key: a PEM
// private key the sdk role writes 0600 when it is absent.
const providerExtenderMeasurementKeyFileName = ".provider.extender.measurement.key"

// readProviderExtenderKeySeed loads the ed25519 seed of this provider slot's
// extender identity from its state file -- `.provider.extender.key` for the
// direct provider, one per proxy slot otherwise (connect/EXTENDER.md B1).
// Returns (nil, nil) when the file does not exist -- a slot that has not been
// an extender yet. The file is the raw 32-byte seed; no encoding, exactly as
// the client key seed beside it.
func readProviderExtenderKeySeed(identities providerSlotIdentities, proxySettings *connect.ProxySettings) ([]byte, error) {
	p, err := providerExtenderKeyPath(identities, proxySettings)
	if err != nil {
		return nil, err
	}
	b, err := os.ReadFile(p)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	return b, err
}

// writeProviderExtenderKeySeed persists the extender identity seed of one
// provider slot to its state file with 0600 permissions (sensitive
// material -- anyone with this file can present this host's extender identity
// to the mesh and to the operator).
func writeProviderExtenderKeySeed(identities providerSlotIdentities, proxySettings *connect.ProxySettings, extenderKeySeed []byte) error {
	p, err := providerExtenderKeyPath(identities, proxySettings)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(p), 0700); err != nil {
		return err
	}
	// the seed is written on every slot start, and it almost never changes; an
	// unconditional durable write costs a temp file, two fsyncs and a directory
	// sync on a directory holding thousands of entries
	if existing, err := os.ReadFile(p); err == nil && bytes.Equal(existing, extenderKeySeed) {
		return nil
	}
	return writeLegacyImportStateFile(filepath.Dir(p), filepath.Base(p), extenderKeySeed)
}

var errProviderTlsBundleInvalid = errors.New("invalid TLS certificate bundle")

// Serializes the stored TLS bundle read, validity re-check, move-aside and
// write so a slot cannot move aside a fresh bundle another slot just saved.
var providerTlsBundleMu sync.Mutex

// loadProviderTlsCertAndKey loads the stored TLS bundle for a slot. If the
// bundle on disk is partial or corrupt, it moves the file aside with a
// timestamp so the slot keeps serving and regenerates a fresh bundle.
func loadProviderTlsCertAndKey() (certPem []byte, keyPem []byte) {
	certPem, keyPem, err := readProviderTlsCertAndKey()
	if err == nil {
		return certPem, keyPem
	}
	if errors.Is(err, errProviderTlsBundleInvalid) {
		if backupPath, moveErr := moveAsideInvalidProviderTlsBundle(); moveErr == nil && backupPath != "" {
			tlog("⚠️ [provider] %v; moved aside to %s and will regenerate.\n", err, backupPath)
		} else if moveErr != nil && !errors.Is(moveErr, os.ErrNotExist) {
			tlog("⚠️ [provider] %v; could not move aside (%v); will regenerate.\n", err, moveErr)
		}
		return nil, nil
	}
	tlog("⚠️ [provider] stored TLS certificate unreadable (%v); continuing and will regenerate.\n", err)
	return nil, nil
}

func moveAsideInvalidProviderTlsBundle() (string, error) {
	providerTlsBundleMu.Lock()
	defer providerTlsBundleMu.Unlock()
	p, err := providerStatePath(".provider.cert")
	if err != nil {
		return "", err
	}
	// Re-check under the lock after a stale invalid read: another slot may
	// already have moved the bad file aside and saved a good bundle.
	if _, _, err := readProviderTlsCertAndKeyLocked(); !errors.Is(err, errProviderTlsBundleInvalid) {
		if err != nil {
			return "", err
		}
		return "", nil
	}
	dst := fmt.Sprintf("%s.bad.%s", p, time.Now().UTC().Format("20060102T150405.000000000Z"))
	if err := os.Rename(p, dst); err != nil {
		return "", err
	}
	return dst, nil
}

// readProviderTlsCertAndKey loads the sequence-level TLS server cert
// chain and matching private key from `~/.urnetwork/.provider.cert`
// (PEM, leaf first, possibly chained) and the private key from the
// same file (the PEM blocks are concatenated: cert blocks first,
// then a single `PRIVATE KEY` block). Returns (nil, nil, nil) when
// the file does not exist.
func readProviderTlsCertAndKey() (certPem []byte, keyPem []byte, returnErr error) {
	providerTlsBundleMu.Lock()
	defer providerTlsBundleMu.Unlock()
	return readProviderTlsCertAndKeyLocked()
}

func readProviderTlsCertAndKeyLocked() (certPem []byte, keyPem []byte, returnErr error) {
	p, err := providerStatePath(".provider.cert")
	if err != nil {
		return nil, nil, err
	}
	b, err := os.ReadFile(p)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil, nil
	}
	if err != nil {
		return nil, nil, err
	}
	// Split into cert blocks and the private key block.
	rest := b
	for {
		block, next := pem.Decode(rest)
		if block == nil {
			break
		}
		// re-encode the block so the output is canonical PEM (one
		// trailing newline per block).
		blockPem := pem.EncodeToMemory(block)
		if block.Type == "CERTIFICATE" {
			certPem = append(certPem, blockPem...)
		} else {
			// First non-cert block (typically `PRIVATE KEY` or
			// `EC PRIVATE KEY`) is treated as the key. Stop after
			// the first key block.
			keyPem = blockPem
			break
		}
		rest = next
	}
	if len(certPem) == 0 || len(keyPem) == 0 {
		return nil, nil, fmt.Errorf("%s does not hold both a certificate and a private key: %w", p, errProviderTlsBundleInvalid)
	}
	if _, err := tls.X509KeyPair(certPem, keyPem); err != nil {
		return nil, nil, fmt.Errorf("%s holds a damaged certificate or key (%v): %w", p, err, errProviderTlsBundleInvalid)
	}
	return certPem, keyPem, nil
}

// writeProviderTlsCertAndKey persists the sequence-level TLS server
// cert and private key to `~/.urnetwork/.provider.cert` with 0600
// permissions. The cert blocks are written first, then the private
// key block, so the on-disk file is a self-contained PEM bundle.
func writeProviderTlsCertAndKey(certPem, keyPem []byte) error {
	providerTlsBundleMu.Lock()
	defer providerTlsBundleMu.Unlock()
	p, err := providerStatePath(".provider.cert")
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(p), 0700); err != nil {
		return err
	}
	out := make([]byte, 0, len(certPem)+len(keyPem))
	out = append(out, certPem...)
	out = append(out, keyPem...)
	if existing, err := os.ReadFile(p); err == nil && bytes.Equal(existing, out) {
		return nil
	}
	return atomicWriteFile(p, out, 0600)
}

type Status struct {
	diagnostics *providerDiagnostics
	progress    *providerProgressOwner
}

func (self *Status) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path == "/provider-progress" {
		serveProviderProgress(w, r, self.progress)
		return
	}
	type WarpStatusResult struct {
		Version       string                    `json:"version,omitempty"`
		ConfigVersion string                    `json:"config_version,omitempty"`
		Status        string                    `json:"status"`
		ClientAddress string                    `json:"client_address,omitempty"`
		Host          string                    `json:"host"`
		Diagnostics   *providerDiagnosticStatus `json:"diagnostics,omitempty"`
	}

	result := &WarpStatusResult{
		Version: RequireVersion(),
		// ConfigVersion: RequireConfigVersion(),
		Status:      "ok",
		Host:        RequireHost(),
		Diagnostics: self.diagnostics.snapshot(),
	}

	responseJson, err := json.Marshal(result)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.Write(responseJson)
}

func Host() (string, error) {
	host := os.Getenv("WARP_HOST")
	if host != "" {
		return host, nil
	}
	host, err := os.Hostname()
	if err == nil {
		return host, nil
	}
	return "", errors.New("WARP_HOST not set")
}

func RequireHost() string {
	host, err := Host()
	if err != nil {
		panic(err)
	}
	return host
}

func RequireVersion() string {
	if version := os.Getenv("WARP_VERSION"); version != "" {
		return version
	}
	return Version
}

// exitOnProxyError ends a proxy command whose change was not made. The message
// goes to stderr and the exit status tells a script that nothing was saved.
func exitOnProxyError(command string, err error) {
	if err != nil {
		fmt.Fprintf(os.Stderr, "%s: %v\n", command, err)
		os.Exit(1)
	}
}

func proxyAuthAdd(opts docopt.Opts) error {
	key, _ := opts.String("<key>")
	if key == "" {
		key, _ = opts.String("key")
	}
	user, _ := opts.String("<proxy_user>")
	if user == "" {
		user, _ = opts.String("proxy_user")
	}
	password, _ := opts.String("<proxy_password>")
	if password == "" {
		password, _ = opts.String("proxy_password")
	}

	// The overwrite prompt waits on the operator, so it runs before the proxy
	// lock is taken: holding the lock there would stall a startup for as long
	// as the prompt sits unanswered. The write below re-reads under the lock.
	stored, err := loadProxyConfigForEdit()
	if err != nil {
		return err
	}
	overwrite, _ := opts.Bool("-f")
	if _, ok := stored.Auths[key]; ok && !overwrite {
		fmt.Printf("auth key \"%s\" exists. Overwrite? [yN]\n", key)

		reader := bufio.NewReader(os.Stdin)
		confirm, _ := reader.ReadString('\n')
		if strings.ToLower(strings.TrimSpace(confirm)) != "y" {
			return nil
		}
		overwrite = true
	}

	conflict := false
	if err := updateProxyConfig(func(proxyConfig *ProxyConfig) bool {
		if _, ok := proxyConfig.Auths[key]; ok && !overwrite {
			conflict = true
			return false
		}
		if proxyConfig.Auths == nil {
			proxyConfig.Auths = map[string]*ProxyAuth{}
		}
		proxyConfig.Auths[key] = &ProxyAuth{
			User:     user,
			Password: password,
		}
		return true
	}); err != nil {
		return err
	}
	if conflict {
		return fmt.Errorf("another command added this auth key at the same time. Nothing was changed. Run the command again")
	}
	// Tell a running provider: its reloader applies the stored list on the
	// trigger, and without it the change waits for the next start.
	triggerProxyReload()
	return nil
}

func proxyAuthRemove(opts docopt.Opts) error {
	all, _ := opts.Bool("--all")
	key, _ := opts.String("<key>")
	if key == "" {
		key, _ = opts.String("key")
	}

	if err := updateProxyConfig(func(proxyConfig *ProxyConfig) bool {
		if all {
			clear(proxyConfig.Auths)
		} else {
			delete(proxyConfig.Auths, key)
		}
		return true
	}); err != nil {
		return err
	}
	// Tell a running provider: its reloader applies the stored list on the
	// trigger, and without it the change waits for the next start.
	triggerProxyReload()
	return nil
}

func proxyAdd(opts docopt.Opts) error {
	// File-backed providers (Workflow A: proxy.state.Source set by
	// --proxy_file, C-10) re-read that file on every reload, so additions must
	// land in THAT file; a write to the internal config is discarded by the
	// next reload. The paste hand-off (`proxy add --proxy_file=<tmp> -f`)
	// relies on this routing.
	if state, err := readProxyState(); err == nil && state.Source != "" {
		return proxyAddFileBacked(state.Source, opts)
	}

	stored, err := loadProxyConfigForEdit()
	if err != nil {
		return err
	}
	if err := checkProxyAuths(stored); err != nil {
		return err
	}
	allKeyAddress, err := proxyAddCollectAddresses(opts)
	if err != nil {
		return err
	}
	for _, raw := range allKeyAddress {
		if _, err := checkedProxyAddEntry(raw, stored.Auths); err != nil {
			return err
		}
	}
	force, _ := opts.Bool("-f")

	// Confirmations wait on the operator, so they run on a throwaway copy
	// before the proxy lock is taken: holding the lock across a prompt would
	// stall a startup for as long as it sits unanswered. The stored list is
	// then re-read and changed under the lock, with the answers already given.
	confirmed := map[string]bool{}
	if !force {
		if _, ok := applyProxyAdd(stored, allKeyAddress, func(address, user, password string) bool {
			fmt.Printf(
				"server %s exists with different key. Change key? [yN]\n",
				proxyServerForDisplay(address, user, password),
			)

			reader := bufio.NewReader(os.Stdin)
			confirm, _ := reader.ReadString('\n')
			server := canonicalProxyKey(address, user, password)
			confirmed[server] = strings.ToLower(strings.TrimSpace(confirm)) == "y"
			return confirmed[server]
		}); !ok {
			return nil
		}
	}

	var validationErr error
	var added []string
	if err := updateProxyConfig(func(proxyConfig *ProxyConfig) bool {
		if validationErr = checkProxyAuths(proxyConfig); validationErr != nil {
			return false
		}
		for _, raw := range allKeyAddress {
			if _, validationErr = checkedProxyAddEntry(raw, proxyConfig.Auths); validationErr != nil {
				return false
			}
		}
		var ok bool
		added, ok = applyProxyAdd(proxyConfig, allKeyAddress, func(address, user, password string) bool {
			return force || confirmed[canonicalProxyKey(address, user, password)]
		})
		if !ok {
			validationErr = fmt.Errorf("another command changed one of these servers at the same time. Nothing was changed. Run the command again")
		}
		return ok
	}); err != nil {
		return err
	}
	if validationErr != nil {
		return validationErr
	}
	// Printed after the save, so a failed write never reads as a success.
	for _, line := range added {
		fmt.Println(line)
	}
	// Tell a running provider: its reloader applies the stored list on the
	// trigger, and without it the change waits for the next start.
	triggerProxyReload()
	return nil
}

// applyProxyAdd adds each entry to proxyConfig. confirmChange is asked before
// an entry replaces a server stored under a different key; declining abandons
// the whole add and returns false. The returned lines announce the changes, for
// the caller to print once they are saved.
func applyProxyAdd(proxyConfig *ProxyConfig, allKeyAddress []string, confirmChange func(address, user, password string) bool) (added []string, ok bool) {
	if proxyConfig.Servers == nil {
		proxyConfig.Servers = map[string]string{}
	}

	for _, keyAddress := range allKeyAddress {
		entry := parseProxyEntry(keyAddress, proxyConfig.Auths)
		address, user, password := entry.address, entry.user, entry.password
		if proxyConfig.Auths != nil {
			if proxyAuth := proxyConfig.Auths[entry.key]; proxyAuth != nil {
				user = proxyAuth.User
				password = proxyAuth.Password
			}
		}

		// Registered auth keys stay keyed by address alone, preventing credential
		// duplication in dictionary keys and preserving auth rotation. Inline
		// credentials store the canonical host:port:user:pass.
		proxyKey := entry.address
		if entry.key == "" && (entry.user != "" || entry.password != "") {
			proxyKey = canonicalProxyKey(entry.address, entry.user, entry.password)
		}

		if currentKey, ok := proxyConfig.Servers[proxyKey]; ok && currentKey != entry.key {
			if !confirmChange(address, user, password) {
				return nil, false
			}
		}

		added = append(added, "added server "+proxyServerForDisplay(address, user, password))

		if entry.key == "" {
			replaceInlineProxyCredentials(proxyConfig, proxyKey, entry)
		}
		proxyConfig.Servers[proxyKey] = entry.key
	}
	return added, true
}

// checkedProxyAddEntry rejects malformed addresses without echoing input.
func checkedProxyAddEntry(raw string, auths map[string]*ProxyAuth) (proxyEntry, error) {
	if i := strings.Index(raw, "@"); i >= 0 {
		if _, found := auths[raw[:i]]; found && strings.Contains(raw[:i], ":") {
			return proxyEntry{}, fmt.Errorf("ambiguous registered key and userinfo; use an unambiguous key")
		}
	}
	entry := parseProxyEntry(raw, auths)
	host, port, err := net.SplitHostPort(entry.address)
	if err != nil || host == "" || strings.ContainsAny(host, "@ /\t\r\n") || !validProxyAddress(entry.address) {
		return proxyEntry{}, fmt.Errorf("invalid proxy address; expected host:port with optional credentials")
	}
	n, err := strconv.Atoi(port)
	if err != nil || n < 1 || n > 65535 {
		return proxyEntry{}, fmt.Errorf("invalid proxy port; expected 1-65535")
	}
	return entry, nil
}

// replaceInlineProxyCredentials drops the stored inline entries that the new
// entry supersedes. The password is not part of a proxy's identity (address
// plus user, connect.ProxySettings.Key), so an inline entry with the same
// address and user and a different password is the same proxy with a changed
// credential. Left in place it would be read back as a second copy of one
// identity, and which password reached the worker would depend on map order.
// A different user at the same address is a different account and is kept.
func replaceInlineProxyCredentials(proxyConfig *ProxyConfig, newKey string, entry proxyEntry) {
	for storedKey, authKey := range proxyConfig.Servers {
		if storedKey == newKey || authKey != "" {
			continue
		}
		stored := parseProxyEntry(storedKey, proxyConfig.Auths)
		if stored.key == "" && stored.address == entry.address && stored.user == entry.user {
			delete(proxyConfig.Servers, storedKey)
		}
	}
}

// proxyEntry is one proxy list entry after parsing.
type proxyEntry struct {
	// key is a registered auth key name, empty for inline credentials.
	key      string
	address  string
	user     string
	password string
}

// parseProxyEntry reads one proxy list entry. Two inline credential forms are
// accepted, and both keep working when a credential contains `:` or `@`:
//
//	user:pass@host:port
//	host:port:user:pass
//
// In the first form the split is the last `@` that leaves a `host:port`, so an
// `@` inside the password is not a separator; the userinfo splits at its first
// `:`, so the password may contain colons. In the second form the address is
// the first two fields, the user is the third, and everything after it is the
// password.
//
// A prefix that names a registered auth key is a key and takes precedence,
// which keeps historical `key@host:port` files working. A prefix with no colon
// that names no auth stays a key, as it always has.
func parseProxyEntry(keyAddress string, auths map[string]*ProxyAuth) proxyEntry {
	keyAddress = strings.TrimSpace(keyAddress)
	if i := strings.Index(keyAddress, "@"); 0 <= i {
		prefix := keyAddress[:i]
		if _, ok := auths[prefix]; ok {
			return proxyEntry{key: prefix, address: keyAddress[i+1:]}
		}
	}
	for i := strings.LastIndex(keyAddress, "@"); 0 <= i; i = strings.LastIndex(keyAddress[:i], "@") {
		if validProxyAddress(keyAddress[i+1:]) {
			userinfo := keyAddress[:i]
			if j := strings.Index(userinfo, ":"); 0 <= j {
				return proxyEntry{
					address:  keyAddress[i+1:],
					user:     userinfo[:j],
					password: userinfo[j+1:],
				}
			}
			return proxyEntry{key: userinfo, address: keyAddress[i+1:]}
		}
	}
	if n := proxyAddressLen(keyAddress); 0 < n && n < len(keyAddress) && keyAddress[n] == ":"[0] {
		rest := keyAddress[n+1:]
		if i := strings.Index(rest, ":"); 0 <= i {
			return proxyEntry{
				address:  keyAddress[:n],
				user:     rest[:i],
				password: rest[i+1:],
			}
		}
	}
	return proxyEntry{address: keyAddress}
}

// awaitSlotLaunch holds a startup worker through its launch pacing and, for an
// unproven URL-sourced proxy, the warmup hold. It reports false when slotCtx
// ended first, and then the worker must not launch: its supervisor, or the
// reload that retired it, has already given up on the slot.
func awaitSlotLaunch(slotCtx context.Context, baseDelay, stagger time.Duration, sourceOf map[string]string, settings *connect.ProxySettings) bool {
	if !backoffPacerWithDelay(baseDelay, stagger, slotCtx) || slotCtx.Err() != nil {
		return false
	}
	var source string
	if settings != nil {
		source = sourceOf[settings.Key()]
	}
	if warmupIsCurated(source) {
		noteCuratedWarmupLaunch()
	}
	// An unproven URL-sourced identity holds until the curated ramp completes
	// or the grace elapses (proxy_manager_warmup.go, the relay's warmup launch
	// gate); its curated peers are unaffected because each slot waits in its
	// own goroutine.
	if source == "url" && shouldDeferURLWarmupLaunch(source, settings.Key(), time.Now()) {
		if !waitURLWarmupHold(slotCtx) {
			return false
		}
	}
	return slotCtx.Err() == nil
}

// canonicalProxyKey is the one shape stored in the proxy config for inline
// credentials. Registered keys remain stored by address alone, preventing
// credential leakage into dictionary keys and preserving auth rotation.
func canonicalProxyKey(address string, user string, password string) string {
	if user == "" && password == "" {
		return address
	}
	return address + ":" + user + ":" + password
}

// proxyAddressLen returns the end of a leading host:port, or 0 when the text
// does not start with one. A bracketed IPv6 host is one address, not fields.
func proxyAddressLen(value string) int {
	hostEnd := 0
	if strings.HasPrefix(value, "[") {
		i := strings.Index(value, "]")
		if i < 0 {
			return 0
		}
		hostEnd = i + 1
	} else {
		i := strings.Index(value, ":")
		if i <= 0 {
			return 0
		}
		hostEnd = i
	}
	if len(value) <= hostEnd || value[hostEnd] != ":"[0] {
		return 0
	}
	portEnd := hostEnd + 1
	for portEnd < len(value) && "0"[0] <= value[portEnd] && value[portEnd] <= "9"[0] {
		portEnd += 1
	}
	if portEnd == hostEnd+1 {
		return 0
	}
	return portEnd
}

func validProxyAddress(value string) bool {
	return proxyAddressLen(value) == len(value)
}

func proxyRemove(opts docopt.Opts) error {
	// --match routes to the pattern collection/removal (v33 proxyRemove):
	// the pattern is matched against hosts in the internal config, the proxy
	// state and the URL cache, and persisted as a fetch exclusion.
	if pattern, _ := opts.String("--match"); pattern != "" {
		return proxyRemoveMatch(pattern, opts)
	}

	if all, _ := opts.Bool("--all"); all {
		// v33's remove --all is the full reset (clearProxyStores): the internal
		// config, proxy.state - Proxies and the ID counter - and the URL cache
		// and source list. A failure in one store does not undo the others.
		err := clearProxyStores()
		// a partial reset still changed the list: tell a running provider
		triggerProxyReload()
		return err
	}

	allKeyAddress := []string{}
	if allKeyAddressAny, ok := opts["<key_address>"]; ok {
		allKeyAddress = append(allKeyAddress, allKeyAddressAny.([]string)...)
	}

	if err := updateProxyConfig(func(proxyConfig *ProxyConfig) bool {
		if proxyConfig.Servers == nil {
			proxyConfig.Servers = map[string]string{}
		}

		for _, keyAddress := range allKeyAddress {
			entry := parseProxyEntry(keyAddress, proxyConfig.Auths)
			user, password := entry.user, entry.password
			if proxyConfig.Auths != nil {
				if auth := proxyConfig.Auths[entry.key]; auth != nil {
					user = auth.User
					password = auth.Password
				}
			}

			// Delete by exact address or canonical address:user:password
			delete(proxyConfig.Servers, entry.address)
			if user != "" || password != "" {
				delete(proxyConfig.Servers, canonicalProxyKey(entry.address, user, password))
			}

			// If removing by key@address, delete any server pointing to this key
			if entry.key != "" {
				for k, v := range proxyConfig.Servers {
					if v == entry.key && (k == entry.address || strings.HasPrefix(k, entry.address+":")) {
						delete(proxyConfig.Servers, k)
					}
				}
			}

			// If removing by address alone, remove all entries matching that address
			if entry.key == "" && entry.user == "" && entry.password == "" {
				for k := range proxyConfig.Servers {
					if k == entry.address || strings.HasPrefix(k, entry.address+":") {
						delete(proxyConfig.Servers, k)
					}
				}
			}
		}

		return true
	}); err != nil {
		return err
	}
	// Tell a running provider: its reloader applies the stored list on the
	// trigger, and without it the change waits for the next start.
	triggerProxyReload()
	return nil
}

type ProxyConfig struct {
	Auths map[string]*ProxyAuth `json:"auths"`
	// TODO is there a use case for multiple keys to the same address?
	// address -> key
	Servers map[string]string `json:"servers"`

	// unknownField is set when the file holds a field that a save would drop.
	unknownField bool
}

type ProxyAuth struct {
	User     string `json:"user"`
	Password string `json:"password"`
}

// readProxySettings returns the desired provider slots. It is manager-backed:
// when proxy.state exists the desired set is the manager's (operator config
// plus URL cache, capped by the operator trim target); a state directory the
// port has never touched falls back to the legacy <state>/proxy file.
func readProxySettings() []*connect.ProxySettings {
	return proxyManagerReadSettings()
}

// loadProxySettingsLegacy is the pre-port reader: the internal `<state>/proxy`
// config only. It stays the fallback for a fresh state directory and the
// internal-config reader used by the dead-proxy removal and desired-set
// queries. An error means the list is unknown, never that it is empty: a caller
// that compares it with the running proxies must skip, or it would stop every
// one of them.
func loadProxySettingsLegacy() ([]*connect.ProxySettings, error) {
	settings, _, err := loadInternalProxies(nil)
	return settings, err
}

// loadInternalProxies is resolveInternalProxies on the saved config.
func loadInternalProxies(kept map[serverAuthRef]*connect.ProxySettings) ([]*connect.ProxySettings, map[string][]string, error) {
	proxyConfig, err := loadProxyConfig()
	if err != nil {
		return nil, nil, err
	}
	if err := checkProxyAuths(proxyConfig); err != nil {
		// One bad entry must not stop the healthy proxies, so this is a
		// warning here. Only the command that would use the entry refuses.
		tlog("[proxy] warning: %v\n", err)
	}
	settings, authKeys := resolveInternalProxies(proxyConfig, kept)
	return settings, authKeys, nil
}

// proxySettingsOf is one slot's settings for each proxy server of a proxy
// configuration.
func proxySettingsOf(proxyConfig *ProxyConfig) []*connect.ProxySettings {
	settings, _ := resolveInternalProxies(proxyConfig, nil)
	return settings
}

// parseProxyAddress splits one stored proxy-config key into its parts. It
// accepts "host:port", "host:port:user:pass", and "user:pass@host:port";
// the shapes are decided by parseProxyEntry.
func parseProxyAddress(proxyAddress string) (address string, user string, password string) {
	entry := parseProxyEntry(proxyAddress, nil)
	return entry.address, entry.user, entry.password
}

func obfuscateUser(user string) string {
	if user == "" {
		return "<no user>"
	}
	return "***"
}

func obfuscatePassword(password string) string {
	if password == "" {
		return "<no password>"
	}
	return "***"
}

// Proxy selection follows the same state directory as its provider credentials.
func loadProxyConfig() (*ProxyConfig, error) {
	dir, err := providerStateDir()
	if err != nil {
		return nil, err
	}
	return readProxyConfigIn(dir)
}

// The proxy file of one state directory. Only a missing file is an empty
// config. Any other failure is returned, because a caller that edits the config
// would otherwise write an empty one over the operator's list.
func readProxyConfigIn(dir string) (*ProxyConfig, error) {
	return readProxyConfigAt(filepath.Join(dir, "proxy"))
}

func readProxyConfigAt(proxyPath string) (*ProxyConfig, error) {
	b, err := os.ReadFile(proxyPath)
	if errors.Is(err, os.ErrNotExist) {
		return &ProxyConfig{}, nil
	}
	if err != nil {
		return nil, fmt.Errorf("could not read the proxy config: %w", err)
	}

	return decodeProxyConfig(proxyPath, b)
}

// proxyConfigDecodeError names the damaged file and the position. It leaves the
// decoder's own text out: that text can quote the file, which holds passwords.
func proxyConfigDecodeError(proxyPath string, err error) error {
	position := ""
	var syntaxErr *json.SyntaxError
	var typeErr *json.UnmarshalTypeError
	if errors.As(err, &syntaxErr) {
		position = fmt.Sprintf(" near byte %d", syntaxErr.Offset)
	} else if errors.As(err, &typeErr) {
		position = fmt.Sprintf(" near byte %d", typeErr.Offset)
	}
	return proxyConfigDamagedError(proxyPath, position)
}

// checkProxyAuths refuses an auth key stored without credentials (a JSON null).
// Its proxies would be used without a login. The key is named only when it
// cannot be a pasted user:password.
func checkProxyAuths(proxyConfig *ProxyConfig) error {
	keys := make([]string, 0, len(proxyConfig.Auths))
	for key, auth := range proxyConfig.Auths {
		if auth == nil {
			keys = append(keys, key)
		}
	}
	if len(keys) == 0 {
		return nil
	}
	sort.Strings(keys)
	name := "an auth key"
	if !strings.Contains(keys[0], ":") {
		name = fmt.Sprintf("the auth key %q", keys[0])
	}
	return fmt.Errorf("%s in the proxy config has no credentials. Set them with 'proxy auth add <key> <proxy_user> <proxy_password> -f', or delete the key with 'proxy auth remove <key>'", name)
}

// saveProxyConfig replaces the selected directory's proxy configuration
// atomically. On an error the previous file is still in place.
func saveProxyConfig(proxyConfig *ProxyConfig) error {
	proxyPath, err := providerStatePath("proxy")
	if err != nil {
		return err
	}
	b, err := json.Marshal(proxyConfig)
	if err != nil {
		return fmt.Errorf("could not marshal the proxy config: %w", err)
	}
	if err := atomicWriteFile(proxyPath, b, 0600); err != nil {
		return fmt.Errorf("could not write the proxy config at %s: %w", proxyPath, err)
	}
	return nil
}

// addressHash returns a stable uint32 hash of a string,
// used as a proxy index for bandwidth tracking in v2026 where
// ProxySettings has no Index field.
//
// DESIGN ADAPTATION: The fork's connect.ProxySettings carried an int Index
// field assigned at proxy registration time. v2026 removed this —
// ProxySettings only has Network, Address, Auth. We hash the proxy identity
// to produce a stable integer key for the bandwidth registry. Collisions are
// acceptable (two proxies sharing a hash just share a counter) and rare
// for realistic proxy counts.
func addressHash(addr string) uint32 {
	var h uint32
	for i := 0; i < len(addr); i++ {
		h = h*31 + uint32(addr[i])
	}
	return h
}

// proxyIdentityBandwidthIndex is the bandwidth registry index for one proxy
// slot: the hash of the proxy IDENTITY key (address, or address+user for a
// credentialed proxy). Hashing the identity instead of the bare address keeps
// two accounts behind one gateway address on separate counters, so the
// earnings store and the earn tracker — which both key by identity — never
// credit one account with the other's billable bytes. The direct slot is not
// a proxy and keeps index 0.
func proxyIdentityBandwidthIndex(settings *connect.ProxySettings) int {
	if settings == nil {
		return 0
	}
	return int(addressHash(settings.Key()) & 0x7fffffff)
}

// logReloadedSlotStopped is the one place a runtime-added slot's exit is
// reported. Both reload spawn paths call it, so the identity key never reaches
// the line except through proxyKeyDisplay.
func logReloadedSlotStopped(settings *connect.ProxySettings, index uint64, err error) {
	if isHttpRequestAttemptsExhausted(err) {
		return
	}
	tlog("❌ [proxy] reloaded slot %s (provider %d) stopped: %v\n", proxyKeyDisplay(settings.Key()), index, err)
}
