package miner

import (
	"errors"
	"net/netip"
	"testing"

	"github.com/urnetwork/connect"
)

func TestPublishObservedPublicIPRefusesAtDial(t *testing.T) {
	observed := netip.MustParseAddr("8.8.8.8")
	t.Cleanup(func() { connect.SetProviderObservedAddresses(nil) })

	if !publishObservedPublicIP("  " + observed.String() + "  ") {
		t.Fatalf("publishObservedPublicIP did not publish %s", observed)
	}

	err := connect.ProviderDialControl("tcp", observed.String()+":443", nil)
	if err == nil {
		t.Fatalf("dial to the observed public address was allowed")
	}
	var refused *connect.ProviderDialRefusedError
	if !errors.As(err, &refused) {
		t.Fatalf("refusal = %T, want *connect.ProviderDialRefusedError", err)
	}
	if refused.Reason != connect.SecurityPolicyReasonProviderLocal {
		t.Fatalf("reason = %v, want provider-local", refused.Reason)
	}
}

func TestPublishObservedPublicIPFromEnv(t *testing.T) {
	var got []netip.Addr
	t.Setenv("URNETWORK_PUBLIC_IP", " 203.0.113.5 , not-an-ip , 2001:db8::5 ")
	if !publishObservedPublicIPWith(" 203.0.113.5 , not-an-ip , 2001:db8::5 ", func(addrs []netip.Addr) {
		got = append([]netip.Addr(nil), addrs...)
	}) {
		t.Fatal("expected valid addresses to be published")
	}
	if len(got) != 2 || got[0] != netip.MustParseAddr("203.0.113.5") || got[1] != netip.MustParseAddr("2001:db8::5") {
		t.Fatalf("published = %v, want [203.0.113.5 2001:db8::5]", got)
	}

	called := false
	if publishObservedPublicIPWith("  , invalid ", func([]netip.Addr) { called = true }) {
		t.Fatal("invalid input should not report published")
	}
	if called {
		t.Fatal("invalid input should not overwrite observed addresses")
	}

	t.Cleanup(func() { connect.SetProviderObservedAddresses(nil) })
	t.Setenv("URNETWORK_PUBLIC_IP", "8.8.4.4")
	if !publishObservedPublicIPFromEnv() {
		t.Fatal("publishObservedPublicIPFromEnv did not publish env value")
	}
}
