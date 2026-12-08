package urnettools

import (
	"path/filepath"
	"testing"
)

func TestTlsHelloSetPersistsCanonicalValues(t *testing.T) {
	if treatsOffAsClear("tls_hello") {
		t.Fatal("off must select Go's hello")
	}
	for _, active := range []bool{false, true} {
		dir := shortSocketDir(t)
		p := Provider{StateDir: dir, Running: active}
		if active {
			server := startMockControlServer(t, filepath.Join(dir, "provider.sock"))
			t.Cleanup(server.Close)
		}
		for _, tc := range []struct{ input, want string }{
			{"off", "off"}, {"chrome", "on"}, {"go", "off"}, {"on", "on"},
		} {
			if err := applySetOverride(p, "tls-hello", tc.input, false); err != nil {
				t.Fatal(err)
			}
			value, _, found, err := queryControlOverride(p, "tls_hello")
			if err != nil || !found || value != tc.want {
				t.Fatalf("running %t, input %q: value %q, found %t, err %v", active, tc.input, value, found, err)
			}
		}
		if err := applySetOverride(p, "tls-hello", "auto", false); err == nil {
			t.Fatal("accepted an invalid TLS hello")
		}
	}
}

func TestTlsHelloStatus(t *testing.T) {
	dir := shortSocketDir(t)
	cleanup := startMockStatusServer(t, filepath.Join(dir, "provider.sock"), controlResponse{
		OK:        true,
		Internals: &NodeInternals{TlsHello: &NodeTlsHello{Hello: "go", ChromeVersion: 158}},
	})
	defer cleanup()
	if got := tlsHelloStatusText(Provider{StateDir: dir, Running: true}); got != "go (Chrome 158 profile)" {
		t.Fatalf("status row = %q", got)
	}
}
