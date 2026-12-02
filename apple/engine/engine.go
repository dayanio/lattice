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

// Package engine is the Lattice mesh engine for Apple platforms, embedded in
// a Network Extension (NEPacketTunnelProvider) via gomobile bind.
//
// It runs the same enrollment and WireGuard data plane as the standalone
// agent (NATS registration, netmap convergence, wireguard-go), with packets
// bridged to the NE flow through packetTUN (unexported wireguard-go tun.Device adapter) instead of a kernel TUN. Route
// and address setup are owned by the Swift side via
// NEPacketTunnelNetworkSettings, reported through EngineDelegate.OnTunnelUp.
package engine

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/alatticeio/lattice/internal/relay"
	"net"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"golang.org/x/sys/unix"

	"github.com/alatticeio/lattice/apple/engine/split"
	latticeagent "github.com/alatticeio/lattice/internal/agent"
	agentconfig "github.com/alatticeio/lattice/internal/agent/config"
	"github.com/alatticeio/lattice/internal/agent/infra"
	agentlog "github.com/alatticeio/lattice/internal/agent/log"
	"github.com/alatticeio/lattice/internal/overlay6"
	"github.com/alatticeio/lattice/internal/dataplane/transport"

	// Required at build time by gomobile bind (bind glue lives here).
	_ "golang.org/x/mobile/bind"

	wgtypes "golang.zx2c4.com/wireguard/wgctrl/wgtypes"
)

// DefaultMTU is the tunnel MTU used when the config omits one. 1280 keeps
// WireGuard's overhead inside the smallest link MTU (Apple NE default).
const DefaultMTU = 1280

// maxNELogBytes is the size past which lattice-ne.log is truncated at start.
const maxNELogBytes = 5 << 20

// Engine events reported to the Swift side via EngineDelegate.OnEvent.
const (
	EventConnecting = "connecting"
	// EventAwaitingApproval means registration succeeded but the workspace holds
	// the device for administrator approval (ADR-0003). The engine keeps waiting
	// and continues on its own once the device is approved.
	EventAwaitingApproval = "awaiting-approval"
	EventConnected        = "connected"
	EventDisconnected     = "disconnected"
	eventErrorPrefix      = "error: "
)

// EngineDelegate is implemented on the Swift side; gomobile generates the
// corresponding protocol for NEPacketTunnelProvider to conform to.
type EngineDelegate interface {
	// Egress goes over the socketpair fd (tunFD): no per-packet bridge calls.

	// OnEvent reports engine state transitions ("connecting", "connected",
	// "disconnected", or "error: <message>").
	OnEvent(event string)
	// OnTunnelUp reports this node's assigned overlay IP once registration
	// completes. The Swift side then applies NEPacketTunnelNetworkSettings.
	OnTunnelUp(overlayIP string)
	// OnPeerStates reports per-peer connection metrics as a JSON object
	// mapping peer name to {"state","rx","tx","handshakeAgo","rtt"} —
	// state is the lifecycle ("ice-ready" = direct, "relay-ready" =
	// relayed), rx/tx are WireGuard byte counters, handshakeAgo the seconds
	// since the last handshake (absent = never) and rtt the latest
	// direct-path echo RTT in ms (absent = unmeasured). Emitted whenever
	// the snapshot changes while the tunnel is up.
	OnPeerStates(statesJSON string)
	// OnRoutesChanged reports the routes this node should install, as JSON.
	// Without excluded routes it is a bare array of CIDRs to route into the
	// tunnel beyond the base overlay /24 — e.g. ["192.168.1.0/24"], or
	// ["0.0.0.0/0"] for an Exit Node. With "China direct" on and an exit node
	// selected it is {"included":[...],"excluded":[...]}, where excluded lists
	// CIDRs that must bypass the tunnel. Emitted once when the tunnel comes up
	// and again whenever the set changes (a route was selected/deselected, a
	// selected provider changed what it advertises, or the split switch flipped).
	OnRoutesChanged(routesJSON string)
}

type engineConfig struct {
	ServerURL string `json:"serverURL"`
	Token     string `json:"token"`
	Name      string `json:"name"`
	MTU       int    `json:"mtu"`

	// DisableUpgrade stops the periodic relay→direct probe restart (ADR-0007
	// break-before-make); set while the direct path is unusable on this device.
	DisableUpgrade bool `json:"disableUpgrade"`
	// TunFD is the Swift-side socketpair end handed to the engine for
	// decrypted-packet egress (4-byte LE framed; wireguard-apple pattern).
	// 0 = no egress fd (tests).
	TunFD int `json:"tunFD"`
	// BindInterface pins the engine's own WG/ICE UDP and relay TCP sockets to
	// this physical interface (macOS NE self-capture workaround). Empty = no
	// binding.
	BindInterface string `json:"bindInterface"`
	// SplitRouting starts the tunnel with "China direct" on: while an exit node
	// is selected, CN IP blocks bypass the tunnel. It can be flipped at runtime
	// with SetSplitRouting.
	SplitRouting bool `json:"splitRouting"`
}

// Engine is the long-running mesh engine. Create one per tunnel session via
// NewEngine, call Start once, feed system packets with SendPacket, and Stop
// when the tunnel tears down.
type Engine struct {
	cfg      engineConfig
	delegate EngineDelegate
	tun      *packetTUN
	privKey  wgtypes.Key

	mu                 sync.Mutex
	node               *latticeagent.Node // set once the node exists; read by Peers
	running            bool
	cancel             context.CancelFunc
	done               chan struct{}
	stopOnce           sync.Once
	pendingUpstreamDNS []string // applied to the TUN on creation (see SetUpstreamDNS)
	batchStats         struct{ calls, packets int }
	splitRouting       bool          // guarded by mu
	routesKick         chan struct{} // wakes pollRoutes to re-emit right away (buffered 1)

	// Exit fail-open gate (issue #63): while the selected exit provider's
	// data path is dead, currentRoutes drops 0.0.0.0/0 from the payload so
	// the NE tears down the 0/1+128/1 takeover and traffic falls back to
	// direct. Guarded by exitGateMu; pollPeerStates drives the evaluation.
	exitGateMu     sync.Mutex
	exitGate       latticeagent.ExitPathGate
	exitGateClosed bool
	exitPeerAppID  string
}

// NewEngine validates the config and returns an engine bound to delegate.
// configJSON: {"serverURL":"http://host:8080","token":"lt-...","name":"my-mac","mtu":1280}
func NewEngine(configJSON string, delegate EngineDelegate) (*Engine, error) {
	var cfg engineConfig
	if err := json.Unmarshal([]byte(configJSON), &cfg); err != nil {
		return nil, fmt.Errorf("parse config: %w", err)
	}
	if cfg.ServerURL == "" {
		return nil, errors.New("config: serverURL is required")
	}
	if cfg.Token == "" {
		return nil, errors.New("config: token is required")
	}
	if cfg.Name == "" {
		cfg.Name = "lattice-ne"
	}
	if cfg.MTU <= 0 {
		cfg.MTU = DefaultMTU
	}
	return &Engine{
		cfg:          cfg,
		delegate:     delegate,
		splitRouting: cfg.SplitRouting,
		routesKick:   make(chan struct{}, 1),
	}, nil
}

// Start launches the engine in the background and returns immediately.
// Registration and data-plane bring-up happen asynchronously; progress is
// reported through the delegate.
func (e *Engine) Start() error {
	e.mu.Lock()
	if e.running {
		e.mu.Unlock()
		return errors.New("engine already running")
	}
	ctx, cancel := context.WithCancel(context.Background())
	e.cancel = cancel
	e.done = make(chan struct{})
	e.running = true
	e.mu.Unlock()

	go func() {
		defer close(e.done)
		defer e.emit(EventDisconnected)
		e.run(ctx)
	}()
	return nil
}

// SendPacketBatch injects a burst of captured packets in ONE bridge
// crossing: blob is a sequence of 4-byte little-endian length-prefixed IPv4
// packets (Swift readPackets already batches; mirror that on the Go side).
func (e *Engine) SendPacketBatch(blob []byte) (err error) {
	defer func() {
		if r := recover(); r != nil {
			err = fmt.Errorf("sendPacketBatch panicked: %v", r)
		}
	}()
	packets := 0
	off := 0
	for off+4 <= len(blob) {
		n := int(binary.LittleEndian.Uint32(blob[off : off+4]))
		off += 4
		if n <= 0 || off+n > len(blob) {
			agentlog.GetLogger("lattice-ne").Warn("sendPacketBatch: bad frame", "n", n, "off", off, "blob", len(blob))
			break
		}
		if err := e.SendPacket(blob[off : off+n]); err != nil {
			return err
		}
		packets++
		off += n
	}
	e.mu.Lock()
	e.batchStats.packets += packets
	e.batchStats.calls++
	total, calls := e.batchStats.packets, e.batchStats.calls
	e.mu.Unlock()
	if calls%50 == 1 {
		agentlog.GetLogger("lattice-ne").Info("sendPacketBatch", "calls", calls, "packets", total)
	}
	return nil
}

// SendPacket injects one packet from the NE flow into the tunnel.
// Packets are dropped (counted) if the queue is full.
func (e *Engine) SendPacket(packet []byte) error {
	t := e.getTUN()
	if t == nil {
		return errors.New("engine not started")
	}
	return t.WriteInbound(packet)
}

// Stop tears the engine down and blocks until the run loop exits.
func (e *Engine) Stop() error {
	e.stopOnce.Do(func() {
		e.mu.Lock()
		cancel := e.cancel
		e.mu.Unlock()
		if cancel != nil {
			cancel()
		}
	})
	if e.done != nil {
		select {
		case <-e.done:
		case <-time.After(10 * time.Second):
		}
	}
	e.mu.Lock()
	e.running = false
	e.mu.Unlock()
	return nil
}

func (e *Engine) getTUN() *packetTUN {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.tun
}

func (e *Engine) setTUN(t *packetTUN) {
	e.mu.Lock()
	e.tun = t
	pending := e.pendingUpstreamDNS
	e.mu.Unlock()
	if t != nil && len(pending) > 0 {
		t.SetUpstreamDNS(pending)
	}
}

// SetUpstreamDNS pins the resolvers used for non-lattice queries (exit-node
// DNS takeover). Call before Start: once the tunnel's DNS settings are applied
// the system resolver list points back at the tunnel's own 10.96.0.1, and the
// /etc/resolv.conf fallback would self-loop. Safe to call after Start too —
// it retargets the running TUN. servers is comma-separated (gomobile binds
// no []string); empty input is ignored, keeping the current resolvers.
func (e *Engine) SetUpstreamDNS(servers string) {
	if servers == "" {
		return
	}
	list := strings.Split(servers, ",")
	e.mu.Lock()
	e.pendingUpstreamDNS = list
	t := e.tun
	e.mu.Unlock()
	if t != nil {
		t.SetUpstreamDNS(list)
	}
}

// SetSplitRouting turns "China direct" on or off while the tunnel runs. A real
// change re-emits the route snapshot immediately (OnRoutesChanged); repeating
// the current value is a no-op, so the Swift side never re-applies network
// settings for nothing. It does not reconnect the tunnel.
func (e *Engine) SetSplitRouting(enabled bool) {
	e.mu.Lock()
	changed := e.splitRouting != enabled
	e.splitRouting = enabled
	e.mu.Unlock()
	if !changed {
		return
	}
	e.kickRoutes()
}

// kickRoutes wakes pollRoutes to re-emit the route snapshot right away instead
// of at its next tick. Never blocks; a kick that is already pending covers this one.
func (e *Engine) kickRoutes() {
	select {
	case e.routesKick <- struct{}{}:
	default:
	}
}

func (e *Engine) splitEnabled() bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.splitRouting
}

// currentRoutes builds the payload for the node's present route set and the
// current split switch, and puts the packet path into the matching IPv6 mode.
//
// The mode and the payload come from the same evaluation so the OS-side routes
// (installed from the payload) and the engine's handling never disagree for more
// than one emission. overlay6 is only put in the payload when the Swift side
// should install IPv6 settings, i.e. an exit node is selected and the control
// plane has IPv6 on.
func (e *Engine) currentRoutes(node *latticeagent.Node) (string, error) {
	pm := node.GetPeerManager()
	included := computeExtraRoutes(pm.GetAll())

	// Fail-open (issue #63): while the exit provider's data path is dead,
	// keep 0.0.0.0/0 out of the payload — the NE then tears down the
	// 0/1+128/1 takeover and traffic falls back to the direct path.
	e.setExitPeer(ExitPeerAppID(pm.GetAll()))
	if e.exitRouteBlocked() {
		included = WithoutExitRoute(included)
	}

	var v6 netip.Addr
	if lp := pm.GetPeer(infra.NormalizeAppID(e.cfg.Name)); lp != nil {
		v6, _ = overlay6.HostFromAllowedIPs(lp.AllowedIPs)
	}
	mode := v6ModeFor(included, v6.IsValid())
	if t := e.getTUN(); t != nil {
		t.SetIPv6(mode)
	}
	overlay6Addr := ""
	if mode != v6Off {
		overlay6Addr = v6.String()
	}
	return routesSnapshot(included, e.splitEnabled(), split.DefaultCNSet(), maxStaticExcludes, overlay6Addr)
}

// run is the blocking engine loop: enroll, bring up the node, pump packets,
// and stay converged until the context is cancelled.
func (e *Engine) run(ctx context.Context) {
	e.emit(EventConnecting)

	// Per-instance config copy so NE sessions don't mutate global agentconfig.Conf.
	nodeFlags := *agentconfig.Conf
	nodeFlags.AppId = infra.NormalizeAppID(e.cfg.Name)
	nodeFlags.ServerUrl = e.cfg.ServerURL
	nodeFlags.WgPort = 0 // random UDP port inside the NE process

	// Register via NATS: enrollment token + public key → identity (JWT) and
	// overlay address. Re-registers are idempotent per name, so reconnects
	// keep the same overlay IP — but only if the key itself is stable too:
	// the server rejects a re-registration under the same name with a
	// different key ("public key mismatch ... requires re-enrollment").
	// Every engine start used to call GeneratePrivateKey() fresh, so any NE
	// process restart (crash, OS jetsam, a transient error tearing the
	// extension down) rotated identity and locked itself out. Persisting
	// the key to disk keeps it stable across restarts.
	privKey, err := loadOrCreatePrivateKey()
	if err != nil {
		e.emitError(fmt.Errorf("generate key: %w", err))
		return
	}
	e.mu.Lock()
	e.privKey = privKey
	e.mu.Unlock()
	peer, err := latticeagent.RegisterSandboxViaNATSNotify(ctx, e.cfg.ServerURL, e.cfg.Token, e.cfg.Name, privKey,
		func() { e.emit(EventAwaitingApproval) })
	if err != nil {
		e.emitError(fmt.Errorf("enroll: %w", err))
		return
	}
	if peer.Address == nil || *peer.Address == "" {
		e.emitError(errors.New("enroll: server assigned no overlay address"))
		return
	}
	localIP := *peer.Address
	if peer.RelayURL != "" {
		nodeFlags.EnableRelay = true
		// Respect an explicit override (env) — the advertised URL may not be
		// reachable from this network while an operator-provided one is.
		if nodeFlags.RelayURL == "" {
			nodeFlags.RelayURL = peer.RelayURL
		}
	}

	t := newPacketTUN("lattice", e.cfg.MTU, e.cfg.TunFD)
	// Cast 命令双传输共用同一接收回调（§十三）：主路 = 引擎内截获 overlay
	// 保留端口（packetTUN.interceptCast），兜底 = NATS 订阅（NodeConfig）。
	// 去重由上层按命令 id 做（两路可能同时送达同一条命令）。
	castSink := func(payload []byte) { e.emit("cast: " + string(payload)) }
	t.SetCastCommandHandler(castSink)
	t.SetLocalIP(net.ParseIP(localIP))
	e.setTUN(t)

	// Diagnostic: dup2 fds 1+2 into a sandbox-writable file — slog captures
	// os.Stdout at init and wireguard-go holds the original stderr fd, so
	// reassigning the os.Stderr variable alone captures nothing.
	// The sandboxed appex cannot write the shared TMPDIR or the real home —
	// its writable home is CFFIXED_USER_HOME (the container Data directory on
	// the macOS sandbox).
	home := os.Getenv("CFFIXED_USER_HOME")
	if home == "" {
		home, _ = os.UserHomeDir()
	}
	if home != "" {
		cacheDir := filepath.Join(home, "Library", "Caches")
		_ = os.MkdirAll(cacheDir, 0755)
		logPath := filepath.Join(cacheDir, "lattice-ne.log")
		// Append across restarts so a crash's log survives, but start over once
		// the file is large: at debug level it reached 190 MB, which made the
		// log impossible to pull off a device and ate the extension's storage.
		flags := os.O_CREATE | os.O_WRONLY | os.O_APPEND
		if st, serr := os.Stat(logPath); serr == nil && st.Size() > maxNELogBytes {
			flags = os.O_CREATE | os.O_WRONLY | os.O_TRUNC
		}
		if f, ferr := os.OpenFile(logPath, flags, 0644); ferr == nil {
			_ = unix.Dup2(int(f.Fd()), 1)
			_ = unix.Dup2(int(f.Fd()), 2)
		}
	}
	agentlog.SetLevel("debug")

	if e.cfg.DisableUpgrade {
		transport.UpgradeDisabled = true
	}
	if e.cfg.BindInterface != "" {
		infra.BindInterfaceName = e.cfg.BindInterface
		relay.BindInterfaceName = e.cfg.BindInterface
	}

	node, err := latticeagent.NewNode(ctx, &latticeagent.NodeConfig{
		Logger:             agentlog.GetLogger("lattice-ne"),
		Port:               0,
		ShowLog:            true,
		Flags:              &nodeFlags,
		CustomTUN:          t,
		CustomName:         "lattice",
		CastCommandHandler: castSink,
		CurrentPeer:        peer,
		ProvisionerFactory: newNEProvisionerFactory(localIP, "lattice"),
	})
	if err != nil {
		e.emitError(fmt.Errorf("create node: %w", err))
		return
	}

	e.mu.Lock()
	e.node = node
	e.mu.Unlock()
	defer func() {
		e.mu.Lock()
		e.node = nil
		e.mu.Unlock()
	}()

	// LatticeDNS: the built-in *.lattice responder resolves from the live
	// peer table; without this the interceptor stays dormant.
	t.SetPeerSource(node.GetPeerManager().GetAll)

	node.GetNetworkMap = func() (*infra.Message, error) {
		return node.GetNetMap(peer.Token)
	}
	// Route selections (exit node, subnet routers) arrive as a netmap change. Emit
	// the new route snapshot as soon as one is applied: waiting for pollRoutes's
	// 15 s tick made an exit switch take up to 15 s to reach the system routes.
	node.SetOnNetmapApplied(e.kickRoutes)

	if err := node.Start(ctx); err != nil {
		e.emitError(fmt.Errorf("start node: %w", err))
		return
	}

	go node.StartHeartbeat(ctx)
	go e.periodicRefresh(ctx, node)
	go e.pollPeerStates(ctx, node)
	go e.pollRoutes(ctx, node)

	if blob, err := e.currentRoutes(node); err == nil {
		e.emitRoutesChanged(blob)
	}
	// Queue-depth telemetry: makes silent starvation (NE flow stalls, inbound
	// drops under relay congestion) visible in lattice-ne.log.
	go func() {
		ticker := time.NewTicker(15 * time.Second)
		defer ticker.Stop()
		log := agentlog.GetLogger("lattice-ne")
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				e.mu.Lock()
				tun := e.tun
				e.mu.Unlock()
				if tun == nil {
					continue
				}
				sent, dropped6 := tun.IPv6Stats()
				ms := readMemStats()
				log.Info("tun stats", "inbound", len(tun.inbound), "dropped", tun.Dropped(),
					"icmp6Sent", sent, "icmp6Dropped", dropped6,
					"heapAlloc", ms.HeapAlloc>>10, "heapInuse", ms.HeapInuse>>10,
					"stackInuse", ms.StackInuse>>10, "sys", ms.Sys>>10,
					"numGC", ms.NumGC, "goroutines", ms.Goroutines)
			}
		}
	}()

	e.emit(EventConnected)
	e.emitTunnelUp(localIP)

	<-ctx.Done()

	_ = node.Stop()
	_ = t.Close()
	e.setTUN(nil)
}

func (e *Engine) periodicRefresh(ctx context.Context, node *latticeagent.Node) {
	ticker := time.NewTicker(15 * time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			_ = node.RefreshConfig(ctx)
		}
	}
}

// pollPeerStates watches each peer's merged connection metrics (lifecycle
// state, WireGuard counters, direct-path RTT) and pushes the snapshot to
// Swift whenever it changes. The handshake age is bucketed to 10 s so an
// idle mesh produces identical snapshots and emits nothing.
func (e *Engine) pollPeerStates(ctx context.Context, node *latticeagent.Node) {
	ticker := time.NewTicker(2 * time.Second)
	defer ticker.Stop()
	var last string
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			merged := node.PeerStatsSnapshot()
			if len(merged) == 0 {
				continue
			}
			e.reconcileExitGate(merged)
			out := make(map[string]peerStatJSON, len(merged))
			for appID, s := range merged {
				hs := s.HandshakeAgo
				if hs < 0 {
					hs = 0
				}
				if hs > 0 {
					hs = hs / 10 * 10
				}
				out[appID] = peerStatJSON{
					State: s.State, Rx: s.RxBytes, Tx: s.TxBytes,
					HandshakeAgo: hs, RttMs: s.RttMs,
				}
			}
			blob, err := json.Marshal(out)
			if err != nil {
				continue
			}
			if string(blob) == last {
				continue
			}
			last = string(blob)
			if e.delegate != nil {
				e.delegate.OnPeerStates(last)
			}
		}
	}
}

// peerStatJSON is one peer's merged metrics as pushed to Swift. omitempty
// keeps never-handshaked / unmeasured fields out of the payload.
type peerStatJSON struct {
	State        string `json:"state,omitempty"`
	Rx           uint64 `json:"rx,omitempty"`
	Tx           uint64 `json:"tx,omitempty"`
	HandshakeAgo int64  `json:"handshakeAgo,omitempty"`
	RttMs        int64  `json:"rtt,omitempty"`
}

func (e *Engine) setExitPeer(appID string) {
	e.exitGateMu.Lock()
	e.exitPeerAppID = appID
	e.exitGateMu.Unlock()
}

func (e *Engine) exitRouteBlocked() bool {
	e.exitGateMu.Lock()
	defer e.exitGateMu.Unlock()
	return e.exitGateClosed
}

// reconcileExitGate feeds the exit provider's stats into the fail-open gate
// (issue #63) and kicks the routes loop when the gate flips: closed → the
// payload drops 0.0.0.0/0 (NE tears down the takeover); open → it goes back.
func (e *Engine) reconcileExitGate(merged map[string]latticeagent.PeerStat) {
	e.exitGateMu.Lock()
	defer e.exitGateMu.Unlock()
	if e.exitPeerAppID == "" {
		return
	}
	was := e.exitGateClosed
	e.exitGateClosed = e.exitGate.Evaluate(merged[e.exitPeerAppID], time.Now())
	if e.exitGateClosed != was {
		e.kickRoutes()
	}
}

// pollRoutes watches the peer manager's AllowedIPs and pushes the extra-
// routes snapshot to Swift whenever it changes (a route selection changed,
// or RefreshConfig picked up a provider updating/clearing what it offers).
func (e *Engine) pollRoutes(ctx context.Context, node *latticeagent.Node) {
	ticker := time.NewTicker(15 * time.Second)
	defer ticker.Stop()
	var last string
	emit := func() {
		blob, err := e.currentRoutes(node)
		if err != nil || blob == last {
			return
		}
		last = blob
		e.emitRoutesChanged(blob)
	}
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			emit()
		case <-e.routesKick:
			emit()
		}
	}
}

func (e *Engine) emit(event string) {
	if e.delegate != nil {
		e.delegate.OnEvent(event)
	}
}

func (e *Engine) emitError(err error) {
	if e.delegate != nil {
		e.delegate.OnEvent(eventErrorPrefix + err.Error())
	}
}

func (e *Engine) emitTunnelUp(ip string) {
	if e.delegate != nil {
		e.delegate.OnTunnelUp(ip)
	}
}

func (e *Engine) emitRoutesChanged(routesJSON string) {
	if e.delegate != nil {
		e.delegate.OnRoutesChanged(routesJSON)
	}
}

// wgIdentityDir resolves the extension's writable, non-purgeable storage
// directory for the persisted WireGuard identity — CFFIXED_USER_HOME is the
// sandboxed container's Data directory on Apple platforms (falls back to
// the process home dir when unset, e.g. under `go test`). Empty return
// means persistence is unavailable; callers fall back to an ephemeral key.
func wgIdentityDir() string {
	home := os.Getenv("CFFIXED_USER_HOME")
	if home == "" {
		home, _ = os.UserHomeDir()
	}
	if home == "" {
		return ""
	}
	return filepath.Join(home, "Library", "Application Support", "Lattice")
}

// PublicKey returns this engine's current WireGuard public key as a base64
// string, or "" if the engine hasn't loaded/generated its identity yet
// (before run() reaches the key-loading step, or Start was never called).
func (e *Engine) PublicKey() string {
	e.mu.Lock()
	defer e.mu.Unlock()
	var zero wgtypes.Key
	if e.privKey == zero {
		return ""
	}
	return e.privKey.PublicKey().String()
}

// PublishCastCommand publishes a cast command payload to the peer with the
// given workspace AppID over the engine's NATS session — the fallback cast
// transport (§十三): the app reaches it through the provider message channel
// when the overlay path to the target is down. The payload is delivered to
// the target's cast subscription verbatim.
func (e *Engine) PublishCastCommand(appID string, payload string) error {
	e.mu.Lock()
	node := e.node
	e.mu.Unlock()
	if node == nil {
		return errors.New("cast publish: engine not running")
	}
	return node.PublishCastCommandToPeer(appID, []byte(payload))
}

// Peers returns the remote nodes this device knows about as a JSON array:
// [{"appId","name","address","platform","state","online"}]. It comes from the
// tunnel's own network map, so the app can list devices without a management
// login. "[]" until the node exists.
func (e *Engine) Peers() string {
	e.mu.Lock()
	node := e.node
	e.mu.Unlock()
	if node == nil {
		return "[]"
	}
	return peerListJSON(node.GetPeerManager().GetAll(), node.ConnectionStates(), infra.NormalizeAppID(e.cfg.Name))
}

// ResetIdentity deletes the persisted WireGuard identity file, if any, so
// the next engine Start generates and persists a brand-new one. It is a
// package-level function, not an Engine method, because it must be
// callable before any Engine exists — the Swift side calls this ahead of
// constructing a fresh Engine for a user-initiated identity reset (see
// PacketTunnelProvider.startTunnel's resetIdentity flag handling).
func ResetIdentity() error {
	dir := wgIdentityDir()
	if dir == "" {
		return nil
	}
	path := filepath.Join(dir, "wg-identity.key")
	if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
		return err
	}
	return nil
}

// loadOrCreatePrivateKey returns this device's stable WireGuard identity,
// generating and persisting one on first run. The server keys peer identity
// on (name, public key) and rejects a same-name registration under a
// different key, so a fresh key every engine start (Network Extension
// restarts are frequent and often outside app control) permanently locks
// the device out until the stale server-side record is cleared.
func loadOrCreatePrivateKey() (wgtypes.Key, error) {
	dir := wgIdentityDir()
	path := ""
	if dir != "" {
		path = filepath.Join(dir, "wg-identity.key")
		if data, err := os.ReadFile(path); err == nil {
			if key, err := wgtypes.ParseKey(strings.TrimSpace(string(data))); err == nil {
				return key, nil
			}
		}
	}
	key, err := wgtypes.GeneratePrivateKey()
	if err != nil {
		return wgtypes.Key{}, err
	}
	if dir != "" {
		if err := os.MkdirAll(dir, 0700); err == nil {
			_ = os.WriteFile(path, []byte(key.String()), 0600)
		}
	}
	return key, nil
}
