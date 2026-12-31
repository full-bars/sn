package miner

import (
	"fmt"
	"slices"
	"sync"
	"time"

	"github.com/urnetwork/connect/extender"
)

// extender_observation.go publishes the extender's latest reading process-wide.
//
// Every slot builds its own providerExtenderStatusListener, and only the direct
// slot's device carries an enabled extender role. A slot's listener is a local
// variable inside a worker, so without this the /metrics scrape and the control
// reply have no way to read the one reading that matters.
//
// The published reading carries the listener it came from. That identity is
// what keeps a proxy slot, or a direct listener that has been replaced, from
// erasing the reading of the listener that is actually running.

var extenderObservationLock sync.Mutex
var extenderObservationKnown bool
var extenderObservationListener *providerExtenderStatusListener
var extenderObservationState providerExtenderObservation
var extenderDetailState providerExtenderDetail

// setProviderExtenderObservation records an enabled reading and the listener it
// came from. A newer direct listener replaces an older one, which is what
// `provider direct off` followed by `provider direct on` produces.
func setProviderExtenderObservation(listener *providerExtenderStatusListener, observation providerExtenderObservation, detail providerExtenderDetail) {
	extenderObservationLock.Lock()
	defer extenderObservationLock.Unlock()
	if listener != nil && listener.retired {
		return
	}
	extenderObservationListener = listener
	extenderObservationState = observation
	extenderDetailState = detail
	extenderObservationKnown = true
	noteExtenderListenLocked(observation, time.Now())
}

// extenderBlockedAfter is how long the extender must stay unable to bind
// before the main health verdict says so. A shorter block is usually a restart
// race.
const extenderBlockedAfter = 15 * time.Minute

// extenderListenFailedSince is when the enabled extender first failed to bind
// and has not bound since. Zero while it listens or is off. Guarded by
// extenderObservationLock.
var extenderListenFailedSince time.Time

// noteExtenderListenLocked keeps extenderListenFailedSince in step with the
// published reading: it starts on the first failed reading of an enabled
// extender and ends on any reading that listens or is off.
func noteExtenderListenLocked(observation providerExtenderObservation, now time.Time) {
	if observation.Known && observation.Enabled && observation.ListenFailed && !observation.Listening {
		if extenderListenFailedSince.IsZero() {
			extenderListenFailedSince = now
		}
		return
	}
	extenderListenFailedSince = time.Time{}
}

// providerExtenderBlockedClause is the clause the main health verdict gets when
// the extender is on and its port (tcp 443) has stayed unbound for more than 15
// minutes, for example "Extender not listed: tcp 443 could not be bound for
// 1h20m." It is empty otherwise, and always empty while the extender is off.
func providerExtenderBlockedClause(now time.Time) string {
	extenderObservationLock.Lock()
	since := extenderListenFailedSince
	known := extenderObservationKnown
	state := extenderObservationState
	detail := extenderDetailState
	extenderObservationLock.Unlock()
	if !known || !state.Enabled || since.IsZero() || state.Listening {
		return ""
	}
	blocked := now.Sub(since)
	if blocked <= extenderBlockedAfter {
		return ""
	}
	minutes := int(blocked.Round(time.Minute) / time.Minute)
	span := fmt.Sprintf("%dm", minutes)
	if minutes >= 60 {
		span = fmt.Sprintf("%dh%02dm", minutes/60, minutes%60)
	}
	label := "Extender not listed"
	if detail.WebRtcCarrier {
		label = "Extender on webrtc"
	}
	return fmt.Sprintf("%s: tcp 443 could not be bound for %s.", label, span)
}

// retireProviderExtenderObservation stops this listener from publishing and
// drops its reading if it is the published one. A late callback that already
// started cannot store a reading after this returns.
func retireProviderExtenderObservation(listener *providerExtenderStatusListener) {
	extenderCarriers.retire(listener)
	extenderObservationLock.Lock()
	defer extenderObservationLock.Unlock()
	if listener != nil {
		listener.retired = true
	}
	if extenderObservationKnown && extenderObservationListener == listener {
		extenderObservationKnown = false
		extenderListenFailedSince = time.Time{}
		extenderObservationListener = nil
		extenderObservationState = providerExtenderObservation{}
		extenderDetailState = providerExtenderDetail{}
	}
}

// clearProviderExtenderObservation drops the published reading when it belongs
// to this listener.
//
// Nothing else would replace the last enabled reading when the role stops. The
// status watch exits on context cancellation, so `provider direct off` and a
// device teardown would otherwise leave the scrape claiming an extender that is
// no longer running. A listener that is not the published one clears nothing,
// so a proxy slot cannot erase the direct slot's reading.
func clearProviderExtenderObservation(listener *providerExtenderStatusListener) {
	extenderObservationLock.Lock()
	defer extenderObservationLock.Unlock()
	if !extenderObservationKnown || extenderObservationListener != listener {
		return
	}
	extenderObservationKnown = false
	extenderListenFailedSince = time.Time{}
	extenderObservationListener = nil
	extenderObservationState = providerExtenderObservation{}
	extenderDetailState = providerExtenderDetail{}
}

// providerExtenderObservationLatest returns the latest enabled reading, or nil
// when no extender has published since this process started. Nil is what keeps
// the families absent rather than publishing a fabricated zero.
func providerExtenderObservationLatest() *providerExtenderObservation {
	extenderObservationLock.Lock()
	defer extenderObservationLock.Unlock()
	if !extenderObservationKnown {
		return nil
	}
	observation := extenderObservationState
	return &observation
}

// resetProviderExtenderObservation drops the published reading whatever its
// owner. A test uses it so one test's extender cannot be read by the next.
func resetProviderExtenderObservation() {
	extenderObservationLock.Lock()
	defer extenderObservationLock.Unlock()
	extenderObservationKnown = false
	extenderListenFailedSince = time.Time{}
	extenderObservationListener = nil
	extenderObservationState = providerExtenderObservation{}
	extenderDetailState = providerExtenderDetail{}
	extender.ResetProcessCarrierStats()
	extenderGossipNodeByteCounts.reset()
}

// The metrics seam reads what the listener published.
func init() {
	metricsSeamExtender = providerExtenderObservationLatest
}

// providerExtenderControlLatest returns the published reading with its detail
// for the control reply, or nil when none has been published.
func providerExtenderControlLatest() *providerExtenderControlReading {
	extenderObservationLock.Lock()
	defer extenderObservationLock.Unlock()
	if !extenderObservationKnown {
		return nil
	}
	detail := extenderDetailState
	detail.Carriers = extenderCarrierReadings(detail.Carriers)
	detail.CarrierBytes = extenderCarrierBytesReadings(time.Now())
	if since, _ := extenderBytesLifetimeUpdate(nil, time.Now()); !since.IsZero() {
		detail.CarrierBytesSinceUnixMs = since.UnixMilli()
	}
	serviceBytes, serviceSince, serviceLifetime := extenderServiceBytesReadingSnapshot(time.Now())
	detail.ServiceBytes = serviceBytesReadings(serviceBytes, serviceLifetime)
	if !serviceSince.IsZero() {
		detail.ServiceBytesSinceUnixMs = serviceSince.UnixMilli()
	}
	detail.Dns53State = determineDns53State(&extenderObservationState, &detail, globalControlState)
	detail.Ports = buildExtenderPortReadings(&extenderObservationState, &detail, globalControlState)
	secretCount, secretSource, privateAddrs, privateSource := privateExtenderSummary()
	detail.Private = secretCount > 0
	detail.SecretCount = secretCount
	detail.SecretSource = secretSource
	detail.PrivateExtenders = privateAddrs
	detail.PrivateExtendersSource = privateSource
	return &providerExtenderControlReading{providerExtenderObservation: extenderObservationState, providerExtenderDetail: detail}
}

// providerExtenderControlForState includes operator intent even before the
// direct slot has published an observation.
func providerExtenderControlForState(state *controlState) *providerExtenderControlReading {
	reason := ""
	if !extenderSettingEnabled(state) {
		reason = "turned off by the extender setting. Turn it back on with: urnet-tools extender on"
	} else if !isDirectEnabled() {
		reason = "direct providing is disabled, and the extender only runs on the direct slot. Turn direct back on with: provider direct on"
	} else if globalExtenderToggle.budgetWithheld() {
		reason = "activation budget is holding the extender role"
	}
	reading := providerExtenderControlLatest()
	if reason != "" {
		if reading == nil {
			reading = &providerExtenderControlReading{}
		}
		reading.Known = true
		reading.Enabled = false
		reading.Listening = false
		reading.ActivatedV4 = false
		reading.ActivatedV6 = false
		reading.OffReason = reason
	}
	if reading != nil {
		reading.Dns53State = determineDns53State(&reading.providerExtenderObservation, &reading.providerExtenderDetail, state)
		reading.Ports = buildExtenderPortReadings(&reading.providerExtenderObservation, &reading.providerExtenderDetail, state)
	}
	return reading
}

func providerExtenderControlCarriers() []extenderCarrierReading {
	extenderObservationLock.Lock()
	var base []extenderCarrierReading
	if extenderObservationKnown && len(extenderDetailState.Carriers) > 0 {
		base = slices.Clone(extenderDetailState.Carriers)
	}
	extenderObservationLock.Unlock()
	return extenderCarrierReadings(base)
}
