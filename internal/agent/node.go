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

// Package agent implements the Lattice data-plane node.
// It wraps a WireGuard device and handles peer discovery, NAT traversal,
// and network provisioning on behalf of the local host.
package agent

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"time"

	"github.com/alatticeio/lattice/internal/agent/config"
	"github.com/alatticeio/lattice/internal/agent/infra"
	"github.com/alatticeio/lattice/internal/agent/log"
	"github.com/alatticeio/lattice/internal/agent/netstate"
	"github.com/alatticeio/lattice/internal/agent/provision"
	"github.com/alatticeio/lattice/internal/agent/wireguard"
	"github.com/alatticeio/lattice/internal/daemon"
	"github.com/alatticeio/lattice/internal/dataplane/transport"
	"github.com/alatticeio/lattice/internal/relay"
	ctrclient "github.com/alatticeio/lattice/internal/server/client"
	"github.com/alatticeio/lattice/internal/server/nats"
	wssignal "github.com/alatticeio/lattice/internal/signal/ws"
	"net"
	"net/http"
	"strings"

	"github.com/alatticeio/lattice/pkg/utils"

	wg "golang.zx2c4.com/wireguard/device"
	"golang.zx2c4.com/wireguard/tun"
	"golang.zx2c4.com/wireguard/wgctrl/wgtypes"
)

var (
	_ infra.NodeInterface = (*Node)(nil)
)

// dialSignalService connects to the configured signaling endpoint, selecting
// WebSocket (/ws/signal) for ws:// or wss:// URLs and NATS otherwise.
func dialSignalService(ctx context.Context, name, role, sigURL, token string) (infra.SignalService, error) {
	if strings.HasPrefix(sigURL, "ws://") || strings.HasPrefix(sigURL, "wss://") {
		return wssignal.NewClient(ctx, sigURL, token)
	}
	return nats.NewNatsService(ctx, name, role, sigURL)
}

// discoverNATSURLOnly is a convenience wrapper that returns only the signaling URL.
// Used by sandbox_register.go which does not need the STUN address.
//
// An explicit override (LATTICE_SIGNALING_URL / config signaling-url) wins
// over server discovery: the advertised URL may not be reachable from every
// network the agent sits on (e.g. containers reaching a control plane on the
// host via host.docker.internal, while the host itself uses loopback).
func discoverNATSURLOnly(ctx context.Context, serverURL string) (string, error) {
	// Only an explicit override skips discovery. The runtime-discovered URL
	// (runtimeNATSURL) must NOT: it may be stale (e.g. the server was fixed
	// or moved since the last start), and a cached loopback URL famously
	// made remote devices reconnect to themselves forever.
	if override := config.Conf.SignalingURL; override != "" {
		return override, nil
	}
	d, err := discoverWithRetry(ctx, serverURL)
	if err != nil {
		return "", err
	}
	return d.NatsURL, nil
}

// errDiscoveryEmpty means the server answered but advertised no signaling URL.
var errDiscoveryEmpty = errors.New("discovery endpoint returned empty signaling url")

// discoveryResult holds the URLs returned by the server's /api/v1/discovery endpoint.
type discoveryResult struct {
	NatsURL      string // preferred signaling URL (ws_signal_url when advertised, else nats_url)
	WSRelayURL   string // optional 443-friendly /ws/relay fallback URL
	StunURL      string // empty when server does not advertise a STUN address
	EnforcerMode string // server global default for enforcer mode
}

// discover fetches signaling and STUN URLs from the server's discovery endpoint.
// Prefers ws_signal_url (443-friendly /ws/signal) when advertised, falling back
// to nats_url for older servers.
func discover(ctx context.Context, serverURL string) (discoveryResult, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, serverURL+"/api/v1/discovery", nil)
	if err != nil {
		return discoveryResult{}, fmt.Errorf("building discovery request: %w", err)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return discoveryResult{}, fmt.Errorf("discovery request to %s failed: %w — is --server-url correct?", serverURL, err)
	}
	defer resp.Body.Close()

	var envelope struct {
		Data struct {
			NatsURL      string `json:"nats_url"`
			WSSignalURL  string `json:"ws_signal_url"`
			WSRelayURL   string `json:"ws_relay_url"`
			StunURL      string `json:"stun_url"`
			EnforcerMode string `json:"enforcer_mode"`
		} `json:"data"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&envelope); err != nil {
		return discoveryResult{}, fmt.Errorf("decoding discovery response: %w", err)
	}
	sigURL := envelope.Data.WSSignalURL
	if sigURL == "" {
		sigURL = envelope.Data.NatsURL
	}
	if sigURL == "" {
		return discoveryResult{}, errDiscoveryEmpty
	}
	return discoveryResult{
		NatsURL:      sigURL,
		WSRelayURL:   envelope.Data.WSRelayURL,
		StunURL:      envelope.Data.StunURL,
		EnforcerMode: envelope.Data.EnforcerMode,
	}, nil
}

// Node is the Lattice data-plane node. It owns the WireGuard device and
// coordinates peer discovery, ICE/Relay hole-punching, and OS network
// provisioning (routes, iptables rules, WireGuard peer config).
type Node struct {
	logger      *log.Logger
	Name        string
	iface       *wg.Device
	bind        *infra.DefaultBind
	provisioner provision.Provisioner
	natsService infra.SignalService

	// NetmapPollInterval drives the pull-based convergence loop; <=0 disables it.
	NetmapPollInterval time.Duration

	appliedVersionMu sync.RWMutex
	appliedVersion   string // last successfully applied netmap ConfigVersion
	onNetmapApplied  func() // see SetOnNetmapApplied; guarded by appliedVersionMu
	startedAt        time.Time

	// GetNetworkMap is set externally after NewAgent returns and before Start
	// is called. It fetches the current network topology from the control plane.
	GetNetworkMap func() (*infra.Message, error)
	ctrClient     *ctrclient.Client
	probeFactory  *transport.ProbeFactory

	// ipv6Prober decides whether this node, when it is an exit node, has a
	// usable IPv6 egress. Set once by StartIPv6Probe, read by the heartbeat.
	ipv6Prober atomic.Pointer[provision.IPv6Prober]

	manager struct {
		keyManager  infra.KeyManager
		peerManager *infra.PeerManager
	}

	current     *infra.Peer
	relayClient infra.RelayChannel

	// devicePrivateKey is the resolved WireGuard private key for this node,
	// captured on every resolution path in NewNode (sandbox parse, local
	// device key, legacy server key). Start() configures the device from it;
	// the in-memory current peer record must stay key-free because peers in
	// the PeerManager are serialized into signaling payloads sent to remote
	// peers (SYN/ACK PeerInfo, OFFER Current).
	devicePrivateKey wgtypes.Key

	token          string
	callback       func(message *infra.Message) error // nolint
	messageHandler Handler

	// castCommandHandler is the NodeConfig.CastCommandHandler callback; nil
	// means the embedder has no player and the cast subject is not subscribed.
	castCommandHandler func(payload []byte)

	DeviceManager *wireguard.DeviceManager

	// filteringMux{,6} are the sole readers of the shared UDP4/UDP6 sockets.
	// They must be closed in Stop() before iface.Close() so that passThroughCh
	// is closed and the WireGuard "receive incoming v4/v6" goroutines can exit.
	filteringMux  *infra.FilteringUDPMux
	filteringMux6 *infra.FilteringUDPMux
}

// NodeConfig holds the startup parameters for NewNode.
type NodeConfig struct {
	Logger        *log.Logger
	Port          int
	InterfaceName string
	ForceRelay    bool
	ShowLog       bool
	Token         string
	Flags         *config.Config

	// CustomTUN, if non-nil, is used as the WireGuard TUN device instead of
	// creating a kernel TUN device. CustomName must also be set. Used by the
	// agent sandbox, which runs WireGuard over gVisor instead of a kernel TUN.
	CustomTUN  tun.Device
	CustomName string

	// ProvisionerFactory, if non-nil, is called after the WireGuard device is
	// created to build the Provisioner. When nil, the default kernel provisioner
	// (iptables or eBPF) is used. The gVisor sandbox supplies a factory that
	// delegates WG peer ops to wireguard-go IpcSet and is a no-op for routes.
	ProvisionerFactory func(dev *wg.Device) provision.Provisioner

	// CurrentPeer, if non-nil, is used as this node's identity and skips the
	// NATS registration call. The caller must populate PrivateKey, AppID, and
	// Address. Used by the agent sandbox, which pre-registers via HTTP and
	// obtains peer info from the control plane before NewNode is called.
	CurrentPeer *infra.Peer

	// CastCommandHandler, if non-nil, subscribes this node to
	// lattice.cast.<peerid>.cmd and invokes it with each raw payload (the
	// cast signaling transport binding: commands ride the outbound NATS
	// session so a renderer needs no inbound listener). The Apple engine
	// wires this to its delegate; agents without a player leave it nil.
	CastCommandHandler func(payload []byte)
}

// NewNode constructs and wires a fully operational Node instance.
//
// Initialization is split into three strictly ordered phases:
//
// Phase 1 — Network foundation (no business dependencies)
//
//	TUN device → UDP sockets → FilteringUDPMux (v4/v6) → NATS signal service
//
// Phase 2 — Identity and signaling (depends on phase 1)
//
//	Register with control plane → derive PrivateKey → build KeyManager/PeerIdentity
//	→ create ProbeFactory (Provisioner is nil at this point, wired in phase 3)
//	→ subscribe NATS topic → wire ControlClient → optional Relay relay client
//
// Phase 3 — WireGuard data plane (depends on phase 2)
//
//	DefaultBind → WireGuard Device → Provisioner → MessageHandler
//	→ wire ProbeFactory with the now-available Provisioner and MessageHandler
//
// ProbeFactory and ControlClient use two-phase initialization: New() creates
// them with partial dependencies, and Configure() injects the remaining ones
// once they are available in phase 3. This breaks the otherwise circular
// dependency: ProbeFactory ↔ Provisioner ↔ WireGuard Device.
func NewNode(ctx context.Context, cfg *NodeConfig) (*Node, error) {
	var (
		iface      tun.Device
		err        error
		node       *Node
		v4conn     *net.UDPConn
		v6conn     *net.UDPConn
		relayChan  infra.RelayChannel
		privateKey wgtypes.Key
	)

	flags := cfg.Flags
	if flags == nil {
		flags = config.Conf
	}

	// ── Phase 1: Network foundation ──────────────────────────────────────────

	node = new(Node)
	node.startedAt = time.Now()
	node.manager.peerManager = infra.NewPeerManager()
	node.logger = cfg.Logger
	// TurnManager removed — using external coturn for STUN

	// TUN device: the OS virtual NIC that serves as WireGuard's L3 ingress/egress.
	// The sandbox supplies a gVisor TUNAdapter instead of creating a kernel TUN.
	if cfg.CustomTUN != nil {
		iface = cfg.CustomTUN
		node.Name = cfg.CustomName
	} else {
		node.Name, iface, err = infra.CreateTUN(infra.DefaultMTU, cfg.Logger)
		if err != nil {
			return nil, err
		}
	}

	// UDP sockets: ICE candidate gathering and WireGuard encapsulated packets
	// share the same port (default 51820). FilteringUDPMux is the sole reader
	// of each socket and demultiplexes traffic: STUN → ICE mux, non-STUN → WireGuard.
	if v4conn, _, err = infra.ListenUDP("udp4", uint16(cfg.Port)); err != nil {
		return nil, err
	}

	if v6conn, _, err = infra.ListenUDP("udp6", uint16(cfg.Port)); err != nil {
		return nil, err
	}

	// FilteringUDPMux (v4): sole reader of the shared UDP4 socket. Classifies
	// packets: STUN → ICE mux connWorker; non-STUN → passThroughCh → WireGuard.
	passThroughCh := make(chan infra.PassThroughPacket, 512)
	filteringMux := infra.NewFilteringMux(v4conn, cfg.ShowLog)
	filteringMux.SetPassThrough(passThroughCh)
	filteringMux.Start()
	node.filteringMux = filteringMux

	// FilteringUDPMux (v6): same design for the UDP6 socket so that ICE over IPv6
	// can share v6conn with WireGuard without a connWorker race. Skipped when
	// IPv6 is unavailable (v6conn == nil, e.g. EAFNOSUPPORT).
	var filteringMux6 *infra.FilteringUDPMux
	var passThroughCh6 chan infra.PassThroughPacket
	if v6conn != nil {
		passThroughCh6 = make(chan infra.PassThroughPacket, 512)
		filteringMux6 = infra.NewFilteringMux(v6conn, cfg.ShowLog)
		filteringMux6.SetPassThrough(passThroughCh6)
		filteringMux6.Start()
		node.filteringMux6 = filteringMux6
	}

	// Auto-discover NATS and STUN URLs unless an explicit override exists.
	// Guard on SignalingURL (the operator-provided value), NOT GetSignalingURL()
	// — the runtime-discovered cache must never suppress a fresh discovery on
	// a later engine (re)start within the same process.
	var discoveredWSRelayURL string
	if flags.SignalingURL == "" {
		var d discoveryResult
		d, err = discoverWithRetry(ctx, flags.ServerUrl)
		if err != nil {
			return nil, fmt.Errorf("NATS discovery failed: %w", err)
		}
		flags.SetSignalingURL(d.NatsURL)
		discoveredWSRelayURL = d.WSRelayURL
		log.GetLogger("node").Info("Discovered NATS URL", "url", d.NatsURL)
		if d.StunURL != "" && flags.StunServerURL == "" {
			flags.StunServerURL = d.StunURL
			log.GetLogger("node").Info("Discovered STUN URL", "url", d.StunURL)
		}
		// Apply server global enforcer_mode default if CLI hasn't overridden it.
		if flags.EnforcerMode == "" || flags.EnforcerMode == "auto" {
			if d.EnforcerMode != "" {
				flags.EnforcerMode = d.EnforcerMode
				log.GetLogger("node").Info("Discovered enforcer mode", "mode", d.EnforcerMode)
			}
		}
	}

	// Signal service: exchanges ICE signaling messages (SYN/ACK/Offer/Answer)
	// with the control plane and remote peers. Selects WebSocket (/ws/signal)
	// when signalingURL uses ws:// or wss://, otherwise NATS.
	natsSignalService, err := dialSignalService(ctx, flags.AppId, "client", flags.GetSignalingURL(), cfg.Token)
	if err != nil {
		return nil, err
	}
	node.natsService = natsSignalService
	node.castCommandHandler = cfg.CastCommandHandler

	// ── Phase 2: Identity and signaling ──────────────────────────────────────

	// ControlClient communicates with the management service for registration
	// and network topology retrieval. GetKeyManager and GetProbeFactory are
	// closures on the node pointer; they resolve lazily after their targets
	// are assigned later in phase 2, eliminating the Configure() call.
	node.ctrClient, err = ctrclient.NewClient(&ctrclient.ClientConfig{
		Nats: natsSignalService,
		GetKeyManager: func() infra.KeyManager {
			return node.manager.keyManager
		},
		GetProbeFactory: func() *transport.ProbeFactory {
			return node.probeFactory
		},
	})
	if err != nil {
		return nil, err
	}

	// Register announces this node to the control plane and receives back the
	// allocated IP and Relay relay URL. Since ADR-0003 the WireGuard keypair is
	// generated locally (ensureDeviceKey) and only its public key is sent;
	// any private key the server still returns is ignored.
	// The sandbox skips this call: it pre-registers via HTTP and passes
	// CurrentPeer with identity information already filled in.
	if cfg.CurrentPeer != nil {
		node.current = cfg.CurrentPeer
		// Sandbox path: the pre-registered peer carries its own key.
		privateKey, err = utils.ParseKey(node.current.PrivateKey)
		if err != nil {
			return nil, err
		}
		node.devicePrivateKey = privateKey
	} else {
		pub := ""
		var deviceKey *wgtypes.Key
		if dk, derr := ensureDeviceKey(); derr == nil {
			deviceKey = &dk
			pub = dk.PublicKey().String()
		} else {
			log.GetLogger("node").Warn("device key generation failed; falling back to server-side key", "err", derr)
		}
		node.current, err = node.ctrClient.Register(ctx, cfg.Token, node.Name, pub)
		if err != nil {
			return nil, err
		}
		if deviceKey != nil {
			// ADR-0003: the key is generated here and never leaves the
			// device; ignore anything the server still sends back.
			if node.current.PrivateKey != "" {
				log.GetLogger("node").Warn("server returned a private key; ignoring it (client-side key generation active)")
			}
			privateKey = *deviceKey
			node.devicePrivateKey = privateKey
		} else {
			privateKey, err = utils.ParseKey(node.current.PrivateKey)
			if err != nil {
				return nil, err
			}
			node.devicePrivateKey = privateKey
		}
	}

	// Apply user personal enforcer_mode from registration response.
	// Overrides discovery default.
	if node.current.EnforcerMode != "" {
		flags.EnforcerMode = node.current.EnforcerMode
		log.GetLogger("node").Info("Enforcer mode from user setting", "mode", node.current.EnforcerMode)
	}
	// Ensure non-empty before selector runs.
	if flags.EnforcerMode == "" {
		flags.EnforcerMode = "auto"
	}

	// KeyManager holds the WireGuard private key and exposes it to the Bind
	// layer so it can perform AEAD peer matching during the handshake.
	node.manager.keyManager = infra.NewKeyManager(privateKey)

	// PeerIdentity is this node's unique signaling identity: AppID + PublicKey.
	// isInitiator() compares two PeerIdentities numerically to deterministically
	// elect the controlling peer when two nodes attempt to connect simultaneously.
	localIdentity := infra.NewPeerIdentity(node.current.AppID, privateKey.PublicKey())

	// Register this node in the PeerManager so hole-punching logic can look up
	// local peer info during ICE negotiation.
	node.manager.peerManager.AddPeer(node.current.AppID, node.current)

	enableRelay := flags.EnableRelay || node.current.RelayURL != "" || discoveredWSRelayURL != ""

	// ProbeFactory manages the lifecycle of per-peer connection probes (ICE
	// hole-punching, Relay relay fallback). GetProvisioner and GetOnMessage are
	// closures that capture the node pointer: they resolve lazily at call time
	// so they always see the values assigned in phase 3, without any two-phase
	// Configure() call.
	node.probeFactory = transport.NewProbeFactory(&transport.ProbeFactoryConfig{
		LocalId:       localIdentity,
		Signal:        natsSignalService,
		PeerManager:   node.manager.peerManager,
		FilteringMux:  filteringMux,
		FilteringMux6: filteringMux6,
		ShowLog:       cfg.ShowLog,
		EnableRelay:   enableRelay,
		StunServerURL: flags.StunServerURL,
		GetProvisioner: func() provision.Provisioner {
			return node.provisioner
		},
		GetOnMessage: func() func(context.Context, *infra.Message) error {
			if node.messageHandler == nil {
				return nil
			}
			return node.messageHandler.HandleEvent
		},
		GetRelay: func() infra.RelayChannel {
			return relayChan
		},
		GetPeerStats: func(pubKey string) (transport.PeerStats, error) {
			// In-process IpcGet, not wgctrl: the engine embedded in the iOS
			// network extension is built with NewNode and never opens the UAPI
			// socket file wgctrl needs, so every liveness signal would fail there.
			if node.iface == nil {
				return transport.PeerStats{}, errors.New("wireguard device not ready")
			}
			conf, ipcErr := node.iface.IpcGet()
			if ipcErr != nil {
				return transport.PeerStats{}, ipcErr
			}
			hs, rx, ep, statsErr := wireguard.PeerStatsFromIpc(conf, pubKey)
			return transport.PeerStats{LastHandshake: hs, RxBytes: rx, Endpoint: ep}, statsErr
		},
	})

	// Relay is an optional relay channel used as a fallback when ICE traversal
	// fails (e.g. symmetric NAT on both sides).
	// Relay is initialized before DefaultBind so node.bind receives a valid RelayClient.
	// Relay engages when flagged or when the netmap carries a relay URL —
	// standalone stamps one into every peer so NATed topologies (containers)
	// can fall back to the relay without operator flags.
	if enableRelay {
		if flags.RelayQuicURL != "" {
			relayChan, err = relay.NewQUICClient(ctx, localIdentity.ID(), flags.RelayQuicURL, privateKey, node.probeFactory.Handle)
		} else {
			relayURL := resolveRelayURLWithFallback(flags.RelayURL, node.current.RelayURL, discoveredWSRelayURL, flags.ServerUrl)

			if relayURL != "" {
				// probeFactory.Handle is passed directly: probeFactory already exists
				// at this point so no closure is needed on this side of the circular dep.
				if strings.HasPrefix(relayURL, "ws://") || strings.HasPrefix(relayURL, "wss://") {
					relayChan, err = relay.NewWSClient(ctx, localIdentity.ID(), relayURL, privateKey, node.probeFactory.Handle)
				} else {
					relayChan, err = relay.NewTCPClient(ctx, localIdentity.ID(), relayURL, privateKey, node.probeFactory.Handle)
				}
			}
		}
		if err != nil {
			return nil, err
		}
		node.relayClient = relayChan
		if relayChan != nil {
			flags.EnableRelay = true
		}
	}

	// ── Phase 3: WireGuard data plane ────────────────────────────────────────
	// NOTE: Phase 3 is intentionally ordered BEFORE the NATS Subscribe call below.
	// This ensures node.messageHandler is non-nil before any NATS push can arrive,
	// eliminating the nil-window race where a config push arriving between Subscribe
	// and messageHandler assignment would be silently dropped.
	// Dependency order: ProbeFactory → Relay → DefaultBind → WGDevice → Provisioner
	//                   → MessageHandler → Subscribe

	// DefaultBind is WireGuard's UDP binding layer. It routes outbound encrypted
	// packets to the correct transport channel (ICE direct path or Relay relay)
	// and uses KeyManager to match inbound packets to the right WireGuard peer
	// during the handshake.
	node.bind = infra.NewBind(&infra.BindConfig{
		Logger:       cfg.Logger,
		PassThrough:  passThroughCh,
		PassThrough6: passThroughCh6,
		V4Conn:       v4conn,
		V6Conn:       v6conn,
		RelayClient:  relayChan,
		EnableRelay:  flags.EnableRelay,
		KeyManager:   node.manager.keyManager,
	})

	wgLogLevel := wg.LogLevelError
	if cfg.ShowLog {
		wgLogLevel = wg.LogLevelVerbose
	}
	// WireGuard Device: the data-plane core. It encrypts/decrypts packets and
	// hands them off to the TUN device or Bind layer as appropriate.
	node.iface = wg.NewDevice(iface, node.bind, wg.NewLogger(wgLogLevel, fmt.Sprintf("(%s) ", cfg.InterfaceName)))

	// Provisioner abstracts all OS network-stack mutations: IP address assignment,
	// routing table entries, policy enforcement rules, and WireGuard peer configuration.
	// It must be created after the WireGuard device because it holds a reference to it.
	// The sandbox supplies a ProvisionerFactory that routes WG ops to wireguard-go
	// IpcSet and treats routes/IPs/policy as no-ops (gVisor handles them internally).
	if cfg.ProvisionerFactory != nil {
		node.provisioner = cfg.ProvisionerFactory(node.iface)
	} else {
		enforcerMode := provision.SelectEnforcerMode(cfg.Flags, node.current.Tier, cfg.Logger)
		var policyEnforcer provision.PolicyEnforcer
		switch enforcerMode {
		case provision.ModeEBPF:
			policyEnforcer = provision.NewEBPFEnforcer(node.Name, cfg.Logger)
		case provision.ModeNone:
			policyEnforcer = provision.NewNoopEnforcer(cfg.Logger)
		default:
			policyEnforcer = provision.NewIptablesEnforcer(cfg.Logger, node.Name)
		}
		node.provisioner = provision.NewProvisioner(
			provision.NewRouteProvisioner(cfg.Logger),
			policyEnforcer,
			&provision.Params{
				Device:    node.iface,
				IfaceName: node.Name,
			})
	}

	// MessageHandler processes topology change events pushed by the control plane
	// (peers added/removed, configuration updates) and applies them via Provisioner.
	// Must be assigned before Subscribe so the GetOnMessage closure never returns nil.
	node.messageHandler = NewMessageHandler(node, log.GetLogger("event-handler"), node.provisioner)

	node.DeviceManager = wireguard.NewDeviceManager(log.GetLogger("device-manager"), node.iface, make(chan struct{}))

	// Subscribe to this node's NATS signaling subject. All incoming ICE and
	// Relay signal packets are routed to probeFactory.Handle for dispatch.
	// Subscribe happens after messageHandler is set (phase 3 above).
	if err = natsSignalService.Subscribe(fmt.Sprintf("%s.%s", "lattice.signals.peers", localIdentity), node.probeFactory.Handle); err != nil {
		return nil, err
	}

	// Control-plane push: refresh the netmap shortly after the server says
	// something changed (peer joined/left, endpoint pinned, routes edited),
	// instead of waiting for the next poll cycle. Bursts are coalesced with
	// a 250ms debounce and the fetch+apply runs in the timer's own goroutine,
	// so a slow control-plane fetch never delays NATS signaling dispatch.
	var refreshMu sync.Mutex
	var refreshTimer *time.Timer
	requestNetmapRefresh := func() {
		refreshMu.Lock()
		defer refreshMu.Unlock()
		if refreshTimer != nil {
			refreshTimer.Reset(netmapRefreshDebounce)
			return
		}
		refreshTimer = time.AfterFunc(netmapRefreshDebounce, func() {
			refreshMu.Lock()
			refreshTimer = nil
			refreshMu.Unlock()

			refreshCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			if rErr := node.RefreshConfig(refreshCtx); rErr != nil {
				node.logger.Warn("netmap-changed notification: refresh failed", "err", rErr)
			}
		})
	}
	netmapSubject := infra.NetmapChangedSubject(localIdentity.AppID)
	if err = natsSignalService.SubscribeRaw(netmapSubject, requestNetmapRefresh); err != nil {
		return nil, err
	}

	// Cast commands (cast signaling transport binding): commands ride the same
	// outbound NATS session as signaling, so a renderer never opens an inbound
	// listener. Subject keyed by AppID — the workspace-stable identity both the
	// publisher (netmap) and this node know. Without a handler (agents without
	// a player) the subject stays unsubscribed.
	if node.castCommandHandler != nil {
		castSubject := fmt.Sprintf("%s.%s.cmd", "lattice.cast", localIdentity.AppID)
		if err = natsSignalService.SubscribeRawPayload(castSubject, node.castCommandHandler); err != nil {
			return nil, err
		}
	}
	node.token = cfg.Token

	// Re-register and re-apply the network map whenever NATS reconnects.
	// This covers the case where lattice-aio restarts and loses all node state.
	// The handler reads GetNetworkMap at call time (not at setup time), so it
	// works even though GetNetworkMap is assigned externally after NewAgent returns.
	//
	// The re-register always presents the device key's public key (same as the
	// initial registration): an empty key would make the server rotate a
	// client-key peer's keypair, breaking handshakes until restart.
	//
	// Sandbox nodes (cfg.CurrentPeer != nil) skip NATS re-registration: they
	// pre-registered via HTTP and their identity does not change on reconnect.
	skipRegister := cfg.CurrentPeer != nil
	natsSignalService.SetReconnectedHandler(func() {
		rctx := context.Background()
		if !skipRegister {
			peer, rErr := node.ctrClient.Register(rctx, node.token, node.Name, node.devicePrivateKey.PublicKey().String())
			if rErr != nil {
				node.logger.Error("NATS reconnect: re-register failed", rErr)
				return
			}
			node.current = peer
		}

		if node.GetNetworkMap == nil {
			return
		}
		remoteCfg, rErr := node.GetNetworkMap()
		if rErr != nil {
			node.logger.Error("NATS reconnect: re-fetch network map failed", rErr)
			return
		}
		if rErr = node.messageHandler.ApplyFullConfig(rctx, remoteCfg); rErr != nil {
			node.logger.Error("NATS reconnect: re-apply config failed", rErr)
			return
		}
		node.setAppliedVersion(remoteCfg.ConfigVersion) // keep the refresh skip guard honest

	})

	return node, err
}

// Start brings up the WireGuard data plane and applies the initial network
// configuration fetched from the control plane.
//
// Call order:
//  1. Bring the WireGuard device up (begin sending/receiving UDP packets).
//  2. Write the WireGuard private key and interface settings to the OS.
//  3. Fetch the current network topology via GetNetworkMap.
//  4. Add all remote peers to WireGuard and establish initial routes.
//
// Must be called after NewAgent returns and after GetNetworkMap has been set.
func (c *Node) Start(ctx context.Context) error {
	if err := c.iface.Up(); err != nil {
		return err
	}

	if err := c.provisioner.SetupInterface(&infra.DeviceConfig{
		PrivateKey: c.devicePrivateKey.String(),
	}); err != nil {
		return err
	}

	remoteCfg, err := c.GetNetworkMap()
	if err != nil {
		return err
	}

	if err := c.messageHandler.ApplyFullConfig(ctx, remoteCfg); err != nil {
		return err
	}
	c.setAppliedVersion(remoteCfg.ConfigVersion)

	// Pull-based convergence fallback: without the K8s push channel
	// (standalone mode), policy and topology changes must be re-fetched.
	if c.NetmapPollInterval > 0 {
		go RunNetmapSync(ctx, c.NetmapPollInterval, c.GetNetworkMap, func(msg *infra.Message) error {
			if err := c.messageHandler.ApplyFullConfig(ctx, msg); err != nil {
				return err
			}
			c.setAppliedVersion(msg.ConfigVersion)
			return nil
		})
	}

	// Probe lifecycle watchdog: probes that permanently closed (60 s of
	// failed discovery) must be revived on a cadence of their own — the
	// netmap apply path is version-guarded and cannot be relied on to
	// recreate them once the incident that closed them is over.
	c.probeFactory.StartReconciler(ctx, 30*time.Second)
	return nil
}

// netmapRefreshDebounce coalesces netmap-changed notification bursts: the
// server publishes one notification per changed peer, so a workspace-wide
// change would otherwise trigger one full fetch+apply per peer.
const netmapRefreshDebounce = 250 * time.Millisecond

// RefreshConfig re-fetches the current network map from the control plane and
// applies it. It is safe to call concurrently with normal NATS push handlers:
// MessageHandler.ApplyFullConfig serializes concurrent applies, and a fetch
// whose ConfigVersion matches the last applied one is skipped as a no-op.
// Sandbox nodes call this periodically as a fallback in case a NATS config-push
// is dropped (e.g. when the ConfigMap is updated before the subscription is
// fully established on the broker).
func (c *Node) RefreshConfig(ctx context.Context) error {
	if c.GetNetworkMap == nil {
		return nil
	}
	remoteCfg, err := c.GetNetworkMap()
	if err != nil {
		return err
	}
	// Skip redundant full applies when nothing changed since the last
	// successful apply: the server fans one workspace change out to every
	// peer, so most notifications arrive with an already-applied version.
	if v := remoteCfg.ConfigVersion; v != "" && v == c.AppliedVersion() {
		c.logger.Debug("netmap refresh skipped: version already applied", "version", v)
		return nil
	}
	if err := c.messageHandler.ApplyFullConfig(ctx, remoteCfg); err != nil {
		return err
	}
	// Record what was applied. Without this the skip guard above compares
	// against a stale version: after connect (V0) -> select an exit node (V1)
	// -> switch back to direct (V0), the refresh fetched V0, saw it equal to
	// the recorded V0 and skipped it, so the exit route stayed installed on
	// the device after the server had withdrawn it.
	c.setAppliedVersion(remoteCfg.ConfigVersion)
	return nil
}

// Stop gracefully shuts down the Agent. It drains the NATS connection first
// so the server immediately removes this node's subscriptions, preventing
// "no responders" errors on peer reconnect attempts. Then it closes the
// WireGuard device, releasing the TUN interface and UDP sockets.
func (c *Node) Stop() error {
	if c.relayClient != nil {
		if err := c.relayClient.Close(); err != nil {
			c.logger.Warn("relay client close failed", "err", err)
		}
	}
	if c.natsService != nil {
		if err := c.natsService.Close(); err != nil {
			c.logger.Warn("nats drain failed", "err", err)
		}
	}
	// Close FilteringUDPMux instances before the WireGuard device. This closes
	// passThroughCh, which unblocks the "receive incoming v4/v6" goroutines
	// inside the WireGuard device so that iface.Close() can complete.
	if c.filteringMux != nil {
		_ = c.filteringMux.Close()
	}
	if c.filteringMux6 != nil {
		_ = c.filteringMux6.Close()
	}
	// The exit-takeover policy rules (table 5180) outlive the interface we
	// are about to close — the 0/1+128/1 routes die with wf0 and orphaned
	// rules fall through to main (harmless), but sweep them anyway so the
	// host is left exactly as it was found. Crash path is covered by
	// systemd ExecStopPost / `lattice net cleanup`.
	if err := netstate.RemoveExitTakeover(infra.ExecCommand); err != nil {
		c.logger.Debug("exit takeover cleanup failed", "err", err)
	}
	c.iface.Close()
	return nil
}

// SetConfig updates the WireGuard device configuration via the kernel IPC
// interface. It reads the current config first and skips the write if nothing
// has changed, avoiding unnecessary syscalls.
func (c *Node) SetConfig(conf *infra.DeviceConf) error {
	nowConf, err := c.iface.IpcGet()
	if err != nil {
		return err
	}

	if conf.String() == nowConf {
		c.logger.Debug("config is same, no need to update", "conf", conf)
		return nil
	}

	reader := strings.NewReader(conf.String())

	return c.iface.IpcSetOperation(reader)
}

// nolint:unused
func (c *Node) close() {
	c.logger.Debug("deviceManager closed")
}

// AddPeer registers a remote peer with the local node. It first updates the
// in-memory PeerManager (used by hole-punching probes to look up peer info),
// then starts an ICE/Relay probe via ControlClient. If the peer is this node
// itself (matching public key), the write is skipped.
//
// Sandbox peers (agent.lattice.io/managed=true) participate in the same
// ICE/Relay signaling as regular peers. The companion is the ICE initiator
// (higher peerID) and sends the ICE OFFER; the sandbox responds with ANSWER.
// WireGuard endpoint is configured by the probe factory when ICE connects.
// setAppliedVersion records the ConfigVersion of the last netmap this node
// successfully applied; reported back via heartbeat for delivery tracking.
func (c *Node) setAppliedVersion(v string) {
	c.appliedVersionMu.Lock()
	c.appliedVersion = v
	notify := c.onNetmapApplied
	c.appliedVersionMu.Unlock()
	if notify != nil {
		notify()
	}
}

// SetOnNetmapApplied registers f to run every time a netmap has been applied
// (pushed notification, periodic refresh, reconnect or incremental event), from
// the goroutine that applied it, after the peer table already reflects it.
// Embedders that derive state from the peer table (the Apple engine's route
// snapshot) use it to react at once instead of polling. f must not block. Pass
// nil to clear it.
func (c *Node) SetOnNetmapApplied(f func()) {
	c.appliedVersionMu.Lock()
	c.onNetmapApplied = f
	c.appliedVersionMu.Unlock()
}

// AppliedVersion returns the last applied netmap ConfigVersion.
// StatusSnapshot renders the node's runtime state for the daemon IPC.
func (c *Node) StatusSnapshot(pid int) daemon.StatusInfo {
	snapshot := daemon.StatusInfo{
		State:          "running",
		PID:            pid,
		AppID:          c.Name,
		AppliedVersion: c.AppliedVersion(),
		UptimeSeconds:  int64(time.Since(c.startedAt).Seconds()),
		Peers:          buildPeerStatuses(c.manager.peerManager.GetAll(), c.ConnectionStates()),
	}
	if c.current != nil && c.current.Address != nil {
		snapshot.Address = *c.current.Address
	}
	return snapshot
}

func (c *Node) AppliedVersion() string {
	c.appliedVersionMu.RLock()
	defer c.appliedVersionMu.RUnlock()
	return c.appliedVersion
}

func (c *Node) AddPeer(peer *infra.Peer) error {
	c.manager.peerManager.AddPeer(peer.AppID, peer)
	if peer.PublicKey == c.current.PublicKey {
		return nil
	}
	return c.ctrClient.AddPeer(peer)
}

//func (c *Node) Configure(peerId string) error {
//	//conf *infra.DeviceConfig
//	peer := c.manager.peerManager.GetPeer(peerId.ToUint64())
//	if peer == nil {
//		return errors.New("peer not found")
//	}
//
//	conf := &infra.DeviceConfig{
//		PrivateKey: peer.PrivateKey,
//	}
//	return c.provisioner.SetupInterface(conf)
//}

// RemovePeer evicts a remote peer from the local node. It closes and removes
// the associated Probe (stopping reconnection attempts), then deletes the
// WireGuard peer configuration. A new Probe will be created automatically
// when the control plane pushes a PeersAdded event for this peer again.
func (c *Node) RemovePeer(peer *infra.Peer) error {
	c.probeFactory.Remove(peer.AppID)
	return c.provisioner.RemovePeer(&provision.SetPeer{
		Remove:    true,
		PublicKey: peer.PublicKey,
	})
}

func (c *Node) RemoveAllPeers() {
	c.provisioner.RemoveAllPeers()
}

// PrunePeersExcept removes peers that are no longer part of the current
// netmap: manager entry, WireGuard peer and the per-peer probe all go
// together, so departed/re-enrolled devices stop being probed forever.
func (c *Node) PrunePeersExcept(keep map[string]struct{}) {
	for _, p := range c.GetPeerManager().GetAll() {
		if _, ok := keep[p.AppID]; ok {
			continue
		}
		c.logger.Info("pruning stale peer (absent from current netmap)", "peer", p.AppID)
		if err := c.RemovePeer(p); err != nil {
			c.logger.Warn("prune: remove peer failed", "peer", p.AppID, "err", err)
		}
		c.manager.peerManager.RemovePeer(p.AppID)
	}
}

func (c *Node) GetDeviceName() string {
	return c.Name
}

// PublishCastCommandToPeer publishes a cast command payload to the peer with
// the given workspace AppID over NATS — the fallback cast transport (§十三):
// the overlay path carries the primary send, NATS covers peers that are not
// reachable over the mesh right now. The target subscribes as
// lattice.cast.<its AppID>.cmd.
func (c *Node) PublishCastCommandToPeer(appID string, payload []byte) error {
	found := false
	for _, p := range c.GetPeerManager().GetAll() {
		if p.AppID == appID {
			found = true
			break
		}
	}
	if !found {
		return fmt.Errorf("cast: peer %q not in netmap", appID)
	}
	return c.natsService.Publish(context.Background(),
		fmt.Sprintf("%s.%s.cmd", "lattice.cast", appID), payload)
}

func (c *Node) GetPeerManager() *infra.PeerManager {
	return c.manager.peerManager
}

// ConnectionStates snapshots per-peer connection lifecycle state from the
// probe factory, keyed by remote AppID. "ice-ready" means a direct P2P
// path, "relay-ready" means traffic is being relayed. Used by embedded
// engine clients (Apple Network Extension) to show connection quality.
func (c *Node) ConnectionStates() map[string]string {
	if c.probeFactory == nil {
		return nil
	}
	return c.probeFactory.PeerConnectionStates()
}

// PeerStat is one remote peer's merged connection metrics for embedded
// engine clients (Apple NE UI).
type PeerStat struct {
	State        string
	RxBytes      uint64
	TxBytes      uint64
	HandshakeAgo int64 // seconds since the last handshake; -1 = never
	RttMs        int64 // latest direct-path echo RTT; 0 = unknown
}

// PeerStatsSnapshot merges the probe lifecycle states, direct-path RTTs and
// the WireGuard device's per-peer counters into one snapshot keyed by remote
// AppID. Counters come from a single in-process IpcGet (no UAPI socket —
// same reason as GetPeerStats).
func (c *Node) PeerStatsSnapshot() map[string]PeerStat {
	out := map[string]PeerStat{}
	if c.probeFactory == nil {
		return out
	}
	states := c.probeFactory.PeerConnectionStates()
	rtts := c.probeFactory.PeerRTTs()
	var ipc map[string]wireguard.IpcPeerStats
	if c.iface != nil {
		if conf, err := c.iface.IpcGet(); err == nil {
			ipc = wireguard.PeerStatsAllFromIpc(conf)
		}
	}
	for _, p := range c.GetPeerManager().GetAll() {
		if p == nil || p.AppID == "" {
			continue
		}
		stat := PeerStat{State: "none", HandshakeAgo: -1}
		if s, ok := states[p.AppID]; ok {
			stat.State = s
		}
		if r, ok := rtts[p.AppID]; ok {
			stat.RttMs = r
		}
		if ipc != nil && p.PublicKey != "" {
			if key, kerr := wgtypes.ParseKey(p.PublicKey); kerr == nil {
				if wg, ok := ipc[hex.EncodeToString(key[:])]; ok {
					stat.RxBytes = wg.RxBytes
					stat.TxBytes = wg.TxBytes
					if !wg.LastHandshake.IsZero() {
						stat.HandshakeAgo = int64(time.Since(wg.LastHandshake).Seconds())
					}
				}
			}
		}
		out[p.AppID] = stat
	}
	return out
}

// GetNetMap fetches the current network map from the control plane using the
// provided token. Used by callers (e.g. the sandbox) that need to set
// GetNetworkMap from outside the agent package.
func (c *Node) GetNetMap(token string) (*infra.Message, error) {
	return c.ctrClient.GetNetMap(token)
}
