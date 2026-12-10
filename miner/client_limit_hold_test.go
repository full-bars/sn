package miner

import (
	"encoding/json"
	"errors"
	"os"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/urnetwork/connect"
	"github.com/urnetwork/sdk"
)

type fakeClientLimitStatusSource struct {
	mu        sync.Mutex
	status    *sdk.ClientLimitStatus
	listeners []sdk.ClientLimitStatusChangeListener
}

func (f *fakeClientLimitStatusSource) GetClientLimitStatus() *sdk.ClientLimitStatus {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.status == nil {
		return &sdk.ClientLimitStatus{Status: sdk.ClientLimitStatusNone}
	}
	cp := *f.status
	return &cp
}

func (f *fakeClientLimitStatusSource) AddClientLimitStatusChangeListener(listener sdk.ClientLimitStatusChangeListener) sdk.Sub {
	f.mu.Lock()
	f.listeners = append(f.listeners, listener)
	f.mu.Unlock()
	return fakeClientLimitSub{}
}

func (f *fakeClientLimitStatusSource) emit(status *sdk.ClientLimitStatus) {
	f.mu.Lock()
	f.status = status
	listeners := append([]sdk.ClientLimitStatusChangeListener(nil), f.listeners...)
	f.mu.Unlock()
	for _, listener := range listeners {
		listener.ClientLimitStatusChanged(status)
	}
}

type fakeClientLimitSub struct{}

func (fakeClientLimitSub) Close() {}

func TestPersistClientLimitHoldRecordsClientAndProxyKey(t *testing.T) {
	withTempHome(t)
	now := time.Date(2030, 1, 1, 12, 0, 0, 0, time.UTC)
	retry := now.Add(15*time.Minute + 250*time.Millisecond)
	clientId := connect.NewId().String()
	const proxyKey = "1.2.3.4:1080\x1fuser"

	err := persistClientLimitHold(clientId, connect.ClientLimitStatus{
		Exceeded:  true,
		RetryTime: retry,
	}, now, proxyKey)
	if err != nil {
		t.Fatal(err)
	}

	path, err := clientLimitHoldPath()
	if err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var got clientLimitHoldFile
	if err := json.Unmarshal(raw, &got); err != nil {
		t.Fatal(err)
	}
	if got[clientId] != retry.Unix() {
		t.Fatalf("clientId expiry = %d, want %d", got[clientId], retry.Unix())
	}
	wantProxyUnix := retry.Unix() + 1
	if got[clientLimitProxyKeyPrefix+proxyKey] != wantProxyUnix {
		t.Fatalf("proxy key expiry = %d, want %d (rounded up for fractional second)", got[clientLimitProxyKeyPrefix+proxyKey], wantProxyUnix)
	}
}

func TestWatchProxyClientLimitHoldPersistsInitialAndUpdatedHold(t *testing.T) {
	withTempHome(t)
	retry := time.Date(2099, 1, 1, 12, 15, 0, 0, time.UTC)
	src := &fakeClientLimitStatusSource{
		status: &sdk.ClientLimitStatus{
			Status:    sdk.ClientLimitStatusExceeded,
			RetryTime: retry.UnixMilli(),
		},
	}
	clientId := connect.NewId()
	const proxyKey = "5.6.7.8:1080"
	stop := watchProxyClientLimitHold(src, clientId, proxyKey)
	defer stop()

	path, err := clientLimitHoldPath()
	if err != nil {
		t.Fatal(err)
	}
	var got clientLimitHoldFile
	if !oomReadJSON(path, &got) {
		t.Fatal("hold file was not written for initial hold")
	}
	if got[clientId.String()] != retry.Unix() || got[clientLimitProxyKeyPrefix+proxyKey] != retry.Unix() {
		t.Fatalf("unexpected initial hold file: %+v", got)
	}

	later := retry.Add(5 * time.Minute)
	src.emit(&sdk.ClientLimitStatus{
		Status:    sdk.ClientLimitStatusExceeded,
		RetryTime: later.UnixMilli(),
	})
	got = nil
	if !oomReadJSON(path, &got) {
		t.Fatal("hold file was not updated")
	}
	if got[clientId.String()] != later.Unix() || got[clientLimitProxyKeyPrefix+proxyKey] != later.Unix() {
		t.Fatalf("unexpected updated hold file: %+v", got)
	}
}

func TestRetryClientLimitHoldWriteKeepsLockUntilSuccess(t *testing.T) {
	prevInterval := clientLimitHoldRetryInterval
	clientLimitHoldRetryInterval = 2 * time.Millisecond
	t.Cleanup(func() { clientLimitHoldRetryInterval = prevInterval })

	var attempts atomic.Int32
	allowSuccess := make(chan struct{})
	released := make(chan struct{})

	go retryClientLimitHoldWrite(
		time.Now().Add(time.Minute),
		func() error {
			attempts.Add(1)
			select {
			case <-allowSuccess:
				return nil
			default:
				return errors.New("disk full")
			}
		},
		func() { close(released) },
	)

	select {
	case <-released:
		t.Fatal("lock was released while writes were still failing")
	case <-time.After(15 * time.Millisecond):
	}
	if attempts.Load() == 0 {
		t.Fatal("expected at least one retry attempt while failing")
	}

	close(allowSuccess)
	select {
	case <-released:
	case <-time.After(time.Second):
		t.Fatal("lock was not released after retry succeeded")
	}
}
