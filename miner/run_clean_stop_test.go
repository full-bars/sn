package miner

import (
	"context"
	"errors"
	"testing"
)

func TestRunStoppedCleanly(t *testing.T) {
	slotErr := errors.Join(errors.New("slot"), context.Canceled)
	for _, c := range []struct {
		name                          string
		err                           error
		asked, unasked, drainTimedOut bool
		want                          bool
	}{
		{name: "asked, slots report errors", err: slotErr, asked: true, want: true},
		{name: "asked, no errors", asked: true, want: true},
		{name: "ended on its own with errors", err: slotErr},
		{name: "unasked without error", unasked: true},
		{name: "workers did not drain", asked: true, drainTimedOut: true},
		{name: "quarantined", err: errProviderNetworkSignInQuarantined, asked: true},
	} {
		if got := runStoppedCleanly(c.err, c.asked, c.unasked, c.drainTimedOut); got != c.want {
			t.Errorf("%s: got %v, want %v", c.name, got, c.want)
		}
	}
}
