package urnettools

import (
	"net/http"
	"testing"
	"time"
)

func TestReleaseClientTimeouts(t *testing.T) {
	client := newReleaseClient()
	transport, ok := client.Transport.(*http.Transport)
	if !ok || client.Timeout != 120*time.Second || transport.ResponseHeaderTimeout != 30*time.Second {
		t.Fatalf("unexpected release client timeouts: %#v", client)
	}
}
