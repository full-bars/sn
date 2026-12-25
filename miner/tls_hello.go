package miner

import (
	"errors"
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
	state, err := loadControlState()
	if err != nil {
		state = newControlState()
	}
	if ops, err := loadPendingControlOps(); err == nil {
		for _, op := range ops {
			if op.Key != "tls_hello" && op.Key != "dns_backup" {
				continue
			}
			// The startup merge refuses these ops and keeps the stored
			// value, so a command has to skip them too.
			if validateQueuedControlOp(op) != nil {
				continue
			}
			switch op.Op {
			case "set":
				_ = state.setWithValue(op.Key, op.Value, SourcePending)
			case "clear":
				_ = state.clear(op.Key)
			}
		}
	}
	connect.SetTlsClientHelloChrome(resolveTlsHelloChrome(state))
	// these commands resolve names too, so the DNS switch holds for them
	connect.SetDohBackupEnabled(resolveDnsBackup(state))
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
