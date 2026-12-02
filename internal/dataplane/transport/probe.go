// Copyright 2026 The Lattice Authors, Inc.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package transport

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"time"

	"github.com/alatticeio/lattice/internal/agent/config"
	"github.com/alatticeio/lattice/internal/agent/infra"
	"github.com/alatticeio/lattice/internal/agent/log"
	"github.com/alatticeio/lattice/internal/signal"

	"github.com/pion/ice/v4"
)

var (
	_ infra.Probe = (*Probe)(nil)
)

// Probe manages the connection lifecycle to a single remote peer.
type Probe struct {
	mu          sync.RWMutex
	localId     infra.PeerIdentity
	remoteId    infra.PeerIdentity
	iceDialer   infra.Dialer
	relayDialer infra.Dialer
	iceState    ice.ConnectionState
	signal      infra.SignalService
	log         *log.Logger

	// State machine guards lifecycle transitions.
	sm *StateMachine

	// Configurator handles WireGuard side-effects (peer, route, NAT).
	configurator ConnectionConfigurator

	// Factory funcs for creating fresh dialers on restart.
	newIceDialer   func() infra.Dialer
	newRelayDialer func() infra.Dialer
	enableRelay    bool

	// onBeforeRestart is called before rebuilding dialers to clean up
	// stale WireGuard peer state.
	onBeforeRestart func()

	// Epoch and running for discover() goroutine coordination.
	epoch             atomic.Uint64
	running           atomic.Bool
	restartInProgress atomic.Bool

	// rttNano records the latest direct-path echo RTT (nanoseconds; 0 =
	// unknown / not measured yet). Written by startPathPing's echo loop.
	rttNano atomic.Int64

	// startedAt records when the current Probing cycle began, so the factory
	// reconciler can restart probes frozen in Probing. A discover goroutine
	// that loses the epoch race returns without touching the probe state,
	// which would otherwise leave the probe in Probing forever.
	startedAt atomic.Int64

	// currentTransport holds the active transport.
	currentTransport infra.Transport

	// firstFailureAt tracks consecutive failure duration for 60s timeout.
	muFail         sync.Mutex
	firstFailureAt time.Time

	// Liveness ticker: polls WireGuard LastHandshakeTime to detect silent
	// peer failures after a transport is established.
	getStats       func(pubKey string) (PeerStats, error)
	muLiveness     sync.Mutex
	livenessCancel context.CancelFunc

	// Relay→direct upgrade retries (see probe_upgrade.go).
	upgradeMu          sync.Mutex
	upgradeTimer       *time.Timer
	upgradeTries       int
	startUpgradeShadow func(epoch uint64) // test hook; defaults to beginUpgradeAttempt

	// Make-before-break upgrade shadow (ADR-0007, probe_shadow_upgrade.go):
	// the one in-flight background attempt to a relayed peer.
	shadowMu  sync.Mutex
	shadow    *shadowUpgrade
	newShadow func(attemptID string, onResult func(infra.Transport, error)) *shadowUpgrade

	// pathPing sends a direct-path echo (nil disables the check); pathRestart
	// is a test hook that replaces restart when the path is declared dead.
	pathPing    pathPinger
	pathRestart func()
}

// State returns the peer's current connection lifecycle state
// (probing / ice-ready / relay-ready / failed / closed).
func (p *Probe) State() PeerState {
	return p.sm.Current()
}

// RemoteAppID returns the remote peer's AppID.
func (p *Probe) RemoteAppID() string {
	return p.remoteId.AppID
}

func (p *Probe) Handle(ctx context.Context, remoteId infra.PeerIdentity, packet *signal.SignalPacket) error {
	// ADR-0007: upgrade-probe signaling is routed to the shadow dialer and
	// must never reach the main dialers — a marked SYN would otherwise be
	// misread as a remote restart (relay dialer) or answered from the main
	// ICE agent (ice dialer), polluting live state.
	if isUpgradeSignal(packet) {
		return p.handleShadowSignal(ctx, packet)
	}
	switch packet.Dialer {
	case signal.DialerType_ICE:
		p.mu.RLock()
		d := p.iceDialer
		p.mu.RUnlock()
		if d == nil {
			return nil
		}
		return d.Handle(ctx, p.remoteId, packet)
	case signal.DialerType_Relay:
		p.mu.RLock()
		d := p.relayDialer
		p.mu.RUnlock()
		if d == nil {
			return nil
		}
		return d.Handle(ctx, p.remoteId, packet)
	}
	return nil
}

// startLivenessTicker starts a background goroutine that polls the WireGuard
// LastHandshakeTime every 15 s. If the handshake is stale (> 45 s), the
// probe is restarted so that a new connection can be established.
func (p *Probe) startLivenessTicker() {
	if p.getStats == nil {
		return
	}
	p.muLiveness.Lock()
	defer p.muLiveness.Unlock()
	if p.livenessCancel != nil {
		p.livenessCancel()
	}
	ctx, cancel := context.WithCancel(context.Background())
	p.livenessCancel = cancel
	go p.runLiveness(ctx)
}

func (p *Probe) stopLivenessTicker() {
	p.muLiveness.Lock()
	defer p.muLiveness.Unlock()
	if p.livenessCancel != nil {
		p.livenessCancel()
		p.livenessCancel = nil
	}
}

// Liveness thresholds must clear WireGuard's own rekey cadence: with no
// payload traffic the handshake only refreshes when the initiator rekeys
// (REKEY_AFTER_TIME ≈ 120 s), so a 45 s threshold declared healthy probes
// stale every ~45 s and restart-looped idle peers forever (observed live:
// ice-ready → failed every 45.0 s). 180 s covers the rekey window with
// margin while still catching genuinely dead peers within ~3 min.
const livenessInterval = 15 * time.Second
const livenessThreshold = 180 * time.Second

func (p *Probe) runLiveness(ctx context.Context) {
	ticker := time.NewTicker(livenessInterval)
	defer ticker.Stop()
	pubKey := p.remoteId.PublicKey.String()
	tracker := newLivenessTracker(time.Now())
	consecutiveErrs := 0
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			// Only monitor liveness when a transport is established.
			state := p.sm.Current()
			if state != StateICEReady && state != StateRelayReady {
				return
			}
			stats, err := p.getStats(pubKey)
			if err != nil {
				// Transient query failures (wgctrl hiccup, busy device) must
				// not silently kill monitoring for the peer; stop only after
				// repeated consecutive failures.
				consecutiveErrs++
				if consecutiveErrs >= 4 {
					p.log.Warn("liveness: handshake query keeps failing, stopping ticker",
						"remoteId", p.remoteId.AppID, "err", err)
					return
				}
				continue
			}
			consecutiveErrs = 0
			switch tracker.observe(time.Now(), stats) {
			case livenessHandshakeStale:
				p.log.Warn("WireGuard handshake stale, restarting probe",
					"remoteId", p.remoteId.AppID, "lastHandshake", stats.LastHandshake)
				go p.restart()
				return
			case livenessRxStalled:
				p.log.Warn("no data received from peer, restarting probe",
					"remoteId", p.remoteId.AppID, "stalledFor", rxStallThreshold)
				go p.restart()
				return
			}
			p.log.Debug("liveness: ok",
				"remoteId", p.remoteId.AppID, "handshakeAge", time.Since(stats.LastHandshake).Round(time.Second), "rxBytes", stats.RxBytes)
		}
	}
}

// restart replaces both dialers with fresh instances and re-runs discovery.
func (p *Probe) restart() {
	if !p.restartInProgress.CompareAndSwap(false, true) {
		return // another restart already in flight
	}
	defer p.restartInProgress.Store(false)

	p.stopLivenessTicker()
	p.cancelUpgrade(false)
	p.cancelShadow()

	if p.newIceDialer == nil {
		return
	}
	// Clean up stale WireGuard peer state.
	if p.onBeforeRestart != nil {
		p.onBeforeRestart()
	}
	p.mu.Lock()
	p.iceDialer = p.newIceDialer()
	if p.newRelayDialer != nil {
		p.relayDialer = p.newRelayDialer()
	}
	p.mu.Unlock()

	p.epoch.Add(1)
	// Ensure the state machine is in Failed (or already there) so that Start()
	// can transition to Probing. This handles the case where restart() is called
	// directly from a connected state (e.g. ICEReady/RelayReady via Relay OnRestart).
	// The transition is a no-op if state is already Failed.
	_ = p.sm.Transition(StateFailed)
	p.running.Store(false)
	_ = p.Start(context.Background(), p.remoteId)
}

// Close permanently stops this probe.
func (p *Probe) Close() {
	p.stopLivenessTicker()
	p.cancelUpgrade(true)
	p.newShadow = nil // onShadowResult must not re-arm on a closed probe
	p.cancelShadow()
	p.mu.Lock()
	p.newIceDialer = nil
	p.newRelayDialer = nil
	d := p.iceDialer
	p.iceDialer = nil
	wd := p.relayDialer
	p.relayDialer = nil
	p.mu.Unlock()

	if d != nil {
		d.Close() //nolint:errcheck
	}
	if wd != nil {
		wd.Close() //nolint:errcheck
	}
}

func (p *Probe) OnConnectionStateChange(state ice.ConnectionState) {
	p.mu.Lock()
	p.iceState = state
	p.mu.Unlock()
	p.log.Debug("Setting new connection status", "state", state)
}

// SyncAllowedIPs re-applies this peer's WireGuard AllowedIPs from a locally
// computed value — e.g. the server-side netmap widened it to 0.0.0.0/0 after
// this node selected the peer as an exit-node route provider. This is
// independent of P2P signaling: the signaling handshake only ever carries
// the remote peer's self-description, which has no notion of "who selected
// me as their exit route" (that's a consumer-side, per-viewer decision), so
// it can never carry this value. The configurator is idempotent per
// (publicKey, allowedIPs), so calling this with an unchanged value is a
// cheap no-op — safe to call on every netmap application.
func (p *Probe) SyncAllowedIPs(allowedIPs string) error {
	if allowedIPs == "" || p.configurator == nil {
		return nil
	}
	return p.configurator.RegisterPeer(p.remoteId.PublicKey.String(), allowedIPs)
}

func (p *Probe) Start(ctx context.Context, remoteId infra.PeerIdentity) error {
	if !p.running.CompareAndSwap(false, true) {
		p.log.Warn("Probe already started")
		return nil
	}

	myEpoch := p.epoch.Load()
	p.log.Debug("Start probe peer", "localId", p.localId, "remoteId", remoteId)

	// Transition to Probing (valid from Created or Failed).
	// If the transition is rejected (e.g. already ICEReady/RelayReady), the probe
	// is already connected — reset the running flag and return without starting a
	// new discovery goroutine. This prevents the closed ICE dialer from being
	// re-used, which would immediately return ErrDialerClosed, trigger StateFailed,
	// and tear down the WireGuard peer on every ApplyFullConfig call.
	if err := p.sm.Transition(StateProbing); err != nil {
		p.running.Store(false)
		p.log.Debug("probe already connected, skipping start", "state", p.sm.Current())
		return nil
	}
	p.startedAt.Store(time.Now().UnixNano())

	go func() {
		t, err := p.discover(ctx)

		if p.epoch.Load() != myEpoch {
			if t != nil {
				t.Close() //nolint:errcheck
			}
			return
		}
		p.running.Store(false)

		if err != nil {
			p.log.Error("Discover transport failed", err)
			p.onFailure(err)
			return
		}

		p.onSuccess(t)
	}()

	return nil
}

func (p *Probe) Ping(ctx context.Context) error {
	return nil
}

// onSuccess handles the first successful transport connection.
func (p *Probe) onSuccess(transport infra.Transport) {
	p.mu.Lock()
	p.currentTransport = transport
	p.mu.Unlock()

	transportType := transport.Type()
	if transportType == infra.ICE {
		_ = p.sm.Transition(StateICEReady)
		p.cancelUpgrade(true)
		p.startEndpointGuard()
		p.startPathPing()
	} else {
		_ = p.sm.Transition(StateRelayReady)
		p.scheduleUpgrade()
	}

	p.startLivenessTicker()
}

// onFailure handles discovery failure.
func (p *Probe) onFailure(err error) {
	// ErrDialerClosed: clean session transition, restart immediately.
	if errors.Is(err, ErrDialerClosed) {
		p.muFail.Lock()
		p.firstFailureAt = time.Time{}
		p.muFail.Unlock()
		_ = p.sm.Transition(StateFailed)
		p.restart()
		return
	}

	p.muFail.Lock()
	if p.firstFailureAt.IsZero() {
		p.firstFailureAt = time.Now()
	}
	elapsed := time.Since(p.firstFailureAt)
	p.muFail.Unlock()

	if elapsed >= 60*time.Second {
		p.log.Info("peer unreachable for 60s, closing probe", "remoteId", p.remoteId.AppID)
		// Probing -> Closed is not a legal transition, so go through Failed
		// (which also removes the WireGuard peer). Asking for Closed directly
		// was silently rejected and left the probe in Probing with no
		// discovery running.
		_ = p.sm.Transition(StateFailed)
		_ = p.sm.Transition(StateClosed)
		// Factory handles probe removal externally.
		return
	}

	p.log.Warn("discover failed, retrying in 10s", "remoteId", p.remoteId.AppID, "err", err)
	_ = p.sm.Transition(StateFailed)
	time.AfterFunc(10*time.Second, p.restart)
}

func (p *Probe) relayEnabled() bool {
	return p.enableRelay || config.Conf.EnableRelay
}

// discover races ICE and Relay dialers concurrently.
func (p *Probe) discover(ctx context.Context) (infra.Transport, error) {
	dialerCount := 1
	if p.relayEnabled() {
		dialerCount = 2
	}

	// Capture dialers under the read-lock so that a concurrent restart() cannot
	// swap p.iceDialer/p.relayDialer between Prepare() and Dial() calls below.
	p.mu.RLock()
	iceD := p.iceDialer
	relayD := p.relayDialer
	p.mu.RUnlock()

	result := make(chan infra.Transport, dialerCount)
	errs := make(chan error, dialerCount)
	var relayWon atomic.Bool
	// upgradeTarget records the transport claimed by the Relay→ICE upgrade
	// path: it is also delivered via result, and the loser-drainer below
	// must not close it (it lives on as currentTransport).
	var upgradeTarget atomic.Value
	var racers sync.WaitGroup
	racers.Add(dialerCount)

	go func() {
		defer racers.Done()
		p.log.Debug("Starting ice dialer", "remoteId", p.remoteId)
		if err := iceD.Prepare(ctx, p.remoteId); err != nil {
			p.log.Error("Prepare failed", err)
			errs <- err
			return
		}
		t, err := iceD.Dial(ctx)
		if err != nil {
			errs <- err
			return
		}
		result <- t
		if relayWon.Load() {
			upgradeTarget.Store(t)
			if err = p.handleUpgradeTransport(t); err != nil {
				p.log.Error("Upgrade transport failed", err)
			}
		}
	}()

	if p.relayEnabled() {
		go func() {
			defer racers.Done()
			p.log.Debug("Starting relay dialer", "remoteId", p.remoteId)
			if err := relayD.Prepare(ctx, p.remoteId); err != nil {
				errs <- err
				return
			}
			t, err := relayD.Dial(ctx)
			if err != nil {
				errs <- err
				return
			}
			result <- t
		}()
	}

	// When this discovery settles, close losing transports that still
	// arrive: without this, the Relay dial completing after ICE already won
	// leaves an open relay session parked in the buffered channel until
	// process restart. racers.Wait() guarantees the upgrade path (which
	// sets upgradeTarget before its goroutine exits) is fully decided
	// before the drain reads it.
	defer func() {
		go func() {
			racers.Wait()
			for {
				select {
				case t := <-result:
					if claimed, _ := upgradeTarget.Load().(infra.Transport); t != claimed {
						t.Close() //nolint:errcheck
					}
				default:
					return
				}
			}
		}()
	}()

	failed := 0
	var lastErr error
	for {
		select {
		case t := <-result:
			if t.Type() == infra.Relay && p.relayEnabled() {
				select {
				case iceT := <-result:
					_ = t.Close()
					return iceT, nil
				case <-time.After(500 * time.Millisecond):
					relayWon.Store(true)
				}
			}
			return t, nil
		case err := <-errs:
			lastErr = err
			failed++
			if failed == dialerCount {
				return nil, lastErr
			}
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
}

func (p *Probe) handleUpgradeTransport(newTransport infra.Transport) error {
	p.log.Debug("Upgrade transport....", "newTransport", newTransport)
	p.mu.Lock()
	old := p.currentTransport
	p.currentTransport = newTransport
	p.mu.Unlock()

	// Close old after delay.
	if old != nil {
		go func() {
			time.Sleep(2 * time.Second)
			old.Close() //nolint:errcheck
		}()
	}

	// Transition RelayReady -> ICEReady: WG config handled by state machine callbacks.
	_ = p.sm.Transition(StateICEReady)
	p.cancelUpgrade(true)
	p.startEndpointGuard()
	p.startPathPing()
	return nil
}
