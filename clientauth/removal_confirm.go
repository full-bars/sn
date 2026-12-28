package clientauth

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"time"
)

// A refresh refusal alone does not say that a client is gone: an expired or
// revoked session, or a bad gateway answer, looks the same. Removing a saved
// credential loses the client's history, so it needs a second answer that
// names this client. The provider supplies that check.

// ErrRemovalNotConfirmed means the credential was kept.
var ErrRemovalNotConfirmed = errors.New("the platform did not confirm that this client was removed; the saved login is kept")

var removalCheck atomic.Pointer[func(context.Context, string) bool]

// SetRemovalCheck installs the check. It returns true only when the platform
// says that the client saved at clientPath does not exist. With no check every
// rejection is accepted, as before.
func SetRemovalCheck(check func(clientPath string) bool) (restore func()) {
	if check == nil {
		return SetRemovalCheckContext(nil)
	}
	return SetRemovalCheckContext(func(_ context.Context, path string) bool { return check(path) })
}

// SetRemovalCheckContext lets a startup confirmation yield its admission permit.
// SDK callbacks use the enclosing run context.
func SetRemovalCheckContext(check func(context.Context, string) bool) func() {
	old := removalCheck.Swap(&check)
	return func() { removalCheck.Store(old) }
}

// confirmRemoval returns the credential the platform confirmed as removed.
// The caller checks it again with sameCredential before it deletes. The token
// is empty when no check is installed.
func confirmRemoval(clientPath string) (string, error) { return confirmRemovalContext(nil, clientPath) }

func confirmRemovalContext(ctx context.Context, clientPath string) (string, error) {
	check := removalCheck.Load()
	if check == nil || *check == nil {
		return "", nil
	}
	token, err := ReadToken(clientPath)
	if err != nil || !(*check)(ctx, clientPath) {
		return "", ErrRemovalNotConfirmed
	}
	return token, sameCredential(clientPath, token)
}

// sameCredential refuses when the saved login is no longer the confirmed one.
func sameCredential(clientPath, confirmed string) error {
	if confirmed == "" {
		return nil
	}
	if token, err := ReadToken(clientPath); err != nil || token != confirmed {
		return ErrRemovalNotConfirmed
	}
	return nil
}

// RemovalProof keeps the client and its owner available for a later reissue.
// A damaged index can lack a readable ID.
type RemovalProof struct {
	Network   string
	Client    string
	Checked   time.Time
	Damaged   bool
	Confirmed bool `json:"confirmed,omitempty"`
	// NetworkFingerprint ties a session rejection to the network sign-in
	// that saw it, so a new sign-in unblocks while renewals keep blocking.
	// A proof without it (a confirmed removal awaiting reissue) blocks any
	// sign-in.
	NetworkFingerprint string `json:"network_fingerprint,omitempty"`
}

func (proof RemovalProof) marker() []byte {
	data, _ := json.Marshal(proof)
	return data
}

// rejectExpected compares custody while holding the registration lock. An
// empty expected token means that the credential must still be absent.
func rejectExpected(store *registrationStore, path, expected string, proof RemovalProof, current func() bool, publish func() error) error {
	name := filepath.Base(path)
	raw, err := store.read(name)
	if expected == "" {
		if !errors.Is(err, os.ErrNotExist) {
			return ErrRemovalNotConfirmed
		}
	} else if err != nil || strings.TrimSpace(string(raw)) != expected {
		return ErrRemovalNotConfirmed
	}
	if !current() {
		return ErrRemovalNotConfirmed
	}
	// A pending allocation must be reconciled first. Otherwise its replay
	// could overwrite this newer rejection.
	if _, err := store.read(name + ".registration.handoff"); !errors.Is(err, os.ErrNotExist) {
		return ErrRemovalNotConfirmed
	}
	proof.Confirmed = true
	if err := store.write(filepath.Base(rejectionPath(path)), proof.marker()); err != nil {
		return err
	}
	// Leave the proof in place even on a failed rename. The login and
	// credential are still intact but neither authorizes fresh creation.
	if publish != nil {
		if err := publish(); err != nil {
			return err
		}
	}
	return store.remove(name)
}

// removalMarker retains the identity from the exact credential checked by
// confirmRemoval. Older callers without a removal check keep their marker.
// networkFingerprint ties the marker to the network sign-in, empty for a
// confirmed removal that blocks any sign-in.
func removalMarker(confirmed, fallback, networkFingerprint string) []byte {
	identity, err := registrationIdentity(confirmed)
	if err != nil || identity.clientId == "" || identity.NetworkId == "" {
		return []byte(fallback)
	}
	return RemovalProof{Client: identity.clientId, Network: identity.NetworkId, Checked: time.Now(), NetworkFingerprint: networkFingerprint}.marker()
}

// ReplacementCheck runs after custody has read the sign-in and the marker.
// A reissued login restores this client and cancels creation.
type ReplacementCheck func(account string, marker []byte) (string, error)
