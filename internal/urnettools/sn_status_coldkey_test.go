package urnettools

// The coldkey sn-status shows: the wallet consent is what the server pays,
// so it outranks the local file and the previous claim. These tests drive
// FetchSnStatus with a mock platform; no network.

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/urfoundation/sn/ss58"
	"github.com/urnetwork/connect"
	"github.com/urnetwork/sdk"
)

const (
	// the sr25519 dev accounts //Alice and //Bob
	snStatusAlice = "5GrwvaEF5zXb26Fz9rcQpDWS57CtERHpNehXCPcNoHGKutQY"
	snStatusBob   = "5FHneW46xGXgs5mUiveU4sbTyGBzmstUspZC92UhjJM694ty"
)

// snStatusStateDir is a provider state dir with the jwt and api_url the
// status needs, so only the API is mocked.
func snStatusStateDir(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "jwt"), []byte("test-jwt"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "api_url"), []byte("http://unused"), 0o600); err != nil {
		t.Fatal(err)
	}
	return dir
}

// useSnStatusMock replaces the API seam for one test.
func useSnStatusMock(t *testing.T, mock *mockSnStatusAPI) {
	t.Helper()
	origAPI := newSnStatusAPI
	newSnStatusAPI = func(context.Context, string, string, string) snStatusAPI { return mock }
	t.Cleanup(func() { newSnStatusAPI = origAPI })
}

// healthySnStatusMock answers ranking and epoch, and fails the claim (which
// the status drops silently, so no coldkey comes from it).
func healthySnStatusMock() *mockSnStatusAPI {
	return &mockSnStatusAPI{
		ranking: &NetworkRankingResult{
			NetworkRanking: &NetworkRanking{LeaderboardRank: 7, NetMibCount: 1024, LeaderboardPublic: true},
		},
		epoch: &connect.SnEpochResult{Epoch: 50},
	}
}

func snStatusWalletResult(wallets ...*sdk.SnWallet) *sdk.SnGetWalletResult {
	list := sdk.NewSnWalletList()
	for _, wallet := range wallets {
		list.Add(wallet)
	}
	return &sdk.SnGetWalletResult{Wallets: list}
}

func fetchSnStatusForTest(t *testing.T, dir string, mock *mockSnStatusAPI) *SnStatusInfo {
	t.Helper()
	useSnStatusMock(t, mock)
	info, err := FetchSnStatus(Provider{Unit: "test.service", StateDir: dir})
	if err != nil {
		t.Fatalf("FetchSnStatus: %v", err)
	}
	return info
}

// renderSnStatusText captures the banner a person sees.
func renderSnStatusText(t *testing.T, info *SnStatusInfo) string {
	t.Helper()
	oldStdout := os.Stdout
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	os.Stdout = w
	renderSnStatusDashboard(info)
	w.Close()
	os.Stdout = oldStdout
	var buf bytes.Buffer
	_, _ = io.Copy(&buf, r)
	return buf.String()
}

func TestFetchSnStatusColdkeyFromConsentInEffect(t *testing.T) {
	mock := healthySnStatusMock()
	mock.wallet = snStatusWalletResult(&sdk.SnWallet{
		ColdkeySs58: snStatusAlice, ConsentScope: sdk.SnWalletConsentScopeNetwork,
		FromEpoch: 40, ThroughEpoch: 60,
	})
	info := fetchSnStatusForTest(t, snStatusStateDir(t), mock)

	if info.ColdkeySs58 != snStatusAlice {
		t.Fatalf("coldkey = %q, want the consent coldkey %q", info.ColdkeySs58, snStatusAlice)
	}
	if info.ColdkeyHex == "" {
		t.Fatal("the consent coldkey was shown without its hex form")
	}
	if info.ColdkeySource != "consent" {
		t.Fatalf("coldkey source = %q, want consent", info.ColdkeySource)
	}
	for _, want := range []string{"network consent", "epochs 40 through 60", "in effect for epoch 50"} {
		if !strings.Contains(info.ColdkeyNote, want) {
			t.Fatalf("coldkey note lacks %q: %q", want, info.ColdkeyNote)
		}
	}
	if text := renderSnStatusText(t, info); !strings.Contains(text, "Coldkey source:") {
		t.Fatalf("banner does not name the coldkey source:\n%s", text)
	}
}

func TestFetchSnStatusColdkeyFromConsentFutureEpoch(t *testing.T) {
	mock := healthySnStatusMock()
	mock.wallet = snStatusWalletResult(&sdk.SnWallet{
		ColdkeySs58: snStatusAlice, ConsentScope: sdk.SnWalletConsentScopeProvider,
		FromEpoch: 60, ThroughEpoch: 70,
	})
	info := fetchSnStatusForTest(t, snStatusStateDir(t), mock)

	if info.ColdkeySs58 != snStatusAlice {
		t.Fatalf("a consent that starts later was dropped: %q", info.ColdkeySs58)
	}
	if info.ColdkeySource != "consent" {
		t.Fatalf("coldkey source = %q, want consent", info.ColdkeySource)
	}
	for _, want := range []string{"provider consent", "epochs 60 through 70", "not in effect for epoch 50"} {
		if !strings.Contains(info.ColdkeyNote, want) {
			t.Fatalf("coldkey note lacks %q: %q", want, info.ColdkeyNote)
		}
	}
	if strings.Contains(info.ColdkeyNote, "in effect for") && !strings.Contains(info.ColdkeyNote, "not in effect") {
		t.Fatalf("a future consent was called in effect: %q", info.ColdkeyNote)
	}
}

func TestFetchSnStatusColdkeyLoginProofOnly(t *testing.T) {
	mock := healthySnStatusMock()
	mock.wallet = snStatusWalletResult(&sdk.SnWallet{ColdkeySs58: snStatusAlice})
	info := fetchSnStatusForTest(t, snStatusStateDir(t), mock)

	if info.ColdkeySs58 != snStatusAlice {
		t.Fatalf("a login-proof wallet was not shown: %q", info.ColdkeySs58)
	}
	if info.ColdkeySource != "login-proof" {
		t.Fatalf("coldkey source = %q, want login-proof", info.ColdkeySource)
	}
	if !strings.Contains(info.ColdkeyNote, "login-proof, not paid") {
		t.Fatalf("a login-proof wallet was not labelled: %q", info.ColdkeyNote)
	}
}

// A login-proof wallet is the last resort: a claim coldkey is what paid.
func TestFetchSnStatusColdkeyLoginProofDoesNotOutrankClaim(t *testing.T) {
	mock := healthySnStatusMock()
	pubkey := decodeTestColdkey(t, snStatusBob)
	mock.claim = &connect.SnPoolClaimResult{Epoch: 49, Coldkey: pubkey[:], ShareBps: 250}
	mock.wallet = snStatusWalletResult(&sdk.SnWallet{ColdkeySs58: snStatusAlice})
	info := fetchSnStatusForTest(t, snStatusStateDir(t), mock)

	if info.ColdkeySs58 != snStatusBob {
		t.Fatalf("coldkey = %q, want the claim coldkey %q", info.ColdkeySs58, snStatusBob)
	}
	if info.ColdkeySource != "claim" {
		t.Fatalf("coldkey source = %q, want claim", info.ColdkeySource)
	}
}

// A consent outranks the local file: the server pays the consent, not a pin
// left in the state dir.
func TestFetchSnStatusColdkeyConsentOutranksLocalFile(t *testing.T) {
	dir := snStatusStateDir(t)
	if err := os.WriteFile(filepath.Join(dir, "coldkey"), []byte(snStatusBob+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	mock := healthySnStatusMock()
	mock.wallet = snStatusWalletResult(&sdk.SnWallet{
		ColdkeySs58: snStatusAlice, ConsentScope: sdk.SnWalletConsentScopeNetwork,
		FromEpoch: 10, ThroughEpoch: 0,
	})
	info := fetchSnStatusForTest(t, dir, mock)

	if info.ColdkeySs58 != snStatusAlice {
		t.Fatalf("coldkey = %q, want the consent coldkey %q", info.ColdkeySs58, snStatusAlice)
	}
	if info.ColdkeySource != "consent" {
		t.Fatalf("coldkey source = %q, want consent", info.ColdkeySource)
	}
	if !strings.Contains(info.ColdkeyNote, "no end epoch") && !strings.Contains(info.ColdkeyNote, "from epoch 10") {
		t.Fatalf("an open-ended consent lost its epochs: %q", info.ColdkeyNote)
	}
}

// Without a consent the local file is still used, as before.
func TestFetchSnStatusColdkeyLocalFileKeptWithoutConsent(t *testing.T) {
	dir := snStatusStateDir(t)
	if err := os.WriteFile(filepath.Join(dir, "coldkey"), []byte(snStatusBob+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	info := fetchSnStatusForTest(t, dir, healthySnStatusMock())

	if info.ColdkeySs58 != snStatusBob {
		t.Fatalf("coldkey = %q, want the file coldkey %q", info.ColdkeySs58, snStatusBob)
	}
	if info.ColdkeySource != "file" {
		t.Fatalf("coldkey source = %q, want file", info.ColdkeySource)
	}
}

// No consent and no wallet: the old text stays, with the sign hint.
func TestFetchSnStatusColdkeyNotConfiguredHint(t *testing.T) {
	info := fetchSnStatusForTest(t, snStatusStateDir(t), healthySnStatusMock())

	if info.ColdkeySs58 != "" || info.ColdkeySource != "" {
		t.Fatalf("a coldkey appeared from nowhere: %+v", info)
	}
	text := renderSnStatusText(t, info)
	if !strings.Contains(text, "Not configured") {
		t.Fatalf("the Not configured text was lost:\n%s", text)
	}
	if !strings.Contains(text, "provider wallet sign <coldkey_ss58>") {
		t.Fatalf("the hint does not name the sign command:\n%s", text)
	}
	if strings.Contains(text, "wallet set <coldkey>") {
		t.Fatalf("the retired set hint is still printed:\n%s", text)
	}
}

// A wallet API error is a warning line, never a silent absence and never a
// total failure of the status read.
func TestFetchSnStatusColdkeyWalletErrorIsAWarning(t *testing.T) {
	mock := healthySnStatusMock()
	mock.walletErr = errors.New("wallet endpoint down")
	useSnStatusMock(t, mock)
	info, err := FetchSnStatus(Provider{Unit: "test.service", StateDir: snStatusStateDir(t)})
	if err != nil {
		t.Fatalf("a wallet failure failed the whole read: %v", err)
	}
	if !strings.Contains(info.Error, "wallet consent: wallet endpoint down") {
		t.Fatalf("the wallet failure was hidden: %q", info.Error)
	}
	if text := renderSnStatusText(t, info); !strings.Contains(text, "wallet consent: wallet endpoint down") {
		t.Fatalf("the warning is missing from the banner:\n%s", text)
	}

	// A core failure plus a wallet failure is still a partial read: the
	// wallet is supplementary and must not trip the all-failed exit.
	mock = healthySnStatusMock()
	mock.ranking = nil
	mock.walletErr = errors.New("wallet endpoint down")
	useSnStatusMock(t, mock)
	info, err = FetchSnStatus(Provider{Unit: "test.service", StateDir: snStatusStateDir(t)})
	if err != nil {
		t.Fatalf("ranking plus wallet failure was treated as total failure: %v", err)
	}
	if !strings.Contains(info.Error, "network ranking") || !strings.Contains(info.Error, "wallet consent") {
		t.Fatalf("both failures were not reported: %q", info.Error)
	}

	// The platform's own refusal is shown too, not swallowed.
	mock = healthySnStatusMock()
	mock.wallet = &sdk.SnGetWalletResult{Error: &sdk.SnError{Message: "wallet denied"}}
	useSnStatusMock(t, mock)
	info, err = FetchSnStatus(Provider{Unit: "test.service", StateDir: snStatusStateDir(t)})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(info.Error, "wallet consent: wallet denied") {
		t.Fatalf("the platform refusal was hidden: %q", info.Error)
	}
}

// With both core reads failing, the wallet is not queried at all: the answer
// cannot be shown either.
func TestFetchSnStatusColdkeyNoWalletReadOnTotalFailure(t *testing.T) {
	mock := &mockSnStatusAPI{}
	useSnStatusMock(t, mock)
	info, err := FetchSnStatus(Provider{Unit: "test.service", StateDir: snStatusStateDir(t)})
	if err == nil {
		t.Fatal("expected the all-failed error")
	}
	if mock.walletCalls != 0 {
		t.Fatalf("the wallet was queried on a total failure: %d calls", mock.walletCalls)
	}
	if info.ColdkeySource != "" {
		t.Fatalf("a coldkey source appeared on a total failure: %q", info.ColdkeySource)
	}
}

func decodeTestColdkey(t *testing.T, ss58Text string) [32]byte {
	t.Helper()
	pubkey, err := ss58.DecodeWithPrefix(ss58Text, ss58.BittensorPrefix)
	if err != nil {
		t.Fatalf("decode %s: %v", ss58Text, err)
	}
	return pubkey
}
