package urnettools

import (
	"context"
	"runtime"
	"strings"
	"time"
)

// statusLingerCheckFn is the loginctl read behind the linger warning. It is a
// seam so a test does not run loginctl.
var statusLingerCheckFn = func(user string) (bool, error) {
	out, err := execWithTimeout(context.Background(), 5*time.Second, "loginctl", "show-user", user, "-p", "Linger", "--value")
	return strings.TrimSpace(string(out)) == "yes", err
}

// statusLingerApplicable reports whether a provider's account needs lingering:
// a systemd user unit under systemd, on Linux, for a named user.
func statusLingerApplicable(p Provider) bool {
	return runtime.GOOS == "linux" && p.Unit != "" && p.Supervisor != "openrc" && p.User != "" && isUserUnit(p.Unit)
}
