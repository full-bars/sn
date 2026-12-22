package miner

import (
	"bytes"
	"fmt"
	"io"
	"net"
	"testing"
	"time"
)

// A proxy configured with a user name and an empty password still offers
// username/password authentication and sends the empty password.
func TestProxyIPv6GreetOffersEmptyPasswordForUser(t *testing.T) {
	client, server := net.Pipe()
	defer client.Close()
	defer server.Close()
	// net.Pipe is synchronous, so bound both endpoints and close the server
	// from its goroutine to make a protocol regression fail instead of hang.
	deadline := time.Now().Add(5 * time.Second)
	if err := client.SetDeadline(deadline); err != nil {
		t.Fatal(err)
	}
	if err := server.SetDeadline(deadline); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() {
		defer server.Close()
		defer close(done)
		greeting := make([]byte, 4)
		if _, err := io.ReadFull(server, greeting); err != nil {
			done <- err
			return
		}
		if !bytes.Equal(greeting, []byte{5, 2, 0, 2}) {
			done <- fmt.Errorf("greeting = %v, want user/password offered", greeting)
			return
		}
		if _, err := server.Write([]byte{5, 2}); err != nil {
			done <- err
			return
		}
		auth := make([]byte, 4)
		if _, err := io.ReadFull(server, auth); err != nil {
			done <- err
			return
		}
		if !bytes.Equal(auth, []byte{1, 1, 'u', 0}) {
			done <- fmt.Errorf("auth = %v, want user u with empty password", auth)
			return
		}
		_, err := server.Write([]byte{1, 0})
		done <- err
	}()
	if err := proxyIPv6Greet(client, "u", ""); err != nil {
		t.Fatalf("proxyIPv6Greet(user, empty password) = %v", err)
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}
