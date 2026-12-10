package miner

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/urnetwork/connect"
	"github.com/urnetwork/sdk"
)

const clientLimitHoldFileName = "client_limit_hold.json"

// Proxy keys also track the source identity so cleanup can find holds after
// the saved JWT is replaced. Only client IDs are used to restore a transport.
const clientLimitProxyKeyPrefix = "proxy:"

// clientLimitHoldFile maps a client ID or prefixed proxy key to a retry unix timestamp.
type clientLimitHoldFile map[string]int64

// clientLimitHoldPath returns the path to client_limit_hold.json in oomCapDir().
func clientLimitHoldPath() (string, error) {
	dir, err := oomCapDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, clientLimitHoldFileName), nil
}

// persistNewClientLimitHold publishes the source guard. If the data write
// fails, the lock itself guards removal until a retry succeeds or the hold
// expires.
func persistNewClientLimitHold(clientId string, st connect.ClientLimitStatus, proxyKeys []string) {
	path, release, err := acquireClientLimitHoldLock(acquireJWTStoreLock)
	if err != nil {
		tlog("[client-limit] could not lock the hold store: %v\n", err)
		return
	}
	write := func() error {
		return writeClientLimitHoldLocked(path, clientId, st, time.Now(), proxyKeys)
	}
	if err := write(); err != nil {
		tlog("[client-limit] could not persist the hold, pausing source cleanup: %v\n", err)
		go retryClientLimitHoldWrite(st.RetryTime, write, release)
		return
	}
	release()
}

var clientLimitHoldRetryInterval = time.Second

func retryClientLimitHoldWrite(until time.Time, write func() error, release func()) {
	defer release()
	expiry := time.NewTimer(time.Until(until))
	defer expiry.Stop()
	retry := time.NewTicker(clientLimitHoldRetryInterval)
	defer retry.Stop()
	for {
		select {
		case <-expiry.C:
			return
		case <-retry.C:
			if !time.Now().Before(until) || write() == nil {
				return
			}
		}
	}
}

// persistClientLimitHold updates the hold file atomically under its store lock.
func persistClientLimitHold(clientId string, st connect.ClientLimitStatus, now time.Time, proxyKeys ...string) error {
	path, release, err := acquireClientLimitHoldLock(acquireJWTStoreLock)
	if err != nil {
		return err
	}
	defer release()
	return writeClientLimitHoldLocked(path, clientId, st, now, proxyKeys)
}

func acquireClientLimitHoldLock(acquire func(string) (func(), error)) (string, func(), error) {
	path, err := clientLimitHoldPath()
	if err != nil {
		return "", nil, err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return "", nil, err
	}
	release, err := acquire(path)
	return path, release, err
}

func writeClientLimitHoldLocked(path, clientId string, st connect.ClientLimitStatus, now time.Time, proxyKeys []string) error {
	file, err := readClientLimitHoldFileForUpdate(path)
	if err != nil {
		return err
	}

	for k, retryUnix := range file {
		if retryUnix <= now.Unix() {
			delete(file, k)
		}
	}

	if st.Exceeded {
		retryUnix := st.RetryTime.Unix()
		file[clientId] = max(file[clientId], retryUnix)
		// Round up source protection through the live expiry's fractional second.
		if st.RetryTime.Nanosecond() != 0 {
			retryUnix++
		}
		for _, key := range proxyKeys {
			if key == "" {
				continue
			}
			prefixed := clientLimitProxyKeyPrefix + key
			file[prefixed] = max(file[prefixed], retryUnix)
		}
	} else {
		delete(file, clientId)
	}

	return oomWriteJSONLocked(path, file)
}

// lockProxyPlatformHolds keeps hold publication and destructive source
// changes in the same cross-process transaction. Callers release it only
// after the source mutation and before signalling reload.
func lockProxyPlatformHolds() (map[string]bool, func(), error) {
	path, release, err := acquireClientLimitHoldLock(func(path string) (func(), error) {
		return acquireJWTStoreLockTimeout(path, 2*time.Second)
	})
	if err != nil {
		return nil, nil, err
	}
	held, err := readProxyPlatformHolds(path, time.Now())
	if err != nil {
		release()
		return nil, nil, err
	}
	return held, release, nil
}

func readProxyPlatformHolds(path string, now time.Time) (map[string]bool, error) {
	held := make(map[string]bool)
	var file clientLimitHoldFile
	if err := readOptionalHoldJSON(path, &file); err != nil {
		return nil, err
	}

	legacy := make(map[string]bool)
	for key, expiry := range file {
		if expiry <= now.Unix() {
			continue
		}
		if identity, ok := strings.CutPrefix(key, clientLimitProxyKeyPrefix); ok {
			held[identity] = true
		} else {
			legacy[key] = true
		}
	}
	if len(legacy) > 0 {
		// Old hold files saved only client IDs. The JWT store maps them to
		// their source keys. New holds also record the key with the hold.
		var clients map[string]clientJWTEntry
		if err := readOptionalHoldJSON(filepath.Join(filepath.Dir(path), ".client_jwts.json"), &clients); err != nil {
			return nil, err
		}
		for key, client := range clients {
			if legacy[client.ClientID] {
				held[key] = true
			}
		}
	}
	return held, nil
}

func readOptionalHoldJSON(path string, value any) error {
	data, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		return nil
	}
	if err == nil {
		err = json.Unmarshal(data, value)
	}
	if err != nil {
		return fmt.Errorf("could not read %s: %w", filepath.Base(path), err)
	}
	return nil
}

// readClientLimitHoldFileForUpdate reads the hold file for a read-modify-write.
// A missing file is an empty one, and invalid JSON is replaced. Any other read
// failure is returned so a transient error cannot wipe standing holds.
func readClientLimitHoldFileForUpdate(path string) (clientLimitHoldFile, error) {
	file := make(clientLimitHoldFile)
	b, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return file, nil
		}
		return nil, err
	}
	if json.Unmarshal(b, &file) != nil || file == nil {
		tlog("[client-limit] %s is not valid JSON, replacing it\n", filepath.Base(path))
		return make(clientLimitHoldFile), nil
	}
	return file, nil
}

// clientLimitStatusSource is the subset of *sdk.DeviceLocal that the miner
// observes for platform client-limit holds.
type clientLimitStatusSource interface {
	GetClientLimitStatus() *sdk.ClientLimitStatus
	AddClientLimitStatusChangeListener(listener sdk.ClientLimitStatusChangeListener) sdk.Sub
}

var _ clientLimitStatusSource = (*sdk.DeviceLocal)(nil)

type proxyClientLimitHoldListener struct {
	mu       sync.Mutex
	clientId string
	proxyKey string
	stopped  bool
	onStatus func(clientId, proxyKey string, st connect.ClientLimitStatus)
}

func (l *proxyClientLimitHoldListener) ClientLimitStatusChanged(status *sdk.ClientLimitStatus) {
	l.handle(status)
}

func (l *proxyClientLimitHoldListener) handle(status *sdk.ClientLimitStatus) {
	l.mu.Lock()
	if l.stopped {
		l.mu.Unlock()
		return
	}
	clientId := l.clientId
	proxyKey := l.proxyKey
	onStatus := l.onStatus
	l.mu.Unlock()

	var st connect.ClientLimitStatus
	if status != nil && status.Status == sdk.ClientLimitStatusExceeded && status.RetryTime > 0 {
		st = connect.ClientLimitStatus{
			Exceeded:  true,
			RetryTime: time.UnixMilli(status.RetryTime),
		}
	}
	onStatus(clientId, proxyKey, st)
}

func (l *proxyClientLimitHoldListener) stop() {
	l.mu.Lock()
	l.stopped = true
	l.mu.Unlock()
}

// watchProxyClientLimitHold observes client-limit hold changes on a slot's
// device and persists them to client_limit_hold.json with both the client ID
// and the source identity key.
//
// The pinned connect and sdk packages do not yet expose a synchronous
// pre-publish persistence hook on DeviceLocalSettings, so the miner observes
// holds through DeviceLocal.AddClientLimitStatusChangeListener as soon as the
// SDK publishes them.
func watchProxyClientLimitHold(src clientLimitStatusSource, clientId connect.Id, proxyKey string) (stop func()) {
	if src == nil {
		return func() {}
	}
	return watchProxyClientLimitHoldWithHandler(src, clientId.String(), proxyKey, func(id, key string, st connect.ClientLimitStatus) {
		if st.Exceeded {
			noteLiveProxyPlatformHold(key, st.RetryTime)
			persistNewClientLimitHold(id, st, []string{key})
		} else {
			clearLiveProxyPlatformHold(key)
			if err := persistClientLimitHold(id, st, time.Now()); err != nil {
				tlog("[client-limit] could not clear the hold: %v\n", err)
			}
		}
	})
}

func watchProxyClientLimitHoldWithHandler(
	src clientLimitStatusSource,
	clientId string,
	proxyKey string,
	onStatus func(clientId, proxyKey string, st connect.ClientLimitStatus),
) (stop func()) {
	listener := &proxyClientLimitHoldListener{
		clientId: clientId,
		proxyKey: proxyKey,
		onStatus: onStatus,
	}
	sub := src.AddClientLimitStatusChangeListener(listener)
	if initial := src.GetClientLimitStatus(); initial != nil && initial.Status == sdk.ClientLimitStatusExceeded && initial.RetryTime > 0 {
		listener.handle(initial)
	}
	var once sync.Once
	return func() {
		once.Do(func() {
			listener.stop()
			if sub != nil {
				sub.Close()
			}
		})
	}
}
