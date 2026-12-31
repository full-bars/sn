package miner

import (
	"context"
	"errors"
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

// A port that is busy at the start does not refuse the run: a hot restart
// candidate always finds its parent on it.
func TestProviderStatusBusyPortDoesNotRefuseTheRun(t *testing.T) {
	busy, err := net.Listen("tcp", ":0")
	if err != nil {
		t.Fatal(err)
	}
	defer busy.Close()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	output := newProviderDiagnosticTestOwner(t, io.Discard)
	server := newProviderStatusServer(busy.Addr().(*net.TCPAddr).Port, output, cancel, nil)
	if ctx.Err() != nil {
		t.Error("a busy status port cancelled the run")
	}
	// close also ends the wait for the next attempt
	if err := server.close(); err != nil {
		t.Fatalf("close = %v", err)
	}
}

// The port is opened once it is free.
func TestProviderStatusOpensThePortOnceItIsFree(t *testing.T) {
	free, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	busy := errors.New("address already in use")
	attempts := 0
	listen := func() (net.Listener, error) {
		attempts++
		if attempts < 3 {
			return nil, busy
		}
		return free, nil
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	server := openProviderStatusServer(listen, newProviderDiagnosticTestOwner(t, io.Discard), cancel, providerStatusHooks{
		retryWait: func(<-chan struct{}) {},
	})
	response, err := http.Get("http://" + free.Addr().String() + "/status")
	if err != nil {
		t.Fatalf("the port was not opened: %v", err)
	}
	response.Body.Close()
	if ctx.Err() != nil {
		t.Error("a busy status port cancelled the run")
	}
	if err := server.close(); err != nil {
		t.Fatalf("close = %v", err)
	}
	if attempts != 3 {
		t.Errorf("attempts = %d, want 3", attempts)
	}
}
