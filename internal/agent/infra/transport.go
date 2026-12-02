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

package infra

import (
	"context"

	"github.com/alatticeio/lattice/internal/signal"
)

// SignalHandler handles an incoming decoded SignalPacket for a subscribed subject.
type SignalHandler func(ctx context.Context, remoteId PeerID, packet *signal.SignalPacket) error

// SignalService abstracts the signaling transport (NATS or WebSocket) used for
// peer-to-peer ICE/Relay negotiation, control-plane broadcasts, and RPC.
type SignalService interface {
	// Send routes a packet to the peer identified by PeerID.
	// PeerID is sufficient here — full PeerIdentity is not needed for routing.
	Send(ctx context.Context, peerId PeerID, data []byte) error

	// Publish sends a raw payload to an arbitrary subject, for control-plane-
	// initiated notifications that don't fit the peer-to-peer Send() pattern
	// (e.g. "your netmap changed, refresh now").
	Publish(ctx context.Context, subject string, data []byte) error

	// Request sends a request-reply RPC to subject.method.
	Request(ctx context.Context, subject, method string, data []byte) ([]byte, error)

	// Service registers a server-side request handler on subject.
	Service(subject, queue string, service func(data []byte) ([]byte, error))

	// Subscribe receives JSON-encoded SignalPackets on subject.
	Subscribe(subject string, onMessage SignalHandler) error

	// SubscribeRaw receives notifications on subject without payload parsing.
	SubscribeRaw(subject string, onMessage func()) error

	// SubscribeRawPayload receives raw byte payloads on subject.
	SubscribeRawPayload(subject string, onMessage func(payload []byte)) error

	// Connected reports whether the underlying signaling connection is usable.
	Connected() bool

	// SetReconnectedHandler registers a callback invoked on each reconnect.
	SetReconnectedHandler(fn func())

	Flush() error

	// Close drains in-flight messages and closes the underlying connection.
	Close() error
}

// Probe manages the connection lifecycle to a single remote peer.
// Both Handle and Start receive the full PeerIdentity so implementations
// can access the AppID for PeerManager lookups and PublicKey for WireGuard config.
type Probe interface {
	Start(ctx context.Context, remoteId PeerIdentity) error

	Handle(ctx context.Context, remoteId PeerIdentity, packet *signal.SignalPacket) error

	// 2. Health check: periodically send probe packets after the connection is established
	Ping(ctx context.Context) error
}
