package miner

import (
	"encoding/json"
	"errors"
	"maps"
	"os"
	"sync"
	"time"

	"github.com/urnetwork/connect/extender"
)

// extender_bytes_tally.go keeps the bytes this extender relayed on each carrier
// over the provider's lifetime, split by IP family, across restarts and reboots.
//
// The serving core counts bytes in memory and starts again at zero with every
// provider process. This tally reads those cumulative counters on the same tick
// as the request tally and adds what is new to a saved total. The carriers hold
// relayed bytes only, the same figure the status shows as "relayed". The services
// hold every byte the extender moved, by service. Nothing records who the bytes
// belonged to.

const extenderBytesTallyFileName = "extender_bytes_tally.json"

// extenderBytesLifetime is what one carrier has relayed since the tally began.
// The totals can be larger than the family sums, because a connection with no
// known family counts only in the totals.
type extenderBytesLifetime struct {
	IngressBytes   uint64 `json:"ingress_bytes"`
	EgressBytes    uint64 `json:"egress_bytes"`
	IngressBytesV4 uint64 `json:"ingress_bytes_v4,omitempty"`
	IngressBytesV6 uint64 `json:"ingress_bytes_v6,omitempty"`
	EgressBytesV4  uint64 `json:"egress_bytes_v4,omitempty"`
	EgressBytesV6  uint64 `json:"egress_bytes_v6,omitempty"`
}

type extenderBytesTallyFile struct {
	// SinceUnix is when the tally first saw the extender, in unix seconds.
	SinceUnix int64                            `json:"since_unix"`
	Carriers  map[string]extenderBytesLifetime `json:"carriers"`
	// Services began later than Carriers in a file an older provider started.
	ServicesSinceUnix int64                            `json:"services_since_unix,omitempty"`
	Services          map[string]extenderBytesLifetime `json:"services,omitempty"`
}

type extenderBytesTally struct {
	// saveMu is held for the whole of Save, from the snapshot to the write, so a
	// second save cannot finish first and then be overwritten by an older one.
	saveMu sync.Mutex
	mu     sync.Mutex
	path   string
	now    func() time.Time

	sinceUnix int64
	carriers  map[string]extenderBytesLifetime

	servicesSinceUnix int64
	services          map[string]extenderBytesLifetime

	// the cumulative readings last taken from the running role, in this process
	last         map[string]extenderBytesLifetime
	lastServices map[string]extenderBytesLifetime
	dirty        bool
	// gen counts the changes to the totals. Save keeps the tally dirty when
	// the totals changed while it was writing.
	gen uint64
	// unread is true while the saved file exists but could not be read. Save
	// then reads it again first and adds what was counted since, so the saved
	// totals are never replaced by a count that began at zero.
	unread bool
	// afterSnapshot runs in Save between taking the snapshot and writing it,
	// so a test can change the totals at that point. It is nil otherwise.
	afterSnapshot func()
}

func newExtenderBytesTally(path string) *extenderBytesTally {
	return &extenderBytesTally{
		path:     path,
		now:      time.Now,
		carriers: map[string]extenderBytesLifetime{},
		last:     map[string]extenderBytesLifetime{},

		services:     map[string]extenderBytesLifetime{},
		lastServices: map[string]extenderBytesLifetime{},
	}
}

func extenderBytesLifetimeOf(stats extender.ExtenderCarrierByteStats) extenderBytesLifetime {
	return extenderBytesLifetime{
		IngressBytes:   stats.IngressBytes,
		EgressBytes:    stats.EgressBytes,
		IngressBytesV4: stats.IngressBytesV4,
		IngressBytesV6: stats.IngressBytesV6,
		EgressBytesV4:  stats.EgressBytesV4,
		EgressBytesV6:  stats.EgressBytesV6,
	}
}

// counterDelta counts a restarted counter from zero.
func counterDelta(current, previous uint64) uint64 {
	if current < previous {
		return current
	}
	return current - previous
}

func (c extenderBytesLifetime) minus(o extenderBytesLifetime) extenderBytesLifetime {
	return extenderBytesLifetime{
		IngressBytes:   counterDelta(c.IngressBytes, o.IngressBytes),
		EgressBytes:    counterDelta(c.EgressBytes, o.EgressBytes),
		IngressBytesV4: counterDelta(c.IngressBytesV4, o.IngressBytesV4),
		IngressBytesV6: counterDelta(c.IngressBytesV6, o.IngressBytesV6),
		EgressBytesV4:  counterDelta(c.EgressBytesV4, o.EgressBytesV4),
		EgressBytesV6:  counterDelta(c.EgressBytesV6, o.EgressBytesV6),
	}
}

func (c extenderBytesLifetime) plus(o extenderBytesLifetime) extenderBytesLifetime {
	return extenderBytesLifetime{
		IngressBytes:   c.IngressBytes + o.IngressBytes,
		EgressBytes:    c.EgressBytes + o.EgressBytes,
		IngressBytesV4: c.IngressBytesV4 + o.IngressBytesV4,
		IngressBytesV6: c.IngressBytesV6 + o.IngressBytesV6,
		EgressBytesV4:  c.EgressBytesV4 + o.EgressBytesV4,
		EgressBytesV6:  c.EgressBytesV6 + o.EgressBytesV6,
	}
}

func (c extenderBytesLifetime) zero() bool {
	return c == extenderBytesLifetime{}
}

// Observe folds the running role's cumulative per-carrier readings into the
// lifetime totals. The first reading of a carrier is its baseline: whatever it
// already counted is new to the tally. Each counter that decreases starts a
// new baseline independently.
func (t *extenderBytesTally) Observe(readings map[string]extender.ExtenderCarrierByteStats) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if len(readings) == 0 {
		return
	}
	if t.sinceUnix == 0 {
		t.sinceUnix = t.now().Unix()
		t.dirty = true
		t.gen++
	}
	for carrier, stats := range readings {
		current := extenderBytesLifetimeOf(stats)
		delta := current
		if previous, ok := t.last[carrier]; ok {
			delta = current.minus(previous)
		}
		t.last[carrier] = current
		if delta.zero() {
			continue
		}
		t.carriers[carrier] = t.carriers[carrier].plus(delta)
		t.dirty = true
		t.gen++
	}
}

// Rebase forgets the last readings: the role was replaced and its counters
// start from zero again.
func (t *extenderBytesTally) Rebase() {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.last = map[string]extenderBytesLifetime{}
	t.lastServices = map[string]extenderBytesLifetime{}
}

// ObserveServices folds the running role's cumulative per-service readings into
// the lifetime totals, as Observe does for the carriers.
func (t *extenderBytesTally) ObserveServices(readings map[string]extender.ExtenderByteCount) {
	t.mu.Lock()
	defer t.mu.Unlock()
	for service, count := range readings {
		current := extenderBytesLifetime{IngressBytes: count.IngressBytes, EgressBytes: count.EgressBytes}
		delta := current.minus(t.lastServices[service])
		t.lastServices[service] = current
		if delta.zero() {
			continue
		}
		if t.servicesSinceUnix == 0 {
			t.servicesSinceUnix = t.now().Unix()
		}
		t.services[service] = t.services[service].plus(delta)
		t.dirty = true
		t.gen++
	}
}

// Lifetime returns a copy of the saved totals and when the tally began.
func (t *extenderBytesTally) Lifetime() (since time.Time, carriers map[string]extenderBytesLifetime) {
	t.mu.Lock()
	defer t.mu.Unlock()
	carriers = make(map[string]extenderBytesLifetime, len(t.carriers))
	for carrier, total := range t.carriers {
		carriers[carrier] = total
	}
	if t.sinceUnix != 0 {
		since = time.Unix(t.sinceUnix, 0)
	}
	return since, carriers
}

// ServicesLifetime returns a copy of the saved per-service totals and when they
// began.
func (t *extenderBytesTally) ServicesLifetime() (since time.Time, services map[string]extenderBytesLifetime) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.servicesSinceUnix != 0 {
		since = time.Unix(t.servicesSinceUnix, 0)
	}
	return since, maps.Clone(t.services)
}

// Load reads the saved totals. A missing file is an empty tally.
func (t *extenderBytesTally) Load() error {
	b, err := os.ReadFile(t.path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		t.mu.Lock()
		t.unread = true
		t.mu.Unlock()
		return err
	}
	var file extenderBytesTallyFile
	if err := json.Unmarshal(b, &file); err != nil {
		preserveCorruptTally(t.path, err, tlog)
		return err
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	t.unread = false
	t.sinceUnix = file.SinceUnix
	t.carriers = map[string]extenderBytesLifetime{}
	for carrier, total := range file.Carriers {
		t.carriers[carrier] = total
	}
	t.servicesSinceUnix = file.ServicesSinceUnix
	t.services = map[string]extenderBytesLifetime{}
	maps.Copy(t.services, file.Services)
	return nil
}

// recoverUnread reads the saved file again after a failed Load and adds the
// bytes counted since to its totals. A file that is still unreadable leaves
// everything as it is. A file with bad contents is replaced, as a first start.
func (t *extenderBytesTally) recoverUnread() error {
	b, err := os.ReadFile(t.path)
	var file extenderBytesTallyFile
	switch {
	case errors.Is(err, os.ErrNotExist):
	case err != nil:
		return err
	default:
		if err := json.Unmarshal(b, &file); err != nil {
			preserveCorruptTally(t.path, err, tlog)
			file = extenderBytesTallyFile{}
		}
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	merged := make(map[string]extenderBytesLifetime, len(file.Carriers)+len(t.carriers))
	for carrier, total := range file.Carriers {
		merged[carrier] = total
	}
	for carrier, add := range t.carriers {
		m := merged[carrier]
		m.IngressBytes += add.IngressBytes
		m.EgressBytes += add.EgressBytes
		m.IngressBytesV4 += add.IngressBytesV4
		m.IngressBytesV6 += add.IngressBytesV6
		m.EgressBytesV4 += add.EgressBytesV4
		m.EgressBytesV6 += add.EgressBytesV6
		merged[carrier] = m
	}
	t.carriers = merged
	services := map[string]extenderBytesLifetime{}
	maps.Copy(services, file.Services)
	for service, add := range t.services {
		services[service] = services[service].plus(add)
	}
	t.services = services
	if file.ServicesSinceUnix != 0 && (t.servicesSinceUnix == 0 || file.ServicesSinceUnix < t.servicesSinceUnix) {
		t.servicesSinceUnix = file.ServicesSinceUnix
	}
	if file.SinceUnix != 0 && (t.sinceUnix == 0 || file.SinceUnix < t.sinceUnix) {
		t.sinceUnix = file.SinceUnix
	}
	t.unread = false
	t.dirty = true
	t.gen++
	return nil
}

// Save writes the totals if they changed since the last save. While the saved
// file could not be read it writes nothing, and tries to read it on every call.
func (t *extenderBytesTally) Save() error {
	t.saveMu.Lock()
	defer t.saveMu.Unlock()
	t.mu.Lock()
	unread := t.unread
	t.mu.Unlock()
	if unread {
		if err := t.recoverUnread(); err != nil {
			return err
		}
	}
	t.mu.Lock()
	if !t.dirty {
		t.mu.Unlock()
		return nil
	}
	savedGen := t.gen
	file := extenderBytesTallyFile{SinceUnix: t.sinceUnix, Carriers: make(map[string]extenderBytesLifetime, len(t.carriers))}
	for carrier, total := range t.carriers {
		file.Carriers[carrier] = total
	}
	file.ServicesSinceUnix = t.servicesSinceUnix
	file.Services = maps.Clone(t.services)
	hook := t.afterSnapshot
	t.mu.Unlock()
	if hook != nil {
		hook()
	}
	b, err := json.Marshal(file)
	if err != nil {
		return err
	}
	if err := atomicWriteFile(t.path, b, 0600); err != nil {
		return err
	}
	t.mu.Lock()
	if t.gen == savedGen {
		t.dirty = false
	}
	t.mu.Unlock()
	return nil
}

// extenderBytesProcessState is the one tally the process keeps. It is loaded
// from the state directory on first use. The serving core's counters are process
// wide, so one reading serves every caller. A background pass folds them in and
// saves them every few seconds, so the saved totals do not depend on anyone
// reading the status.
type extenderBytesProcessState struct {
	sync.Mutex
	tally    *extenderBytesTally
	loaded   bool
	ticking  bool
	lastSave time.Time
}

var extenderBytesProcess extenderBytesProcessState

// extenderBytesTallyPath is where the tally is saved. A test sets it to return
// an empty path, which keeps the tally in memory.
var extenderBytesTallyPath = func() (string, error) {
	return providerStatePath(extenderBytesTallyFileName)
}

// extenderProcessStats reads the process wide carrier counters. A test replaces it.
var extenderProcessStats = extender.ProcessCarrierByteStats

// extenderProcessServiceStats reads the process wide service counters. A test
// replaces it.
var extenderProcessServiceStats = extender.ProcessServiceByteCounts

const extenderBytesSaveEvery = 15 * time.Second

// extenderBytesLifetimeUpdate folds the given cumulative carrier counters into
// the saved totals and returns when the count began and the totals per carrier.
// A nil stats map only reads the totals.
func extenderBytesLifetimeUpdate(stats map[string]extender.ExtenderCarrierByteStats, now time.Time) (time.Time, map[string]extenderBytesLifetime) {
	p := &extenderBytesProcess
	p.Lock()
	defer p.Unlock()
	return p.updateLocked(stats, nil, now)
}

// extenderBytesObserveProcess reads the process counters and folds them into the
// totals under one lock, so a slower caller can never apply an older reading
// after a newer one. A tally sees an older reading as a counter reset, which
// would add the whole old value again. It returns the reading with the totals.
func extenderBytesObserveProcess(now time.Time) (map[string]extender.ExtenderCarrierByteStats, time.Time, map[string]extenderBytesLifetime) {
	p := &extenderBytesProcess
	p.Lock()
	defer p.Unlock()
	stats := extenderProcessStats(now)
	services := extenderServiceByteCounts(extenderProcessServiceStats()).byService()
	since, lifetime := p.updateLocked(stats, services, now)
	return stats, since, lifetime
}

// extenderServiceBytesReadingSnapshot reads the process wide service counts and
// folds them into the saved lifetime totals under the same lock, and returns the
// live counts, when the saved totals began and the saved totals.
func extenderServiceBytesReadingSnapshot(now time.Time) (extenderServiceByteCounts, time.Time, map[string]extenderBytesLifetime) {
	p := &extenderBytesProcess
	p.Lock()
	defer p.Unlock()
	liveRaw := extenderProcessServiceStats()
	p.updateLocked(nil, extenderServiceByteCounts(liveRaw).byService(), now)
	since, saved := p.tally.ServicesLifetime()
	return extenderServiceByteCounts(liveRaw), since, saved
}

// updateLocked loads the tally the first time, folds in the stats, saves when
// the interval has passed and returns the totals. The caller holds the lock.
func (p *extenderBytesProcessState) updateLocked(stats map[string]extender.ExtenderCarrierByteStats, services map[string]extender.ExtenderByteCount, now time.Time) (time.Time, map[string]extenderBytesLifetime) {
	if p.tally == nil {
		path, err := extenderBytesTallyPath()
		if err != nil {
			path = ""
		}
		p.tally = newExtenderBytesTally(path)
	}
	if !p.loaded {
		p.loaded = true
		if p.tally.path != "" {
			if err := p.tally.Load(); err != nil {
				importantLogf("🌉⚠️ [extender] the saved byte tally %s could not be read (%v); counting from zero. A file that cannot be read is kept and merged once it can, and one with bad contents is replaced.\n", p.tally.path, err)
			}
		}
	}
	if p.tally.path != "" && !p.ticking {
		p.ticking = true
		go extenderBytesTallyLoop()
	}
	if stats != nil {
		p.tally.Observe(stats)
	}
	if services != nil {
		p.tally.ObserveServices(services)
	}
	if stats != nil || services != nil {
		if p.tally.path != "" && now.Sub(p.lastSave) >= extenderBytesSaveEvery {
			p.lastSave = now
			if err := p.tally.Save(); err != nil {
				tlog("🌉⚠️ [extender] could not save the byte tally to %s: %v\n", p.tally.path, err)
			}
		}
	}
	return p.tally.Lifetime()
}

// extenderBytesTallyLoop keeps the totals current when nobody reads the status.
// It runs for the life of the process and only starts when the tally has a file.
func extenderBytesTallyLoop() {
	ticker := time.NewTicker(extenderBytesSaveEvery)
	defer ticker.Stop()
	for now := range ticker.C {
		extenderBytesObserveProcess(now)
		logExtenderTraffic(now)
	}
}
