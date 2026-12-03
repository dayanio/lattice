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

package relay

import (
	"context"
	"crypto/subtle"
	"errors"
	"fmt"
	"net"
	"net/http"
	"sync"
	"sync/atomic"
	"time"

	"github.com/alatticeio/lattice/internal/agent/infra"
	internallog "github.com/alatticeio/lattice/internal/agent/log"
	"github.com/alatticeio/lattice/internal/signal"
	"github.com/gorilla/websocket"
	wgconn "golang.zx2c4.com/wireguard/conn"
	"golang.zx2c4.com/wireguard/wgctrl/wgtypes"
)

const (
	wsRelayPingInterval = 25 * time.Second
	wsRelayPongWait     = 75 * time.Second
	wsRelayWriteWait    = 10 * time.Second
	wsRelayMaxFrameSize = HeaderSize + 65535
)

var wsRelayUpgrader = websocket.Upgrader{
	ReadBufferSize:  4096,
	WriteBufferSize: 4096,
	CheckOrigin:     func(_ *http.Request) bool { return true },
}

// wsRelayStream adapts a *websocket.Conn to relay.Stream so WS sessions
// participate in the same SessionManager + per-session writer queue as TCP.
type wsRelayStream struct {
	conn    *websocket.Conn
	writeMu sync.Mutex
}

func (s *wsRelayStream) Read(_ []byte) (int, error) {
	return 0, errors.New("wsRelayStream: direct Read unsupported")
}

func (s *wsRelayStream) Write(p []byte) (int, error) {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	_ = s.conn.SetWriteDeadline(time.Now().Add(wsRelayWriteWait))
	if err := s.conn.WriteMessage(websocket.BinaryMessage, p); err != nil {
		return 0, err
	}
	return len(p), nil
}

func (s *wsRelayStream) Close() error {
	return s.conn.Close()
}

func (s *wsRelayStream) RemoteAddr() net.Addr {
	return s.conn.RemoteAddr()
}

// WSServer serves the 443-friendly /ws/relay fallback endpoint, forwarding
// standard LRP binary frames (Header + payload) over WebSocket BinaryMessages.
type WSServer struct {
	log             *internallog.Logger
	sessionMgr      *SessionManager
	authToken       string
	requirePeerAuth bool
}

// NewWSServer creates a WebSocket relay server backed by manager.
func NewWSServer(manager *SessionManager, authToken string, requirePeerAuth bool) *WSServer {
	if manager == nil {
		manager = NewSessionManager()
	}
	if requirePeerAuth {
		manager.SetRequirePeerAuth(true)
	}
	return &WSServer{
		log:             internallog.GetLogger("relay-ws"),
		sessionMgr:      manager,
		authToken:       authToken,
		requirePeerAuth: requirePeerAuth,
	}
}

// ServeHTTP upgrades an HTTP request to a /ws/relay binary WebSocket session.
func (s *WSServer) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	conn, err := wsRelayUpgrader.Upgrade(w, r, nil)
	if err != nil {
		s.log.Warn("ws relay upgrade failed", "err", err)
		return
	}
	s.handleConn(conn)
}

func (s *WSServer) handleConn(conn *websocket.Conn) {
	ws := &wsRelayStream{conn: conn}
	defer func() { _ = ws.Close() }()

	conn.SetReadLimit(wsRelayMaxFrameSize)
	_ = conn.SetReadDeadline(time.Now().Add(wsRelayPongWait))
	conn.SetPongHandler(func(string) error {
		_ = conn.SetReadDeadline(time.Now().Add(wsRelayPongWait))
		return nil
	})

	// First binary frame must be Register.
	msgType, raw, err := conn.ReadMessage()
	if err != nil || msgType != websocket.BinaryMessage || len(raw) < HeaderSize {
		return
	}
	h, err := Unmarshal(raw[:HeaderSize])
	if err != nil || h.Cmd != Register {
		return
	}
	tokenPayload := raw[HeaderSize:]
	if len(tokenPayload) != int(h.PayloadLen) {
		return
	}
	if s.authToken != "" && subtle.ConstantTimeCompare(tokenPayload, []byte(s.authToken)) != 1 {
		s.log.Warn("ws relay register auth failed", "remote", conn.RemoteAddr().String())
		return
	}

	fromID := uint64(h.ToID)
	chalPub, challenge, err := newChallenge()
	if err != nil {
		return
	}

	// Send AuthChallenge frame.
	chalFrame := make([]byte, HeaderSize+KeySize)
	ch := Header{
		Seq:        h.Seq,
		PayloadLen: KeySize,
		Cmd:        AuthChallenge,
		ToID:       h.ToID,
	}
	ch.MarshalInto(chalFrame[:HeaderSize])
	copy(chalFrame[HeaderSize:], chalPub[:])
	if _, err := ws.Write(chalFrame); err != nil {
		return
	}

	var sess *Session
	if !s.requirePeerAuth {
		sess = &Session{ID: fromID, Stream: ws, Type: "WS"}
		s.sessionMgr.Register(fromID, sess)
		defer func() {
			if sess != nil {
				s.sessionMgr.Unregister(fromID, sess)
			}
		}()
	}

	// Keepalive pinger.
	stopPing := make(chan struct{})
	defer close(stopPing)
	go func() {
		ticker := time.NewTicker(wsRelayPingInterval)
		defer ticker.Stop()
		for {
			select {
			case <-stopPing:
				return
			case <-ticker.C:
				ws.writeMu.Lock()
				_ = conn.SetWriteDeadline(time.Now().Add(wsRelayWriteWait))
				pErr := conn.WriteMessage(websocket.PingMessage, nil)
				ws.writeMu.Unlock()
				if pErr != nil {
					_ = conn.Close()
					return
				}
			}
		}
	}()

	for {
		mt, frame, rErr := conn.ReadMessage()
		if rErr != nil {
			return
		}
		_ = conn.SetReadDeadline(time.Now().Add(wsRelayPongWait))
		if mt != websocket.BinaryMessage || len(frame) < HeaderSize {
			continue
		}
		fh, pErr := Unmarshal(frame[:HeaderSize])
		if pErr != nil {
			continue
		}
		payload := frame[HeaderSize:]
		if len(payload) != int(fh.PayloadLen) {
			continue
		}

		switch fh.Cmd {
		case AuthResponse:
			if challenge == nil {
				continue
			}
			if vErr := challenge.verifyResponse(uint32(fromID), payload); vErr != nil {
				s.log.Warn("ws relay peer-auth failed, closing session", "from", fromID, "err", vErr)
				return
			}
			challenge = nil
			if sess == nil {
				sess = &Session{ID: fromID, Stream: ws, Type: "WS", verified: true}
				s.sessionMgr.Register(fromID, sess)
				defer func(registered *Session) {
					s.sessionMgr.Unregister(fromID, registered)
				}(sess)
			} else {
				s.sessionMgr.MarkVerified(fromID, sess)
			}
			s.log.Info("ws relay peer-auth verified", "from", fromID)

		case Forward, Probe:
			if sess == nil {
				// Strict mode: ignore traffic before AuthResponse succeeds.
				continue
			}
			// Rewrite ToID to fromID so the receiver knows the sender's PeerID.
			out := make([]byte, len(frame))
			copy(out, frame)
			outHdr := Header{
				Seq:        fh.Seq,
				PayloadLen: fh.PayloadLen,
				Cmd:        fh.Cmd,
				ToID:       uint32(fromID),
			}
			outHdr.MarshalInto(out[:HeaderSize])
			_ = s.sessionMgr.Relay(uint64(fh.ToID), out)

		case KeepAlive:
			// Pong/read deadline already refreshed above.
		}
	}
}

var _ infra.RelayChannel = (*WSClient)(nil)

// WSClient implements infra.RelayChannel over a 443-friendly WebSocket
// (/ws/relay), using the same LRP binary frames and X25519 peer auth as TCP/QUIC.
type WSClient struct {
	*relayClient

	mu        sync.Mutex
	conn      *websocket.Conn
	writeMu   sync.Mutex
	connected chan struct{}
	closed    atomic.Bool
}

// NewWSClient creates a supervised WebSocket relay client dialing wsURL
// (e.g. "wss://host/ws/relay" or "wss://host/ws/relay?token=secret").
func NewWSClient(ctx context.Context, localID infra.PeerID, wsURL string, privateKey wgtypes.Key, onMessage func(ctx context.Context, remoteId infra.PeerID, packet *signal.SignalPacket) error) (*WSClient, error) {
	cleanURL, authToken := splitURLToken(wsURL)
	cctx, cancel := context.WithCancel(ctx)
	c := &WSClient{
		relayClient: &relayClient{
			ctx:        cctx,
			cancel:     cancel,
			log:        internallog.GetLogger("relay-ws-client"),
			localId:    localID,
			serverURL:  cleanURL,
			authToken:  authToken,
			privateKey: [KeySize]byte(privateKey),
			probeCh:    make(chan *Task, probeChanSize),
			onMessage:  onMessage,
		},
	}

	go c.probeWorker()
	go c.run()
	return c, nil
}

func (c *WSClient) run() {
	backoff := initialReconnectBackoff
	for {
		if c.closed.Load() {
			return
		}
		if err := c.Connect(); err != nil {
			if c.closed.Load() {
				return
			}
			c.log.Warn("ws relay connect failed, retrying", "url", c.serverURL, "err", err, "backoff", backoff)
			select {
			case <-c.ctx.Done():
				return
			case <-time.After(backoff):
			}
			if backoff < maxReconnectBackoff {
				backoff *= 2
			}
			continue
		}
		backoff = initialReconnectBackoff

		if ch := c.connectedCh(); ch != nil {
			select {
			case <-ch:
			case <-c.ctx.Done():
				return
			}
		}
	}
}

// Connect dials the WebSocket relay server, registers, and answers any X25519
// peer-auth challenge. One attempt; the run loop owns reconnection.
func (c *WSClient) Connect() error {
	dialer := websocket.Dialer{HandshakeTimeout: 10 * time.Second}
	conn, resp, err := dialer.DialContext(c.ctx, c.serverURL, nil)
	if resp != nil && resp.Body != nil {
		_ = resp.Body.Close()
	}
	if err != nil {
		return fmt.Errorf("ws relay dial %s: %w", c.serverURL, err)
	}

	// Send Register frame.
	regFrame := c.makeFrame(c.localId.ToUint64(), Register, []byte(c.authToken))
	_ = conn.SetWriteDeadline(time.Now().Add(wsRelayWriteWait))
	if err := conn.WriteMessage(websocket.BinaryMessage, regFrame); err != nil {
		_ = conn.Close()
		return fmt.Errorf("ws relay register: %w", err)
	}

	// Wait briefly for AuthChallenge and answer it if presented.
	_ = conn.SetReadDeadline(time.Now().Add(authChallengeWait))
	mt, raw, rErr := conn.ReadMessage()
	if rErr == nil && mt == websocket.BinaryMessage && len(raw) >= HeaderSize {
		if h, pErr := Unmarshal(raw[:HeaderSize]); pErr == nil && h.Cmd == AuthChallenge && len(raw[HeaderSize:]) == KeySize {
			var chal [KeySize]byte
			copy(chal[:], raw[HeaderSize:])
			proof, aErr := c.computeAuthResponse(chal)
			if aErr != nil {
				_ = conn.Close()
				return fmt.Errorf("ws relay auth response: %w", aErr)
			}
			respFrame := c.makeFrame(c.localId.ToUint64(), AuthResponse, proof[:])
			_ = conn.SetWriteDeadline(time.Now().Add(wsRelayWriteWait))
			if wErr := conn.WriteMessage(websocket.BinaryMessage, respFrame); wErr != nil {
				_ = conn.Close()
				return fmt.Errorf("ws relay write auth response: %w", wErr)
			}
		}
	}

	_ = conn.SetReadDeadline(time.Time{})
	conn.SetPingHandler(func(appData string) error {
		c.writeMu.Lock()
		err := conn.WriteControl(websocket.PongMessage, []byte(appData), time.Now().Add(wsRelayWriteWait))
		c.writeMu.Unlock()
		return err
	})

	c.mu.Lock()
	if c.closed.Load() {
		c.mu.Unlock()
		_ = conn.Close()
		return errors.New("ws relay: closed")
	}
	c.conn = conn
	c.connected = make(chan struct{})
	c.mu.Unlock()
	return nil
}

func (c *WSClient) connectedCh() chan struct{} {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.connected
}

func (c *WSClient) disconnectIfCurrent(stale *websocket.Conn) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.conn != stale {
		return
	}
	_ = stale.Close()
	c.conn = nil
	if c.connected != nil {
		close(c.connected)
		c.connected = nil
	}
}

func (c *WSClient) Send(_ context.Context, targetId uint64, relayType uint8, data []byte) error {
	c.mu.Lock()
	conn := c.conn
	c.mu.Unlock()
	if conn == nil {
		return errors.New("ws relay: disconnected")
	}

	totalLen := HeaderSize + len(data)
	var (
		frame []byte
		bp    *[]byte
	)
	if totalLen <= 2048 {
		bp = GetPayloadBuffer()
		frame = (*bp)[:totalLen]
		h := Header{
			Seq:        c.nextSeq(),
			PayloadLen: uint32(len(data)),
			Cmd:        relayType,
			ToID:       uint32(targetId),
		}
		h.MarshalInto(frame[:HeaderSize])
		copy(frame[HeaderSize:], data)
	} else {
		frame = c.makeFrame(targetId, relayType, data)
	}

	c.writeMu.Lock()
	_ = conn.SetWriteDeadline(time.Now().Add(wsRelayWriteWait))
	err := conn.WriteMessage(websocket.BinaryMessage, frame)
	c.writeMu.Unlock()

	if bp != nil {
		PutPayloadBuffer(bp)
	}
	if err != nil {
		c.disconnectIfCurrent(conn)
	}
	return err
}

func (c *WSClient) ReceiveFunc() wgconn.ReceiveFunc {
	var (
		lastToID uint64
		lastEP   *infra.RelayEndpoint
	)
	endpointFor := func(toID uint64) *infra.RelayEndpoint {
		if lastEP != nil && toID == lastToID {
			return lastEP
		}
		ep := &infra.RelayEndpoint{
			Addr:          infra.RelayFakeAddrPort(toID),
			RemoteId:      toID,
			TransportType: infra.Relay,
		}
		lastToID = toID
		lastEP = ep
		return ep
	}

	return func(packets [][]byte, sizes []int, eps []wgconn.Endpoint) (int, error) {
		for {
			if c.closed.Load() {
				return 0, errors.New("ws relay: closed")
			}

			c.mu.Lock()
			conn := c.conn
			c.mu.Unlock()

			if conn == nil {
				select {
				case <-c.ctx.Done():
					return 0, c.ctx.Err()
				case <-time.After(200 * time.Millisecond):
				}
				continue
			}

			mt, raw, rErr := conn.ReadMessage()
			if rErr != nil {
				if c.closed.Load() || c.ctx.Err() != nil {
					return 0, rErr
				}
				c.disconnectIfCurrent(conn)
				continue
			}
			if mt != websocket.BinaryMessage || len(raw) < HeaderSize {
				continue
			}

			header, pErr := Unmarshal(raw[:HeaderSize])
			if pErr != nil {
				continue
			}
			payload := raw[HeaderSize:]

			switch header.Cmd {
			case Forward:
				if len(payload) > len(packets[0]) {
					continue
				}
				copy(packets[0], payload)
				sizes[0] = len(payload)
				eps[0] = endpointFor(uint64(header.ToID))
				return 1, nil

			case Probe:
				buf := make([]byte, len(payload))
				copy(buf, payload)
				select {
				case c.probeCh <- &Task{SessionID: uint64(header.ToID), Data: buf}:
				default:
				}
			}
		}
	}
}

func (c *WSClient) Connected() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.conn != nil
}

func (c *WSClient) RemoteAddr() net.Addr {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.conn == nil {
		return nil
	}
	return c.conn.RemoteAddr()
}

func (c *WSClient) Close() error {
	c.closed.Store(true)
	c.cancel()
	c.mu.Lock()
	conn := c.conn
	c.conn = nil
	if c.connected != nil {
		close(c.connected)
		c.connected = nil
	}
	c.mu.Unlock()
	if conn != nil {
		return conn.Close()
	}
	return nil
}
