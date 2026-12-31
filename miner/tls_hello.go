package miner

import (
	"errors"
	"fmt"
	"io/fs"
	"strings"

	"github.com/urnetwork/connect"
)

var tlsHelloValueError = errors.New("tls_hello: must be go or chrome (off or on also work)")

func canonicalTlsHelloValue(value string) (string, bool) {
	switch strings.ToLower(strings.TrimSpace(value)) {
	case "chrome", "on":
		return "on", true
	case "go", "off":
		return "off", true
	default:
		return "", false
	}
}

func resolveTlsHelloChrome(state *controlState) bool {
	value, _ := state.get("tls_hello")
	// Persisted values use the control key's vocabulary. An unrecognized
	// value falls back to the environment just as an absent key does.
	value, _ = canonicalTlsHelloValue(value)
	return connect.ResolveTlsClientHelloFingerprint(value) == connect.TlsClientHelloFingerprintChrome
}

// initTlsHelloForCommand reads the stored and queued settings before CLI
// dispatch. One-shot commands such as auth and claim may dial without ever
// reaching the provider's startup replay. Only the provider consumes the queue.
func initTlsHelloForCommand() {
	state, stateErr := loadControlState()
	if stateErr != nil {
		state = newControlState()
	}
	// a host with no state folder yet has no queue: nothing to warn about
	if err := replayPendingTlsHello(state); err != nil && !errors.Is(err, fs.ErrNotExist) {
		tlog("⚠️ [control] tls_hello queued overrides could not be read: %s\n", err)
	}
	connect.SetTlsClientHelloChrome(resolveTlsHelloChrome(state))
	// These commands resolve names too, so the DNS backup setting holds for
	// them. A claimed batch counts, the same as a queued op.
	queueErr := replayPendingKey(state, "dns_backup")
	if errors.Is(queueErr, fs.ErrNotExist) {
		queueErr = nil
	}
	value := dnsBackupValue(state)
	if stateErr != nil || queueErr != nil {
		cause := ""
		switch {
		case stateErr != nil && queueErr != nil:
			cause = fmt.Sprintf("provider_state.json: %v; queued overrides: %v", stateErr, queueErr)
		case stateErr != nil:
			cause = fmt.Sprintf("provider_state.json: %v", stateErr)
		default:
			cause = fmt.Sprintf("queued overrides: %v", queueErr)
		}
		tlog("⚠️ [control] dns_backup setting could not be read: %s; in force: %s\n", cause, value)
	}
	connect.SetDohBackupEnabled(dnsBackupEnabledValue(value))
	regionErr := replayPendingKey(state, connectionRegionKey)
	if errors.Is(regionErr, fs.ErrNotExist) {
		regionErr = nil
	}
	if stateErr != nil || regionErr != nil {
		connect.RequireEncryptedPlatformDNS()
		tlog("⚠️ [control] connection_region setting could not be read; using encrypted DNS only for platform names\n")
	} else {
		setConnectionRegion(regionCode(connectionRegionValue(state)))
	}
}

// replayPendingTlsHello applies the tls_hello ops that urnet-tools queued while
// no provider was running to the in-memory state, so a `set tls-hello go` made
// on a stopped or fresh node holds for auth and claim too. It reads the files
// and leaves them in place: provide() still merges and removes them later.
func replayPendingTlsHello(state *controlState) error {
	return replayPendingKey(state, "tls_hello")
}

// replayPendingKey applies what the queue plan says about one key to the
// in-memory state without consuming the files. A claimed batch without a
// receipt has not landed yet, and a later socket write overrides what it
// superseded, so both decisions come from the same plan the startup merge
// executes. A read error in the middle of the plan is returned so a caller can
// warn that the setting fell back to its default.
func replayPendingKey(state *controlState, key string) error {
	dir, err := controlStateDir()
	if err != nil {
		return err
	}
	return replayPendingKeyFrom(state, key, dir)
}

func replayPendingKeyFrom(state *controlState, key string, dir string) error {
	if state == nil {
		return nil
	}
	snap := state.snapshotValues()
	plan := planControlOverlay(dir, snap.claims)
	overlay := controlOverlayValues(snap.values, plan, snap.superseded, snap.supersededKeys)
	if value, ok := overlay[key]; ok {
		if stored, exists := snap.values[key]; !exists || stored != value {
			_ = state.setWithValue(key, value, SourcePending)
		}
	} else if _, exists := snap.values[key]; exists {
		_ = state.clear(key)
	}
	return plan.StopErr
}

type nodeTlsHello struct {
	Hello         string `json:"hello"`
	ChromeVersion int    `json:"chrome_version"`
}

func currentTlsHello() nodeTlsHello {
	hello := connect.TlsClientHelloFingerprintGo
	if connect.TlsClientHelloChrome() {
		hello = connect.TlsClientHelloFingerprintChrome
	}
	return nodeTlsHello{Hello: hello, ChromeVersion: connect.ChromeClientHelloReferenceVersion}
}
