package miner

import (
	"bufio"
	"context"
	"encoding/json"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// sendControlRequest dials the control socket, sends one request and returns
// the reply. Unlike controlRequestJSON it is safe to call from a goroutine:
// it never touches the testing.T of the test body.
func sendControlRequest(path string, req controlRequest) (controlResponse, error) {
	conn, err := net.Dial("unix", path)
	if err != nil {
		return controlResponse{}, err
	}
	defer conn.Close()
	conn.SetDeadline(time.Now().Add(5 * time.Second))
	data, err := json.Marshal(req)
	if err != nil {
		return controlResponse{}, err
	}
	if _, err := conn.Write(append(data, '\n')); err != nil {
		return controlResponse{}, err
	}
	line, err := bufio.NewReader(conn).ReadString('\n')
	if err != nil {
		return controlResponse{}, err
	}
	var resp controlResponse
	if err := json.Unmarshal([]byte(strings.TrimSpace(line)), &resp); err != nil {
		return controlResponse{}, err
	}
	return resp, nil
}

// A socket set or clear that arrives after the listener accepts but before the
// listen-time queue merge used to be acknowledged and persisted, and then
// overwritten by the older queued op the merge applied on top. The queued op
// was written while the tool saw no running provider, so it is always the
// older intent.
func TestSocketMutationWaitsForListenTimeMerge(t *testing.T) {
	for _, tc := range []struct {
		name    string
		req     controlRequest
		want    string
		wantSet bool
	}{
		{"set", controlRequest{Cmd: "set", Key: "proxy_url_max", Value: "11"}, "11", true},
		{"clear", controlRequest{Cmd: "clear", Key: "proxy_url_max"}, "", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := shortStateDir(t)
			t.Setenv("URNETWORK_STATE_DIR", dir)
			queue := filepath.Join(dir, "pending_overrides.json")
			if err := os.WriteFile(queue, []byte(`[{"op":"set","key":"proxy_url_max","value":"7"}]`), 0o600); err != nil {
				t.Fatalf("write queue: %v", err)
			}

			state := newControlState()
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			owner := &hotSwapControlSocketOwner{ctx: ctx, state: state}
			defer owner.finish()

			served := make(chan controlResponse, 1)
			sendErr := make(chan error, 1)
			servedInGap := false
			controlSocketBoundHook = func(path string) {
				go func() {
					resp, err := sendControlRequest(path, tc.req)
					sendErr <- err
					served <- resp
				}()
				select {
				case <-served:
					// The socket answered before the merge ran: the ordering
					// bug this test exists for.
					servedInGap = true
				case <-time.After(200 * time.Millisecond):
				}
			}
			t.Cleanup(func() { controlSocketBoundHook = nil })

			if err := owner.start(); err != nil {
				t.Fatalf("start: %v", err)
			}
			if servedInGap {
				t.Fatalf("the socket answered a %s before the listen-time merge ran", tc.name)
			}
			select {
			case err := <-sendErr:
				if err != nil {
					t.Fatalf("send %s: %v", tc.name, err)
				}
			case <-time.After(5 * time.Second):
				t.Fatalf("the %s was never answered after the merge", tc.name)
			}
			resp := <-served
			if !resp.OK {
				t.Fatalf("%s refused: %s", tc.name, resp.Error)
			}
			v, ok := state.get("proxy_url_max")
			if ok != tc.wantSet || v != tc.want {
				t.Fatalf("proxy_url_max after the %s = %q (set %v), want %q (set %v): the older queued op overwrote it",
					tc.name, v, ok, tc.want, tc.wantSet)
			}
		})
	}
}
