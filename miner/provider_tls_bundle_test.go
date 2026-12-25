package miner

import (
	"bytes"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"math/big"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func testProviderTlsBundle(t *testing.T) (certPem, keyPem []byte) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("generate TLS key: %v", err)
	}
	tmpl := &x509.Certificate{SerialNumber: big.NewInt(1), NotBefore: time.Unix(0, 0), NotAfter: time.Unix(3600, 0)}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatalf("create TLS certificate: %v", err)
	}
	keyDer, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		t.Fatalf("marshal TLS key: %v", err)
	}
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}),
		pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: keyDer})
}

func TestReadProviderTlsCertAndKeyRefusesPartialBundle(t *testing.T) {
	state := t.TempDir()
	t.Setenv("URNETWORK_STATE_DIR", state)

	certBlock, keyBlock := testProviderTlsBundle(t)
	otherCert, otherKey := testProviderTlsBundle(t)
	damagedCert := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: []byte("cert")})
	damagedKey := pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: []byte("key")})
	certPath := filepath.Join(state, ".provider.cert")

	for _, tc := range []struct {
		name string
		data []byte
	}{
		{"cert_only", certBlock},
		{"key_only", keyBlock},
		{"empty", []byte{}},
		{"garbage", []byte("not-pem")},
		{"damaged_pair", append(append([]byte{}, damagedCert...), damagedKey...)},
		{"mismatched_pair", append(append([]byte{}, certBlock...), otherKey...)},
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

	if err := os.WriteFile(certPath, append(append([]byte{}, otherCert...), otherKey...), 0o600); err != nil {
		t.Fatalf("write valid other: %v", err)
	}
	if cert, key, err := readProviderTlsCertAndKey(); err != nil || len(cert) == 0 || len(key) == 0 {
		t.Fatalf("valid bundle = (%d, %d, %v), want both blocks", len(cert), len(key), err)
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
		{"damaged_pair", append(append([]byte{}, certBlock...), keyBlock...)},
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

	// A valid bundle round-trips via atomic write and unchanged write is skipped.
	validCert, validKey := testProviderTlsBundle(t)
	state := t.TempDir()
	t.Setenv("URNETWORK_STATE_DIR", state)
	if err := writeProviderTlsCertAndKey(validCert, validKey); err != nil {
		t.Fatalf("writeProviderTlsCertAndKey: %v", err)
	}
	cert, key := loadProviderTlsCertAndKey()
	if !bytes.Equal(cert, validCert) || !bytes.Equal(key, validKey) {
		t.Fatalf("valid bundle round-trip mismatch")
	}
}

// A stale invalid read can reach moveAsideInvalidProviderTlsBundle after
// another slot already replaced the bad file with a good bundle. The move
// re-checks under the lock and must leave the good bundle in place.
func TestMoveAsideInvalidProviderTlsBundleLeavesValidBundle(t *testing.T) {
	state := t.TempDir()
	t.Setenv("URNETWORK_STATE_DIR", state)
	certBlock, keyBlock := testProviderTlsBundle(t)
	certPath := filepath.Join(state, ".provider.cert")
	if err := os.WriteFile(certPath, append(append([]byte{}, certBlock...), keyBlock...), 0o600); err != nil {
		t.Fatalf("write valid: %v", err)
	}
	backup, err := moveAsideInvalidProviderTlsBundle()
	if err != nil || backup != "" {
		t.Fatalf("move aside valid bundle = (%q, %v), want no move", backup, err)
	}
	if _, err := os.Stat(certPath); err != nil {
		t.Fatalf("valid bundle disappeared after move check: %v", err)
	}
	matches, err := filepath.Glob(certPath + ".bad.*")
	if err != nil {
		t.Fatalf("glob backup: %v", err)
	}
	if len(matches) != 0 {
		t.Fatalf("valid bundle was moved aside: %v", matches)
	}
	if err := os.Remove(certPath); err != nil {
		t.Fatalf("remove cert: %v", err)
	}
	if backup, err := moveAsideInvalidProviderTlsBundle(); err != nil || backup != "" {
		t.Fatalf("move aside missing bundle = (%q, %v), want no move", backup, err)
	}
}
