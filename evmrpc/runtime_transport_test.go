// Transport qualification uses actual geth/WebSocket lifetimes and the HTTP
// response boundary, without substituting a decoded admission result.
package evmrpc

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"math"
	"net"
	"net/http"
	"net/http/httptest"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"
	"weak"

	"github.com/ethereum/go-ethereum/rpc"
	"github.com/gorilla/websocket"
)

func waitSignal(t *testing.T, ch <-chan struct{}, timeout time.Duration, message string) {
	t.Helper()
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	select {
	case <-ch:
	case <-timer.C:
		t.Fatal(message)
	}
}

func waitError(t *testing.T, ch <-chan error, timeout time.Duration, message string) error {
	t.Helper()
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	select {
	case err := <-ch:
		return err
	case <-timer.C:
		t.Fatal(message)
		return nil
	}
}

// The first physical read disappears before any response; geth owns its next
// connection and the allowlisted caller repeats only that original read.
func TestEvmRuntimeGenerationTracksActualSocketReadRecovery(t *testing.T) {
	var connections, calls atomic.Int64
	upgrader := websocket.Upgrader{}
	joined := make(chan struct{}, 2)
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		connection, err := upgrader.Upgrade(writer, request, nil)
		if err != nil {
			return
		}
		defer func() { connection.Close(); joined <- struct{}{} }()
		ordinal := connections.Add(1)
		for {
			if err := connection.SetReadDeadline(time.Now().Add(10 * time.Second)); err != nil {
				return
			}
			var input struct {
				Id json.RawMessage `json:"id"`
			}
			if err := connection.ReadJSON(&input); err != nil {
				return
			}
			calls.Add(1)
			if ordinal == 1 {
				return
			}
			if err := connection.WriteJSON(map[string]any{"jsonrpc": "2.0", "id": input.Id, "result": "synthetic-network"}); err != nil {
				return
			}
		}
	}))
	defer server.Close()
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	client, err := DialContext(ctx, "ws"+strings.TrimPrefix(server.URL, "http"))
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	before, tracked := RuntimeTransportGeneration(client.Client())
	var value string
	err = CallRuntimeReadContext(ctx, client.Client(), &value, "system_chain")
	after, current := RuntimeTransportGeneration(client.Client())
	if err != nil || !tracked || !current || before == 0 || after <= before || value != "synthetic-network" || connections.Load() != 2 || calls.Load() != 2 {
		t.Fatalf("actual geth socket replacement lost read ownership: generations=%d/%d connections=%d calls=%d value=%q err=%v", before, after, connections.Load(), calls.Load(), value, err)
	}
	if err := CallRuntimeReadContext(ctx, client.Client(), &value, "eth_sendRawTransaction", "0x01"); err == nil || calls.Load() != 2 {
		t.Fatal("runtime read owner sent or replayed a signed method")
	}
	client.Close()
	waitSignal(t, joined, 5*time.Second, "first websocket handler did not exit")
	waitSignal(t, joined, 5*time.Second, "second websocket handler did not exit")
	closed, _ := RuntimeTransportGeneration(client.Client())
	if closed <= after {
		t.Fatal("explicit socket close retained the earlier runtime generation")
	}
}

// A decoded service-restart frame ends the WebSocket while its underlying
// TCP read still succeeded. The same read must recover through geth's owner.
func TestEvmRuntimePeerCloseFrameRepeatsOriginalRead(t *testing.T) {
	var connections, calls atomic.Int64
	upgrader := websocket.Upgrader{}
	joined := make(chan struct{}, 2)
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		connection, err := upgrader.Upgrade(writer, request, nil)
		if err != nil {
			return
		}
		defer func() { connection.Close(); joined <- struct{}{} }()
		ordinal := connections.Add(1)
		for {
			if err := connection.SetReadDeadline(time.Now().Add(10 * time.Second)); err != nil {
				return
			}
			var input struct {
				Id json.RawMessage `json:"id"`
			}
			if err := connection.ReadJSON(&input); err != nil {
				return
			}
			calls.Add(1)
			if ordinal == 1 {
				if err := connection.WriteControl(websocket.CloseMessage, websocket.FormatCloseMessage(websocket.CloseServiceRestart, "synthetic-restart"), time.Now().Add(10*time.Second)); err != nil {
					t.Error(err)
					return
				}
				// Receive the peer acknowledgement before closing the TCP socket;
				// the decoded frame, not an injected EOF, ends the first read.
				_ = connection.SetReadDeadline(time.Now().Add(10 * time.Second))
				connection.ReadMessage()
				return
			}
			if err := connection.WriteJSON(map[string]any{"jsonrpc": "2.0", "id": input.Id, "result": "synthetic-network"}); err != nil {
				return
			}
		}
	}))
	defer server.Close()
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	client, err := DialContext(ctx, "ws"+strings.TrimPrefix(server.URL, "http"))
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	before, _ := RuntimeTransportGeneration(client.Client())
	var value string
	err = CallRuntimeReadContext(ctx, client.Client(), &value, "system_chain")
	after, _ := RuntimeTransportGeneration(client.Client())
	client.Close()
	waitSignal(t, joined, 5*time.Second, "first websocket handler did not exit")
	if err != nil || value != "synthetic-network" || connections.Load() != 2 || calls.Load() != 2 || after <= before {
		t.Fatalf("peer close frame did not repeat the owned runtime read: connections=%d calls=%d generations=%d/%d value=%q err=%v", connections.Load(), calls.Load(), before, after, value, err)
	}
	waitSignal(t, joined, 5*time.Second, "second websocket handler did not exit")
}

// A caller-requested close releases an outstanding read without dialing or
// giving a peer-close retry policy authority over this independent lifecycle.
func TestEvmRuntimeExplicitCloseCannotReconnect(t *testing.T) {
	var connections, calls atomic.Int64
	upgrader := websocket.Upgrader{}
	entered := make(chan struct{})
	joined := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		connection, err := upgrader.Upgrade(writer, request, nil)
		if err != nil {
			return
		}
		defer func() { connection.Close(); close(joined) }()
		connections.Add(1)
		_ = connection.SetReadDeadline(time.Now().Add(10 * time.Second))
		if _, _, err := connection.ReadMessage(); err != nil {
			return
		}
		calls.Add(1)
		close(entered)
		_ = connection.SetReadDeadline(time.Now().Add(10 * time.Second))
		connection.ReadMessage()
	}))
	defer server.Close()
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	client, err := DialContext(ctx, "ws"+strings.TrimPrefix(server.URL, "http"))
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	done := make(chan error, 1)
	go func() {
		var value string
		done <- CallRuntimeReadContext(ctx, client.Client(), &value, "system_chain")
	}()
	barrierTimer := time.NewTimer(5 * time.Second)
	defer barrierTimer.Stop()
	select {
	case <-entered:
	case err := <-done:
		t.Fatalf("owned read did not reach explicit close barrier: %v", err)
	case <-barrierTimer.C:
		t.Fatal("timed out waiting for server to receive read before explicit close")
	}
	client.Close()
	err = waitError(t, done, 5*time.Second, "timed out waiting for runtime read to return after explicit client close")
	waitSignal(t, joined, 5*time.Second, "websocket handler did not exit after explicit client close")
	if !errors.Is(err, rpc.ErrClientQuit) || connections.Load() != 1 || calls.Load() != 1 {
		t.Fatalf("explicit client close acquired reconnect authority: connections=%d calls=%d err=%v", connections.Load(), calls.Load(), err)
	}
}

// Every HTTP request keeps the same stateless route epoch. A response parser
// failure remains hard and neither lookup nor generation creates a retry.
func TestEvmRuntimeHttpGenerationKeepsStatelessReadProfile(t *testing.T) {
	var calls atomic.Int64
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		calls.Add(1)
		var input struct {
			Id json.RawMessage `json:"id"`
		}
		if err := json.NewDecoder(request.Body).Decode(&input); err != nil {
			t.Error(err)
			return
		}
		json.NewEncoder(writer).Encode(map[string]any{"jsonrpc": "2.0", "id": input.Id, "result": "synthetic-network"})
	}))
	defer server.Close()
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	client, err := DialContext(ctx, server.URL)
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	before, tracked := RuntimeTransportGeneration(client.Client())
	var value string
	if err := CallRuntimeReadContext(ctx, client.Client(), &value, "system_chain"); err != nil {
		t.Fatal(err)
	}
	var wrong uint64
	if err := CallRuntimeReadContext(ctx, client.Client(), &wrong, "system_chain"); err == nil {
		t.Fatal("malformed decoded runtime response was accepted")
	}
	after, current := RuntimeTransportGeneration(client.Client())
	if !tracked || !current || before != 1 || after != before || calls.Load() != 2 {
		t.Fatalf("HTTP route acquired socket generations or decoder retries: before=%d after=%d calls=%d", before, after, calls.Load())
	}
}

// Saturation is permanent, and each connection contributes at most one
// terminal event even when read failure is followed by repeated owner close.
func TestEvmRuntimeGenerationSaturatesAndClosesOnce(t *testing.T) {
	owner := &runtimeTransport{}
	owner.generation.Store(math.MaxUint64)
	if owner.advance() != 0 || owner.advance() != 0 || owner.generation.Load() != 0 {
		t.Fatal("exhausted EVM transport counter reissued earlier authority")
	}
	left, right := net.Pipe()
	defer left.Close()
	owner = &runtimeTransport{}
	owner.generation.Store(1)
	closedCh := owner.closedSignal()
	owner.advance()
	select {
	case <-closedCh:
		t.Fatal("generation advance without socket close fired closedSignal")
	default:
	}
	connection := &runtimeConn{Conn: right, owner: owner}
	left.Close()
	if _, err := connection.Read(make([]byte, 1)); !errors.Is(err, io.EOF) {
		t.Fatalf("physical read did not observe peer closure: %v", err)
	}
	select {
	case <-closedCh:
	default:
		t.Fatal("physical read failure did not fire closedSignal")
	}
	nextClosedCh := owner.closedSignal()
	connection.Close()
	connection.Close()
	select {
	case <-nextClosedCh:
		t.Fatal("repeated close on already-failed socket fired next closedSignal")
	default:
	}
	if owner.generation.Load() != 3 || owner.failed.Load() != 3 {
		t.Fatal("one closed socket consumed repeated generations or lost physical origin")
	}
}

// Closing the real client releases every transport reference. Registry keys
// must neither retain that client nor remain after its registered cleanup.
func TestEvmRuntimeWeakRegistryReleasesClosedClient(t *testing.T) {
	makeClient := func() weak.Pointer[rpc.Client] {
		client, err := DialContext(t.Context(), "http://unused-runtime-read.invalid")
		if err != nil {
			t.Fatal(err)
		}
		key := weak.Make(client.Client())
		if _, present := runtimeTransports.Load(key); !present {
			t.Fatal("dial did not retain a weak runtime owner")
		}
		client.Close()
		return key
	}
	key := makeClient()
	deadline := time.Now().Add(10 * time.Second)
	for {
		runtime.GC()
		runtime.Gosched()
		_, retained := runtimeTransports.Load(key)
		if key.Value() == nil && !retained {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("weak runtime registry retained a closed geth client or its owner")
		}
	}
}

// A physically replaced connection does not reinterpret joined integrity,
// cancellation, malformed error graphs, or local custody as transport loss.
func TestEvmRuntimeReadRefusesMixedAndUnboundedTransportCauses(t *testing.T) {
	physical := &websocket.CloseError{Code: websocket.CloseAbnormalClosure}
	if !runtimeReadDisconnected(physical) || runtimeReadDisconnected(errors.Join(physical, errors.New("identity differs"))) || runtimeReadDisconnected(errors.Join(physical, context.Canceled)) {
		t.Fatal("EVM runtime read lost pure physical versus hard/canceled causes")
	}
	err := error(physical)
	for range 33 {
		err = errors.Join(err)
	}
	var absent *websocket.CloseError
	if runtimeReadDisconnected(err) || runtimeReadDisconnected(absent) {
		t.Fatal("unbounded or typed-nil EVM error graph acquired retry authority")
	}
}
