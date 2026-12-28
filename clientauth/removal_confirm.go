package clientauth

import (
	"errors"
	"sync/atomic"
)

// A refresh refusal alone does not say that a client is gone: an expired or
// revoked session, or a bad gateway answer, looks the same. Removing a saved
// credential loses the client's history, so it needs a second answer that
// names this client. The provider supplies that check.

// ErrRemovalNotConfirmed means the credential was kept.
var ErrRemovalNotConfirmed = errors.New("the platform did not confirm that this client was removed; the saved login is kept")

var removalCheck atomic.Pointer[func(clientPath string) bool]

// SetRemovalCheck installs the check. It returns true only when the platform
// says that the client saved at clientPath does not exist. With no check every
// rejection is accepted, as before.
func SetRemovalCheck(check func(clientPath string) bool) (restore func()) {
	old := removalCheck.Swap(&check)
	return func() { removalCheck.Store(old) }
}

func confirmRemoval(clientPath string) error {
	check := removalCheck.Load()
	if check == nil || *check == nil || (*check)(clientPath) {
		return nil
	}
	return ErrRemovalNotConfirmed
}
