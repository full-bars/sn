package miner

import (
	"slices"
	"strings"

	"github.com/docopt/docopt-go"
)

// liftDegradedDuration turns `proxy remove-dead --degraded=<duration>` into the
// bare flag and returns the duration. docopt-go cannot take a value on a flag
// declared as --degraded[=<duration>], so the documented spelling would be
// refused. Every other command line is returned unchanged.
func liftDegradedDuration(args []string) ([]string, string) {
	if !slices.Contains(args, "proxy") || !slices.Contains(args, "remove-dead") {
		return args, ""
	}
	out := slices.Clone(args)
	duration := ""
	for i, arg := range out {
		if arg == "--" {
			break
		}
		if value, ok := strings.CutPrefix(arg, "--degraded="); ok && value != "" {
			out[i] = "--degraded"
			duration = value
		}
	}
	return out, duration
}

// restoreDegradedDuration puts the lifted duration back into the options.
func restoreDegradedDuration(opts docopt.Opts, duration string) {
	if duration != "" {
		opts["--degraded"] = duration
	}
}
