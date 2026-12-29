package urnettools

import (
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/spf13/cobra"
)

func newExtenderCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "extender",
		Short: "show, toggle, or set up the extender role",
		Long: "Manage the extender role, which relays censored clients over TCP 443\n" +
			"(required), UDP 443, and UDP 4053. It is on by default and earns no payout.\n" +
			"Run 'extender about' (works with the provider stopped) for details on ports,\n" +
			"firewall rules, IPv6, and Docker. In Docker this command is unavailable: read\n" +
			"`docker logs <container> | grep 🌉` and set URNETWORK_EXTENDER=off to disable it.",
		Example: "  urnet-tools extender status\n  urnet-tools extender setup",
	}
	cmd.AddCommand(newExtenderStatusCmd(), newExtenderSetupCmd(), newExtenderAboutCmd(), newExtenderSwitchCmd("on"), newExtenderSwitchCmd("off"), newExtenderSecretsCmd(), newExtenderPrivateCmd())
	return cmd
}

func newExtenderSecretsCmd() *cobra.Command {
	return &cobra.Command{
		Use:                "secrets [status|set|clear]",
		Short:              "make this extender private with one or more shared secrets",
		Long:               "Manage this extender's shared secrets. Secrets are read from stdin or --from-file, never argv.",
		Example:            "  urnet-tools extender secrets status\n  urnet-tools extender secrets set --from-file secrets.txt",
		DisableFlagParsing: true,
		RunE: func(cmd *cobra.Command, args []string) error {
			if hasHelpFlag(args) {
				return cmd.Help()
			}
			return cmdExtenderSecrets(append([]string{"secrets"}, args...))
		},
	}
}

func newExtenderPrivateCmd() *cobra.Command {
	return &cobra.Command{
		Use:                "private [status|set <address>|clear]",
		Short:              "make the provider use a private extender by address and shared secret",
		Long:               "Manage the provider's client-side private extender override. The secret is read from stdin or --from-file, never argv.",
		Example:            "  urnet-tools extender private status\n  urnet-tools extender private set extender.example.com --from-file secret.txt",
		DisableFlagParsing: true,
		RunE: func(cmd *cobra.Command, args []string) error {
			if hasHelpFlag(args) {
				return cmd.Help()
			}
			return cmdExtenderPrivate(append([]string{"private"}, args...))
		},
	}
}

func newExtenderSwitchCmd(action string) *cobra.Command {
	aliases := []string{"enable"}
	if action == "off" {
		aliases = []string{"disable"}
	}
	return &cobra.Command{Use: action + " [target]", Aliases: aliases, Short: "turn the extender role " + action, Long: "Turn the direct slot extender role " + action + " and save the setting for later starts.", Example: "  urnet-tools extender " + action, DisableFlagParsing: true, RunE: func(cmd *cobra.Command, args []string) error {
		if hasHelpFlag(args) {
			return cmd.Help()
		}
		dryRun := false
		filtered := make([]string, 0, len(args))
		for _, arg := range args {
			if arg == "-n" || arg == "--dry-run" {
				dryRun = true
			} else {
				filtered = append(filtered, arg)
			}
		}
		target, rest, err := parseTargetFlags(filtered)
		if err != nil {
			return err
		}
		if len(rest) != 0 {
			return fmt.Errorf("unexpected argument %q", rest[0])
		}
		providers := Discover()
		p, _, err := selectTargetOrSoleAccessible(providers, target, false)
		if err != nil {
			return err
		}
		return applySetOverride(p, "extender", action, dryRun)
	}}
}

func newExtenderStatusCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:                "status",
		Short:              "show the live extender observation from the control socket",
		Long:               "Show the current extender observation from the provider control socket. This command takes no flags.",
		Example:            "  urnet-tools extender status",
		DisableFlagParsing: true,
		RunE: func(cmd *cobra.Command, args []string) error {
			if len(args) == 1 && (args[0] == "--help" || args[0] == "-h") {
				return cmd.Help()
			}
			if len(args) != 0 {
				return fmt.Errorf("unknown argument: %s", args[0])
			}
			provs, err := extenderStatusProviders()
			if err != nil {
				return err
			}
			return runExtenderStatus(os.Stdout, provs)
		},
	}
	cmd.SetHelpTemplate(extenderLeafHelp)
	return cmd
}

// discoverProvidersFn is Discover behind a seam so the status resolution is
// testable without a real host inventory.
var discoverProvidersFn = Discover

// extenderStatusProviders names the providers whose control sockets `extender
// status` asks. The command takes no flags, so the target is whatever the host
// makes unambiguous: the sole (or sole accessible, or default) provider, else
// every discovered provider, else the invoking user's own state directory.
func extenderStatusProviders() ([]Provider, error) {
	providers := discoverProvidersFn()
	if len(providers) == 0 {
		home, err := os.UserHomeDir()
		if err != nil {
			return nil, err
		}
		return []Provider{{StateDir: filepath.Join(home, ".urnetwork")}}, nil
	}
	if p, _, err := selectTargetOrSoleAccessible(providers, Target{}, false); err == nil {
		return []Provider{p}, nil
	}
	return providers, nil
}

// runExtenderStatus prints one extender block per provider. A provider whose
// socket gives no observation is reported as unavailable and makes the command
// exit non-zero: nothing is inferred from state files or logs.
func runExtenderStatus(w io.Writer, provs []Provider) error {
	fmt.Fprintln(w, udp53ThresholdStatus(portRoutePlatformFn(), portRouteReadFileFn))
	var firstErr error
	unavailable := 0
	for _, p := range provs {
		reading, err := socketExtenderFn(p)
		if err == nil && reading == nil {
			err = fmt.Errorf("extender observation unavailable on control socket")
		}
		if err != nil {
			unavailable++
			if firstErr == nil {
				firstErr = err
			}
			if len(provs) > 1 {
				fmt.Fprintf(w, "\n%s: extender unavailable: %v\n", providerLabel(p), err)
			}
			if route := detectBindRoute(p.Binary, p.User); route != "" {
				if len(provs) == 1 {
					fmt.Fprintln(w, "\nExtender: unavailable")
				}
				fmt.Fprintf(w, "  Port route:        %s\n", route)
			}
			continue
		}
		if len(provs) > 1 {
			fmt.Fprintf(w, "\n%s", providerLabel(p))
		}
		if reading.BindRoute == "" {
			reading.BindRoute = detectBindRoute(p.Binary, p.User)
		}
		formatExtenderBlock(w, *reading)
	}
	switch {
	case unavailable == 0:
		return nil
	case len(provs) == 1:
		return firstErr
	}
	return fmt.Errorf("extender unavailable on %d of %d providers: %w", unavailable, len(provs), firstErr)
}

const extenderLeafHelp = "{{.Long}}\n\nUsage:\n  {{.CommandPath}}\n\nExamples:\n{{.Example}}\n"

const extenderSetupUsage = "usage: urnet-tools extender setup [-y|--yes] [-f|--force] [-n|--dry-run] [--route=sysctl|capability|skip] [--udp53] [target]"

// parseExtenderSetupArgs parses flags specific to `urnet-tools extender setup`.
func parseExtenderSetupArgs(args []string) (yes, dryRun bool, route string, target Target, err error) {
	var filtered []string
	setRoute := func(v string) error {
		route = strings.ToLower(strings.TrimSpace(v))
		if route != "sysctl" && route != "capability" && route != "skip" {
			return fmt.Errorf("%s (invalid route %q; must be sysctl, capability, or skip)", extenderSetupUsage, route)
		}
		return nil
	}
	for i := 0; i < len(args); i++ {
		tok := args[i]
		switch {
		case tok == "-y" || tok == "--yes" || tok == "-f" || tok == "--force":
			yes = true
		case tok == "-n" || tok == "--dry-run":
			dryRun = true
		case tok == "--route" && i+1 < len(args):
			i++
			if err := setRoute(args[i]); err != nil {
				return false, false, "", Target{}, err
			}
		case strings.HasPrefix(tok, "--route="):
			if err := setRoute(strings.TrimPrefix(tok, "--route=")); err != nil {
				return false, false, "", Target{}, err
			}
		default:
			filtered = append(filtered, tok)
		}
	}
	target, rest, err := parseTargetFlags(filtered)
	if err != nil {
		return false, false, "", Target{}, err
	}
	for _, tok := range rest {
		if strings.EqualFold(strings.TrimSpace(tok), "setup") {
			continue
		}
		return false, false, "", Target{}, fmt.Errorf("%s (unexpected %q)", extenderSetupUsage, tok)
	}
	return yes, dryRun, route, target, nil
}

var runExtenderSetupFn = RunExtenderSetup

func cmdExtenderSetup(args []string) error {
	var filtered []string
	udp53, explicitYes := false, false
	for _, arg := range args {
		if arg == "--udp53" {
			udp53 = true
			continue
		}
		if arg == "--yes" || arg == "-y" {
			explicitYes = true
		}
		filtered = append(filtered, arg)
	}
	yes, dryRun, route, target, err := parseExtenderSetupArgs(filtered)
	if udp53 {
		yes = explicitYes
	}
	if err != nil {
		return err
	}
	argv := []string{"extender", "setup"}
	for i, tok := range args {
		if i == 0 && strings.EqualFold(strings.TrimSpace(tok), "setup") {
			continue
		}
		argv = append(argv, tok)
	}
	return runExtenderSetupFn(ExtenderSetupOptions{
		UDP53:  udp53,
		Yes:    yes,
		Force:  yes,
		DryRun: dryRun,
		Route:  route,
		Target: target,
		Stdout: os.Stdout,
		Stderr: os.Stderr,
		Argv:   argv,
	})
}

func newExtenderSetupCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:                "setup [-y|--yes] [-f|--force] [-n|--dry-run] [--route=sysctl|capability|skip] [--udp53] [target]",
		Short:              "configure extender host privileges once",
		Long:               "Configure host privileges for the extender role once. Check port 443 occupancy, the route that lets an unprivileged provider bind it, and host firewall rules. The route is a sysctl drop-in or a file capability on the binary. Use --route to select one, or answer the terminal prompt when it is missing. The command prints the exact commands needed and asks for confirmation before making changes. Use -y/--yes for non-interactive runs. UDP 53 is optional. On Linux, --udp53 with the sysctl route lets all local users bind ports 53 to 1023. Manage firewall access separately. FreeBSD extender setup is untested and prints manual instructions only.",
		Example:            "  urnet-tools extender setup\n  urnet-tools extender setup --yes\n  urnet-tools extender setup --dry-run\n  urnet-tools extender setup --route=sysctl --yes",
		DisableFlagParsing: true,
		RunE: func(cmd *cobra.Command, args []string) error {
			if len(args) == 1 && (args[0] == "--help" || args[0] == "-h") {
				return cmd.Help()
			}
			return cmdExtenderSetup(args)
		},
	}
	cmd.SetHelpTemplate(extenderLeafHelp)
	return cmd
}
