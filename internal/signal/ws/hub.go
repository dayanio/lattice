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

package ws

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"sync"
	"time"

	"github.com/alatticeio/lattice/internal/agent/infra"
	"github.com/alatticeio/lattice/internal/agent/log"
	"github.com/alatticeio/lattice/internal/signal"
	"github.com/gorilla/websocket"
)

var _ infra.SignalService = (*Hub)(nil)

var upgrader = websocket.Upgrader{
	ReadBufferSize:  4096,
	WriteBufferSize: 4096,
	CheckOrigin:     func(_ *http.Request) bool { return true },
}

type wsConn struct {
	conn     *websocket.Conn
	send     chan []byte
	mu       sync.Mutex
	subjects map[string]struct{}
	closed   bool
}

func (c *wsConn) enqueue(raw []byte) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed {
		return
	}
	select {
	case c.send <- raw:
	default:
		// Drop rather than stalling the hub broadcast loop.
	}
}

func (c *wsConn) close() {
	c.mu.Lock()
	if !c.closed {
		c.closed = true
		close(c.send)
	}
	c.mu.Unlock()
	_ = c.conn.Close()
}

// Hub is an in-memory pub/sub EventBus and RPC dispatcher exposed over /ws/signal.
// It implements infra.SignalService so the control plane can publish notifications
// and register RPC handlers without requiring an embedded NATS broker.
type Hub struct {
	log *log.Logger

	mu        sync.RWMutex
	conns     map[string]map[*wsConn]struct{} // subject -> remote WS subscribers
	localSubs map[string][]func([]byte)       // subject -> in-process subscribers
	services  map[string]func([]byte) ([]byte, error)
}

// NewHub constructs an in-memory WebSocket signaling hub.
func NewHub() *Hub {
	return &Hub{
		log:       log.GetLogger("ws-signal-hub"),
		conns:     make(map[string]map[*wsConn]struct{}),
		localSubs: make(map[string][]func([]byte)),
		services:  make(map[string]func([]byte) ([]byte, error)),
	}
}

// ServeHTTP upgrades an HTTP request to a /ws/signal WebSocket session.
func (h *Hub) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	conn, err := upgrader.Upgrade(w, r, nil)
	if err != nil {
		h.log.Warn("ws upgrade failed", "err", err)
		return
	}
	c := &wsConn{
		conn:     conn,
		send:     make(chan []byte, sendBufDepth),
		subjects: make(map[string]struct{}),
	}
	go h.writeLoop(c)
	h.readLoop(c)
}

func (h *Hub) readLoop(c *wsConn) {
	defer func() {
		h.unregisterConn(c)
		c.close()
	}()

	_ = c.conn.SetReadDeadline(time.Now().Add(pongWait))
	c.conn.SetPongHandler(func(string) error {
		_ = c.conn.SetReadDeadline(time.Now().Add(pongWait))
		return nil
	})

	for {
		_, raw, err := c.conn.ReadMessage()
		if err != nil {
			return
		}
		_ = c.conn.SetReadDeadline(time.Now().Add(pongWait))

		var f Frame
		if err := json.Unmarshal(raw, &f); err != nil {
			h.log.Warn("ws: invalid frame", "err", err)
			continue
		}

		switch f.Type {
		case FrameSubscribe:
			if f.Subject != "" {
				h.subscribeConn(c, f.Subject)
			}
		case FramePublish:
			if f.Subject != "" {
				_ = h.Publish(context.Background(), f.Subject, f.Data)
			}
		case FrameRequest:
			go h.handleRequest(c, f)
		}
	}
}

func (h *Hub) writeLoop(c *wsConn) {
	ticker := time.NewTicker(pingInterval)
	defer ticker.Stop()

	for {
		select {
		case raw, ok := <-c.send:
			_ = c.conn.SetWriteDeadline(time.Now().Add(writeWait))
			if !ok {
				_ = c.conn.WriteMessage(websocket.CloseMessage, []byte{})
				return
			}
			if err := c.conn.WriteMessage(websocket.TextMessage, raw); err != nil {
				return
			}
		case <-ticker.C:
			_ = c.conn.SetWriteDeadline(time.Now().Add(writeWait))
			if err := c.conn.WriteMessage(websocket.PingMessage, nil); err != nil {
				return
			}
		}
	}
}

func (h *Hub) subscribeConn(c *wsConn, subject string) {
	h.mu.Lock()
	if h.conns[subject] == nil {
		h.conns[subject] = make(map[*wsConn]struct{})
	}
	h.conns[subject][c] = struct{}{}
	h.mu.Unlock()

	c.mu.Lock()
	c.subjects[subject] = struct{}{}
	c.mu.Unlock()
}

func (h *Hub) unregisterConn(c *wsConn) {
	c.mu.Lock()
	subs := make([]string, 0, len(c.subjects))
	for s := range c.subjects {
		subs = append(subs, s)
	}
	c.mu.Unlock()

	h.mu.Lock()
	for _, s := range subs {
		if set := h.conns[s]; set != nil {
			delete(set, c)
			if len(set) == 0 {
				delete(h.conns, s)
			}
		}
	}
	h.mu.Unlock()
}

func (h *Hub) handleRequest(c *wsConn, f Frame) {
	h.mu.RLock()
	handler := h.services[f.Subject]
	h.mu.RUnlock()

	resp := Frame{
		Type:    FrameResponse,
		Subject: f.Subject,
		ReplyID: f.ReplyID,
	}
	if handler == nil {
		resp.Error = fmt.Sprintf("ws: no responder for subject %q", f.Subject)
	} else {
		data, err := handler(f.Data)
		if err != nil {
			resp.Error = err.Error()
		} else {
			resp.Data = data
		}
	}

	raw, err := json.Marshal(resp)
	if err != nil {
		return
	}
	c.enqueue(raw)
}

// Send publishes a peer-to-peer signaling packet to lattice.signals.peers.<peerId>.
func (h *Hub) Send(ctx context.Context, peerId infra.PeerID, data []byte) error {
	return h.Publish(ctx, fmt.Sprintf("lattice.signals.peers.%s", peerId), data)
}

// Publish fans out data to all remote WS subscribers and in-process subscribers of subject.
func (h *Hub) Publish(_ context.Context, subject string, data []byte) error {
	h.mu.RLock()
	remote := make([]*wsConn, 0, len(h.conns[subject]))
	for c := range h.conns[subject] {
		remote = append(remote, c)
	}
	local := append([]func([]byte){}, h.localSubs[subject]...)
	h.mu.RUnlock()

	if len(remote) > 0 {
		raw, err := json.Marshal(Frame{
			Type:    FrameMessage,
			Subject: subject,
			Data:    data,
		})
		if err != nil {
			return err
		}
		for _, c := range remote {
			c.enqueue(raw)
		}
	}

	for _, fn := range local {
		fn(data)
	}
	return nil
}

// Request invokes an in-process registered service handler directly.
func (h *Hub) Request(_ context.Context, subject, method string, data []byte) ([]byte, error) {
	fullSubject := fmt.Sprintf("%s.%s", subject, method)
	h.mu.RLock()
	handler := h.services[fullSubject]
	h.mu.RUnlock()
	if handler == nil {
		return nil, fmt.Errorf("ws: no responder for subject %q", fullSubject)
	}
	return handler(data)
}

// Service registers a server-side RPC handler on subject.
func (h *Hub) Service(subject, _ string, service func(data []byte) ([]byte, error)) {
	h.mu.Lock()
	h.services[subject] = service
	h.mu.Unlock()
}

// Subscribe registers an in-process handler for JSON-encoded SignalPackets.
func (h *Hub) Subscribe(subject string, onMessage infra.SignalHandler) error {
	return h.SubscribeRawPayload(subject, func(payload []byte) {
		var pkt signal.SignalPacket
		if err := json.Unmarshal(payload, &pkt); err != nil {
			h.log.Error("ws hub: unmarshal signal packet", err)
			return
		}
		if err := onMessage(context.Background(), infra.FromUint64(pkt.SenderID), &pkt); err != nil {
			h.log.Error("ws hub: onMessage failed", err)
		}
	})
}

// SubscribeRaw registers an in-process notification handler.
func (h *Hub) SubscribeRaw(subject string, onMessage func()) error {
	return h.SubscribeRawPayload(subject, func(_ []byte) { onMessage() })
}

// SubscribeRawPayload registers an in-process raw payload subscriber.
func (h *Hub) SubscribeRawPayload(subject string, onMessage func(payload []byte)) error {
	h.mu.Lock()
	h.localSubs[subject] = append(h.localSubs[subject], onMessage)
	h.mu.Unlock()
	return nil
}

func (h *Hub) Connected() bool                { return true }
func (h *Hub) SetReconnectedHandler(_ func()) {}
func (h *Hub) Flush() error                   { return nil }
func (h *Hub) Close() error                   { return nil }

// Bridge fans out server-side Publish/Send/Service/Close calls across two
// SignalService backends (e.g. NATS + WebSocket Hub) during gradual migration.
type Bridge struct {
	primary   infra.SignalService
	secondary infra.SignalService
}

var _ infra.SignalService = (*Bridge)(nil)

// NewBridge returns a SignalService that mirrors control-plane publishes and
// service registrations to both primary (NATS) and secondary (WS Hub).
func NewBridge(primary, secondary infra.SignalService) infra.SignalService {
	if primary == nil {
		return secondary
	}
	if secondary == nil {
		return primary
	}
	return &Bridge{primary: primary, secondary: secondary}
}

func (b *Bridge) Send(ctx context.Context, peerId infra.PeerID, data []byte) error {
	err1 := b.primary.Send(ctx, peerId, data)
	err2 := b.secondary.Send(ctx, peerId, data)
	if err1 != nil {
		return err1
	}
	return err2
}

func (b *Bridge) Publish(ctx context.Context, subject string, data []byte) error {
	err1 := b.primary.Publish(ctx, subject, data)
	err2 := b.secondary.Publish(ctx, subject, data)
	if err1 != nil {
		return err1
	}
	return err2
}

func (b *Bridge) Request(ctx context.Context, subject, method string, data []byte) ([]byte, error) {
	if b.primary.Connected() {
		return b.primary.Request(ctx, subject, method, data)
	}
	return b.secondary.Request(ctx, subject, method, data)
}

func (b *Bridge) Service(subject, queue string, service func(data []byte) ([]byte, error)) {
	b.primary.Service(subject, queue, service)
	b.secondary.Service(subject, queue, service)
}

func (b *Bridge) Subscribe(subject string, onMessage infra.SignalHandler) error {
	if err := b.primary.Subscribe(subject, onMessage); err != nil {
		return err
	}
	return b.secondary.Subscribe(subject, onMessage)
}

func (b *Bridge) SubscribeRaw(subject string, onMessage func()) error {
	if err := b.primary.SubscribeRaw(subject, onMessage); err != nil {
		return err
	}
	return b.secondary.SubscribeRaw(subject, onMessage)
}

func (b *Bridge) SubscribeRawPayload(subject string, onMessage func(payload []byte)) error {
	if err := b.primary.SubscribeRawPayload(subject, onMessage); err != nil {
		return err
	}
	return b.secondary.SubscribeRawPayload(subject, onMessage)
}

func (b *Bridge) Connected() bool {
	return b.primary.Connected() || b.secondary.Connected()
}

func (b *Bridge) SetReconnectedHandler(fn func()) {
	b.primary.SetReconnectedHandler(fn)
	b.secondary.SetReconnectedHandler(fn)
}

func (b *Bridge) Flush() error {
	_ = b.primary.Flush()
	return b.secondary.Flush()
}

func (b *Bridge) Close() error {
	_ = b.primary.Close()
	return b.secondary.Close()
}
