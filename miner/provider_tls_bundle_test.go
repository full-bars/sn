package miner

import (
	"bytes"
	"encoding/pem"
	"errors"
	"os"
	"path/filepath"
	"testing"
)

func TestReadProviderTlsCertAndKeyRefusesPartialBundle(t *testing.T) {
	state := t.TempDir()
	t.Setenv("URNETWORK_STATE_DIR", state)

	certBlock := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: []byte("cert")})
	keyBlock := pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: []byte("key")})
	certPath := filepath.Join(state, ".provider.cert")

	for _, tc := range []struct {
		name string
		data []byte
	}{
		{"cert_only", certBlock},
		{"key_only", keyBlock},
		{"empty", []byte{}},
		{"garbage", []byte("not-pem")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if err := os.WriteFile(certPath, tc.data, 0o600); err != nil {
				t.Fatalf("write: %v", err)
			}
			if _, _, err := readProviderTlsCertAndKey(); !errors.Is(err, errProviderTlsBundleInvalid) {
				t.Fatalf("%s bundle err = %v, want errProviderTlsBundleInvalid", tc.name, err)
			}
		})
	}
}

func TestLoadProviderTlsCertAndKeyMovesAsideInvalidBundle(t *testing.T) {
	certBlock := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: []byte("cert")})
	keyBlock := pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: []byte("key")})

	for _, tc := range []struct {
		name string
		data []byte
	}{
		{"cert_only", certBlock},
		{"key_only", keyBlock},
		{"empty", []byte{}},
		{"garbage", []byte("not-pem")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			state := t.TempDir()
			t.Setenv("URNETWORK_STATE_DIR", state)
			certPath := filepath.Join(state, ".provider.cert")
			if err := os.WriteFile(certPath, tc.data, 0o600); err != nil {
				t.Fatalf("write: %v", err)
			}
			cert, key := loadProviderTlsCertAndKey()
			if len(cert) != 0 || len(key) != 0 {
				t.Fatalf("loadProviderTlsCertAndKey = (%d, %d), want empty", len(cert), len(key))
			}
			if _, err := os.Stat(certPath); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("invalid .provider.cert was not moved aside (stat err = %v)", err)
			}
			matches, err := filepath.Glob(certPath + ".bad.*")
			if err != nil {
				t.Fatalf("glob backup: %v", err)
			}
			if len(matches) != 1 {
				t.Fatalf("backup matches = %v, want 1", matches)
			}
			got, err := os.ReadFile(matches[0])
			if err != nil {
				t.Fatalf("read backup: %v", err)
			}
			if !bytes.Equal(got, tc.data) {
				t.Fatalf("backup content = %q, want %q", got, tc.data)
			}
		})
	}

	// Valid bundle round-trips via atomic write and unchanged write is skipped.
	state := t.TempDir()
	t.Setenv("URNETWORK_STATE_DIR", state)
	if err := writeProviderTlsCertAndKey(certBlock, keyBlock); err != nil {
		t.Fatalf("writeProviderTlsCertAndKey: %v", err)
	}
	cert, key := loadProviderTlsCertAndKey()
	if !bytes.Equal(cert, certBlock) || !bytes.Equal(key, keyBlock) {
		t.Fatalf("valid bundle round-trip mismatch")
	}
}
