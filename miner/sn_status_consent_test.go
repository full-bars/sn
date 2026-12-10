package miner

// The coldkey `provider sn-status` shows: the wallet consent pays, so it
// outranks the previous claim. A synthetic platform answers each route; no
// network.

import (
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/urfoundation/sn/ss58"
)

// the sr25519 dev accounts //Alice and //Bob
const (
	snStatusConsentAlice = "5GrwvaEF5zXb26Fz9rcQpDWS57CtERHpNehXCPcNoHGKutQY"
	snStatusClaimBob     = "5FHneW46xGXgs5mUiveU4sbTyGBzmstUspZC92UhjJM694ty"
)

// newSnStatusConsentApi answers ranking and epoch, a claim without a coldkey,
// and the wallets given.
func newSnStatusConsentApi(t *testing.T, wallets []map[string]any) *httptest.Server {
	t.Helper()
	// Normalize once here. The handler runs on one goroutine per request, so it must not assign.
	if wallets == nil {
		wallets = []map[string]any{}
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/network/ranking":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"network_ranking": map[string]any{"leaderboard_rank": 42, "net_mib_count": 1024.0},
			})
		case "/sn/epoch":
			_ = json.NewEncoder(w).Encode(map[string]any{"epoch": 10, "start_block": 100, "finalize_block": 200})
		case "/sn/pool/claim":
			// no payout yet: the claim names no coldkey
			_ = json.NewEncoder(w).Encode(map[string]any{"epoch": 9, "share_bps": 0})
		case "/sn/wallet":
			_ = json.NewEncoder(w).Encode(map[string]any{"wallets": wallets})
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(server.Close)
	return server
}

func runSnStatusJSON(t *testing.T, server *httptest.Server) map[string]any {
	t.Helper()
	setTestNetworkJwt(t, "synthetic-network-token")
	out := captureStdout(t, func() {
		snStatusCmd(parseArgsForTest(t, []string{"sn-status", "--json", "--api_url=" + server.URL}))
	})
	var result map[string]any
	if err := json.Unmarshal([]byte(out), &result); err != nil {
		t.Fatalf("sn-status --json is not JSON: %v\n%s", err, out)
	}
	return result
}

func consentWallet(ss58 string, from, through int64) map[string]any {
	return map[string]any{
		"coldkey_ss58":  ss58,
		"consent_scope": "network",
		"from_epoch":    from,
		"through_epoch": through,
	}
}

func TestSnStatusColdkeyFromConsentInEffect(t *testing.T) {
	server := newSnStatusConsentApi(t, []map[string]any{consentWallet(snStatusConsentAlice, 5, 20)})
	result := runSnStatusJSON(t, server)

	if result["coldkey_ss58"] != snStatusConsentAlice {
		t.Fatalf("coldkey = %#v, want the consent coldkey (%v)", result["coldkey_ss58"], result)
	}
	if result["coldkey_source"] != "consent" {
		t.Fatalf("coldkey source = %#v, want consent", result["coldkey_source"])
	}
	note, _ := result["coldkey_note"].(string)
	for _, want := range []string{"network consent", "epochs 5 through 20", "in effect for epoch 10"} {
		if !strings.Contains(note, want) {
			t.Fatalf("coldkey note lacks %q: %q", want, note)
		}
	}
	if _, present := result["error"]; present {
		t.Fatalf("a healthy platform warned: %v", result["error"])
	}
}

// A consent that starts later is shown, and is not called in effect.
func TestSnStatusColdkeyFromConsentFutureEpoch(t *testing.T) {
	server := newSnStatusConsentApi(t, []map[string]any{consentWallet(snStatusConsentAlice, 20, 30)})
	result := runSnStatusJSON(t, server)
	note, _ := result["coldkey_note"].(string)
	if !strings.Contains(note, "not in effect for epoch 10") {
		t.Fatalf("a future consent was not labelled: %q", note)
	}
	if strings.Contains(note, ", in effect for epoch") {
		t.Fatalf("a future consent was called in effect: %q", note)
	}
}

// A login-proof wallet (no consent scope) is shown and labelled as not paid.
func TestSnStatusColdkeyLoginProofOnly(t *testing.T) {
	server := newSnStatusConsentApi(t, []map[string]any{{"coldkey_ss58": snStatusConsentAlice}})
	result := runSnStatusJSON(t, server)

	if result["coldkey_ss58"] != snStatusConsentAlice {
		t.Fatalf("a login-proof wallet was not shown: %v", result["coldkey_ss58"])
	}
	if result["coldkey_source"] != "login-proof" {
		t.Fatalf("coldkey source = %#v, want login-proof", result["coldkey_source"])
	}
	if note, _ := result["coldkey_note"].(string); note != "login-proof, not paid" {
		t.Fatalf("a login-proof wallet was not labelled: %q", note)
	}
}

// The consent outranks a coldkey that a previous claim named.
func TestSnStatusColdkeyConsentOutranksClaim(t *testing.T) {
	pubkey, err := ss58.DecodeWithPrefix(snStatusClaimBob, ss58.BittensorPrefix)
	if err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/sn/pool/claim":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"epoch":     9,
				"share_bps": 250,
				"coldkey":   base64.StdEncoding.EncodeToString(pubkey[:]),
			})
		case "/sn/wallet":
			_ = json.NewEncoder(w).Encode(map[string]any{"wallets": []any{consentWallet(snStatusConsentAlice, 5, 20)}})
		case "/network/ranking":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"network_ranking": map[string]any{"leaderboard_rank": 42},
			})
		default:
			_ = json.NewEncoder(w).Encode(map[string]any{"epoch": 10})
		}
	}))
	t.Cleanup(server.Close)

	result := runSnStatusJSON(t, server)
	if result["coldkey_ss58"] != snStatusConsentAlice {
		t.Fatalf("the claim coldkey outranked the consent: %v", result["coldkey_ss58"])
	}
	if result["coldkey_source"] != "consent" {
		t.Fatalf("coldkey source = %#v, want consent", result["coldkey_source"])
	}
}

// No wallet and no claim coldkey: the Not configured text stays, with the
// sign hint.
func TestSnStatusColdkeyNotConfiguredHint(t *testing.T) {
	server := newSnStatusConsentApi(t, nil)
	setTestNetworkJwt(t, "synthetic-network-token")
	out := captureStdout(t, func() {
		snStatusCmd(parseArgsForTest(t, []string{"sn-status", "--api_url=" + server.URL}))
	})
	if !strings.Contains(out, "Not configured") {
		t.Fatalf("the Not configured text was lost:\n%s", out)
	}
	if !strings.Contains(out, "provider wallet sign <coldkey_ss58>") {
		t.Fatalf("the hint does not name the sign command:\n%s", out)
	}
	if strings.Contains(out, "wallet set <coldkey>") {
		t.Fatalf("the retired set hint is still printed:\n%s", out)
	}
}

// A wallet API failure is a warning line, and the rest of the status still
// renders.
func TestSnStatusColdkeyWalletErrorIsAWarning(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/sn/wallet":
			http.Error(w, "wallet route down", http.StatusInternalServerError)
		case "/sn/epoch":
			_ = json.NewEncoder(w).Encode(map[string]any{"epoch": 10})
		case "/sn/pool/claim":
			_ = json.NewEncoder(w).Encode(map[string]any{"epoch": 9, "share_bps": 0})
		default:
			_ = json.NewEncoder(w).Encode(map[string]any{
				"network_ranking": map[string]any{"leaderboard_rank": 42},
			})
		}
	}))
	t.Cleanup(server.Close)

	result := runSnStatusJSON(t, server)
	message, _ := result["error"].(string)
	if !strings.Contains(message, "wallet consent") {
		t.Fatalf("the wallet failure was hidden: %q", message)
	}
	if result["leaderboard_rank"] != float64(42) {
		t.Fatalf("the rest of the status was lost: %v", result)
	}
}
