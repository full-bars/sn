package miner

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/urnetwork/connect"
)

// A state directory that already holds this provider's key registers a client
// for a new slot without any flag. Legacy key adoption allocates nothing, and
// neither does a slot with a saved 3.23-fix identity.
func TestSlotRegistrationNeedsNoFlagOnceTheKeyExists(t *testing.T) {
	stop := errors.New("synthetic handoff")
	hooks := providerRegistrationHooks{afterAuthenticated: func(string, connect.Id, []byte) error { return stop }}
	proxy := &connect.ProxySettings{Network: "tcp", Address: "192.0.2.10:1080"}
	for _, name := range []string{"plain", "adopt", "saved 3.23 identity"} {
		t.Run(name, func(t *testing.T) {
			adopt, saved := name == "adopt", name == "saved 3.23 identity"
			fixture := newProviderRegistrationFixture(t)
			if err := fixture.run(t.Context(), true, hooks); !errors.Is(err, stop) {
				t.Fatal("the first flagged start did not register", err)
			}
			if saved {
				store := `{"` + legacyImportStoreKey(proxy) + `":{"by_client_jwt":"x","client_id":"00000000-0000-0000-0000-000000000101"}}`
				if err := os.WriteFile(filepath.Join(fixture.dir, legacyClientJwtStoreName), []byte(store), 0600); err != nil {
					t.Fatal(err)
				}
			}
			settings := fixture.settings(false, proxy)
			settings.adoptLegacyProviderKey = adopt
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			err := settings.run(context.WithValue(ctx, providerRegistrationHooksKey{}, hooks), &providerRefusedWriter{})
			// the new slot's proxy is unreachable here, so the request never
			// arrives; a permitted slot has recorded it before sending
			records, globErr := filepath.Glob(filepath.Join(fixture.dir, "*.jwt.registration"))
			want := 2
			if adopt || saved {
				want = 1
			}
			if globErr != nil || len(records) != want {
				t.Fatalf("registration records=%d want %d, err %v", len(records), want, err)
			}
		})
	}
}
