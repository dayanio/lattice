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
	"errors"
	"fmt"
	"net/http"
	"sync"
	"sync/atomic"
	"time"

	"github.com/alatticeio/lattice/internal/agent/infra"
	"github.com/alatticeio/lattice/internal/agent/log"
	"github.com/alatticeio/lattice/internal/signal"
	"github.com/gorilla/websocket"
)

var _ infra.SignalService = (*Client)(nil)

// Client is a reconnecting WebSocket SignalService client for /ws/signal.
type Client struct {
	ctx    context.Context
	cancel context.CancelFunc
	log    *log.Logger
	url    string
	token  string

	mu          sync.RWMutex
	conn        *websocket.Conn
	writeMu     sync.Mutex
	connected   atomic.Bool
	closed      atomic.Bool
	subs        map[string][]func([]byte)
	pending     map[string]chan Frame
	onReconnect func()

	reqSeq atomic.Uint64
}

// NewClient dials url (ws:// or wss://) and starts a background reconnect
// supervisor. token is optional and sent as a Bearer Authorization header.
func NewClient(ctx context.Context, wsURL, token string) (*Client, error) {
	cctx, cancel := context.WithCancel(ctx)
	c := &Client{
		ctx:     cctx,
		cancel:  cancel,
		log:     log.GetLogger("ws-signal-client"),
		url:     wsURL,
		token:   token,
		subs:    make(map[string][]func([]byte)),
		pending: make(map[string]chan Frame),
	}

	if err := c.dialOnce(cctx); err != nil {
		cancel()
		return nil, err
	}
	go c.supervise()
	return c, nil
}

func (c *Client) dialOnce(ctx context.Context) error {
	hdr := http.Header{}
	if c.token != "" {
		hdr.Set("Authorization", "Bearer "+c.token)
	}
	dialer := websocket.Dialer{
		HandshakeTimeout: 10 * time.Second,
	}
	conn, resp, err := dialer.DialContext(ctx, c.url, hdr)
	if resp != nil && resp.Body != nil {
		_ = resp.Body.Close()
	}
	if err != nil {
		return fmt.Errorf("ws signal dial %s: %w", c.url, err)
	}

	c.mu.Lock()
	c.conn = conn
	subjects := make([]string, 0, len(c.subs))
	for s := range c.subs {
		subjects = append(subjects, s)
	}
	c.mu.Unlock()
	c.connected.Store(true)

	// Replay all active subscriptions onto the fresh socket.
	for _, subj := range subjects {
		_ = c.writeFrame(Frame{Type: FrameSubscribe, Subject: subj})
	}
	return nil
}

func (c *Client) supervise() {
	reconnecting := false
	backoff := time.Second
	const maxBackoff = 30 * time.Second

	for {
		if c.closed.Load() || c.ctx.Err() != nil {
			return
		}
		if reconnecting {
			if err := c.dialOnce(c.ctx); err != nil {
				c.log.Warn("ws signal reconnect failed", "err", err, "backoff", backoff)
				select {
				case <-c.ctx.Done():
					return
				case <-time.After(backoff):
				}
				if backoff < maxBackoff {
					backoff *= 2
					if backoff > maxBackoff {
						backoff = maxBackoff
					}
				}
				continue
			}
			backoff = time.Second
			c.mu.RLock()
			fn := c.onReconnect
			c.mu.RUnlock()
			if fn != nil {
				go fn()
			}
		}

		c.readLoop()
		c.connected.Store(false)
		c.failPending(errors.New("ws signal: disconnected"))
		reconnecting = true
	}
}

func (c *Client) readLoop() {
	c.mu.RLock()
	conn := c.conn
	c.mu.RUnlock()
	if conn == nil {
		return
	}

	_ = conn.SetReadDeadline(time.Now().Add(pongWait))
	conn.SetPingHandler(func(appData string) error {
		_ = conn.SetReadDeadline(time.Now().Add(pongWait))
		c.writeMu.Lock()
		err := conn.WriteControl(websocket.PongMessage, []byte(appData), time.Now().Add(writeWait))
		c.writeMu.Unlock()
		return err
	})

	for {
		_, raw, err := conn.ReadMessage()
		if err != nil {
			_ = conn.Close()
			return
		}
		_ = conn.SetReadDeadline(time.Now().Add(pongWait))

		var f Frame
		if err := json.Unmarshal(raw, &f); err != nil {
			continue
		}

		switch f.Type {
		case FrameMessage:
			c.mu.RLock()
			handlers := append([]func([]byte){}, c.subs[f.Subject]...)
			c.mu.RUnlock()
			for _, h := range handlers {
				h(f.Data)
			}
		case FrameResponse:
			c.mu.Lock()
			ch := c.pending[f.ReplyID]
			delete(c.pending, f.ReplyID)
			c.mu.Unlock()
			if ch != nil {
				select {
				case ch <- f:
				default:
				}
			}
		}
	}
}

func (c *Client) failPending(err error) {
	c.mu.Lock()
	pending := c.pending
	c.pending = make(map[string]chan Frame)
	c.mu.Unlock()

	for _, ch := range pending {
		select {
		case ch <- Frame{Type: FrameResponse, Error: err.Error()}:
		default:
		}
	}
}

func (c *Client) writeFrame(f Frame) error {
	c.mu.RLock()
	conn := c.conn
	c.mu.RUnlock()
	if conn == nil || !c.connected.Load() {
		return errors.New("ws signal: not connected")
	}

	raw, err := json.Marshal(f)
	if err != nil {
		return err
	}

	c.writeMu.Lock()
	defer c.writeMu.Unlock()
	_ = conn.SetWriteDeadline(time.Now().Add(writeWait))
	return conn.WriteMessage(websocket.TextMessage, raw)
}

func (c *Client) Send(_ context.Context, peerId infra.PeerID, data []byte) error {
	return c.Publish(context.Background(), fmt.Sprintf("lattice.signals.peers.%s", peerId), data)
}

func (c *Client) Publish(_ context.Context, subject string, data []byte) error {
	return c.writeFrame(Frame{
		Type:    FramePublish,
		Subject: subject,
		Data:    data,
	})
}

func (c *Client) Request(ctx context.Context, subject, method string, data []byte) ([]byte, error) {
	if !c.connected.Load() {
		return nil, errors.New("ws signal: not connected")
	}
	replyID := fmt.Sprintf("r-%d", c.reqSeq.Add(1))
	ch := make(chan Frame, 1)

	c.mu.Lock()
	c.pending[replyID] = ch
	c.mu.Unlock()

	fullSubject := fmt.Sprintf("%s.%s", subject, method)
	if err := c.writeFrame(Frame{
		Type:    FrameRequest,
		Subject: fullSubject,
		ReplyID: replyID,
		Data:    data,
	}); err != nil {
		c.mu.Lock()
		delete(c.pending, replyID)
		c.mu.Unlock()
		return nil, err
	}

	select {
	case <-ctx.Done():
		c.mu.Lock()
		delete(c.pending, replyID)
		c.mu.Unlock()
		return nil, ctx.Err()
	case resp := <-ch:
		if resp.Error != "" {
			return nil, errors.New(resp.Error)
		}
		return resp.Data, nil
	}
}

func (c *Client) Service(_, _ string, _ func(data []byte) ([]byte, error)) {
	// Client-side Service registration is not used; server Hub owns Service handlers.
}

func (c *Client) Subscribe(subject string, onMessage infra.SignalHandler) error {
	return c.SubscribeRawPayload(subject, func(payload []byte) {
		var pkt signal.SignalPacket
		if err := json.Unmarshal(payload, &pkt); err != nil {
			c.log.Error("ws signal: unmarshal packet", err)
			return
		}
		if err := onMessage(context.Background(), infra.FromUint64(pkt.SenderID), &pkt); err != nil {
			c.log.Error("ws signal: onMessage failed", err)
		}
	})
}

func (c *Client) SubscribeRaw(subject string, onMessage func()) error {
	return c.SubscribeRawPayload(subject, func(_ []byte) { onMessage() })
}

func (c *Client) SubscribeRawPayload(subject string, onMessage func(payload []byte)) error {
	c.mu.Lock()
	first := len(c.subs[subject]) == 0
	c.subs[subject] = append(c.subs[subject], onMessage)
	c.mu.Unlock()

	if first && c.connected.Load() {
		return c.writeFrame(Frame{Type: FrameSubscribe, Subject: subject})
	}
	return nil
}

func (c *Client) Connected() bool {
	return c.connected.Load()
}

func (c *Client) SetReconnectedHandler(fn func()) {
	c.mu.Lock()
	c.onReconnect = fn
	c.mu.Unlock()
}

func (c *Client) Flush() error { return nil }

func (c *Client) Close() error {
	c.closed.Store(true)
	c.cancel()
	c.connected.Store(false)
	c.mu.Lock()
	conn := c.conn
	c.conn = nil
	c.mu.Unlock()
	if conn != nil {
		return conn.Close()
	}
	return nil
}
