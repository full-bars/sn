package miner

import (
	"context"
	"io"
	"net"
	"net/http"
	"testing"
)

// A status listener that fails is opened again, and the run is not cancelled.
func TestProviderStatusListenerFailureIsRetried(t *testing.T) {
	first, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	// a closed listener makes Serve fail at once
	first.Close()
	second, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}

	output := newProviderDiagnosticTestOwner(t, io.Discard)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	server := startProviderStatusServer(first, output, cancel, providerStatusHooks{
		relisten:  func() (net.Listener, error) { return second, nil },
		retryWait: func(<-chan struct{}) {},
	})

	response, err := http.Get("http://" + second.Addr().String() + "/status")
	if err != nil {
		t.Fatalf("the reopened listener does not answer: %v", err)
	}
	response.Body.Close()
	if ctx.Err() != nil {
		t.Fatal("a listener failure cancelled the run")
	}
	if err := server.close(); err != nil {
		t.Fatalf("close = %v", err)
	}
}
