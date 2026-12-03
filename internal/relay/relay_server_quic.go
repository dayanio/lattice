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
	"crypto/rand"
	"crypto/rsa"
	"crypto/subtle"
	"crypto/tls"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net"
	"time"

	internallog "github.com/alatticeio/lattice/internal/agent/log"

	"github.com/quic-go/quic-go"
)

// quicControlStream wraps a *quic.Stream and its parent *quic.Conn to implement Stream.
type quicControlStream struct {
	stream *quic.Stream
	conn   *quic.Conn
}

func (s *quicControlStream) Read(p []byte) (int, error) {
	return s.stream.Read(p)
}

func (s *quicControlStream) Write(p []byte) (int, error) {
	return s.stream.Write(p)
}

func (s *quicControlStream) Close() error {
	return s.conn.CloseWithError(0, "closed")
}

func (s *quicControlStream) RemoteAddr() net.Addr {
	return s.conn.RemoteAddr()
}

// QUICServer accepts QUIC connections and multiplexes Relay sessions.
type QUICServer struct {
	log             *internallog.Logger
	sessionMgr      *SessionManager
	authToken       string
	requirePeerAuth bool
	failLog         relayFailLimiter
}

// NewQUICServer creates a new QUICServer backed by the given SessionManager.
// An empty authToken disables Register authentication (legacy open relay);
// requirePeerAuth enables the X25519 challenge-response (ADR-0004).
func NewQUICServer(manager *SessionManager, authToken string, requirePeerAuth bool) *QUICServer {
	return &QUICServer{
		log:             internallog.GetLogger("relay-quic"),
		sessionMgr:      manager,
		authToken:       authToken,
		requirePeerAuth: requirePeerAuth,
	}
}

// Start listens for QUIC connections on addr using the provided TLS config.
func (s *QUICServer) Start(addr string, tlsCfg *tls.Config) error {
	quicCfg := &quic.Config{
		EnableDatagrams: true,
		MaxIdleTimeout:  90 * time.Second,
		KeepAlivePeriod: 25 * time.Second,
	}

	ln, err := quic.ListenAddr(addr, tlsCfg, quicCfg)
	if err != nil {
		return err
	}
	s.log.Info("QUIC Relay relay server listening", "addr", addr, "cert_sha256", CertSHA256Fingerprint(tlsCfg))

	for {
		conn, err := ln.Accept(context.Background())
		if err != nil {
			return err
		}
		go s.handleConn(conn)
	}
}

func (s *QUICServer) handleConn(conn *quic.Conn) {
	defer conn.CloseWithError(0, "session ended") //nolint:errcheck

	// Accept the control stream (first stream from the client).
	ctrl, err := conn.AcceptStream(context.Background())
	if err != nil {
		s.log.Error("failed to accept control stream", err)
		return
	}

	// Read the Register header.
	headBuf := make([]byte, HeaderSize)
	if _, err = io.ReadFull(ctrl, headBuf); err != nil {
		s.log.Error("failed to read Register header", err)
		return
	}

	h, err := Unmarshal(headBuf)
	if err != nil || h.Cmd != Register {
		s.log.Warn("expected Register command")
		return
	}

	// Drain the Register payload (auth token) before validating so the
	// control stream stays aligned; the size is capped before allocation.
	var regPayload []byte
	if h.PayloadLen > 0 {
		if h.PayloadLen > MaxRegisterPayload {
			s.log.Warn("register payload too large", "bytes", h.PayloadLen)
			return
		}
		regPayload = make([]byte, h.PayloadLen)
		if _, err = io.ReadFull(ctrl, regPayload); err != nil {
			s.log.Error("failed to read Register payload", err)
			return
		}
	}
	if s.authToken != "" && subtle.ConstantTimeCompare(regPayload, []byte(s.authToken)) != 1 {
		s.log.Warn("relay register rejected: bad or missing auth token")
		return
	}

	fromId := uint64(h.ToID)
	ctrlStream := &quicControlStream{stream: ctrl, conn: conn}

	// ── Per-peer auth (ADR-0004): X25519 challenge-response ─────────────
	// Lenient: register the session immediately (legacy semantics) and
	// opportunistically verify. Strict: nothing is registered until the
	// proof verifies; relayDatagrams only starts for verified sessions so
	// an unauthenticated connection cannot relay traffic.
	var sess *Session
	defer func() {
		if sess != nil {
			s.sessionMgr.Unregister(fromId, sess)
		}
	}()

	if !s.requirePeerAuth {
		sess = s.sessionMgr.RegisterQUIC(fromId, ctrlStream, conn)
	}

	var pending *relayChallenge
	if challengePub, ch, chErr := newChallenge(); chErr == nil {
		if err := sendFrame(ctrlStream, AuthChallenge, challengePub[:]); err == nil {
			pending = ch
		} else if s.requirePeerAuth {
			s.log.Error("failed to send auth challenge", err, "from", fromId)
			return
		}
	} else if s.requirePeerAuth {
		s.log.Error("failed to generate auth challenge", chErr)
		return
	}

	if s.requirePeerAuth {
		// Wait for the proof on the control stream (bounded wait).
		_ = ctrl.SetReadDeadline(time.Now().Add(10 * time.Second))
		verified, vErr := s.readAuthResponse(ctrl, fromId, pending)
		if vErr != nil {
			s.log.Warn("peer-auth failed, closing session", "from", fromId, "err", vErr)
			return
		}
		_ = ctrl.SetReadDeadline(time.Time{})
		if verified {
			sess = s.sessionMgr.RegisterQUICVerified(fromId, ctrlStream, conn)
			pending = nil // already proven; control stream serves keepalives only
		}
	}

	s.log.Info("QUIC session registered", "from", fromId)

	go s.relayDatagrams(conn, fromId)
	s.handleControlStream(ctrl, fromId, pending, sess)
}

// readAuthResponse reads the next control-stream frame and verifies it as
// the AuthResponse for the given challenge. Any other frame is a rejection
// (strict mode is only entered with requirePeerAuth on).
func (s *QUICServer) readAuthResponse(ctrl *quic.Stream, fromId uint64, pending *relayChallenge) (bool, error) {
	if pending == nil {
		return false, errors.New("no challenge in flight")
	}
	headBuf := make([]byte, HeaderSize)
	if _, err := io.ReadFull(ctrl, headBuf); err != nil {
		return false, err
	}
	h, err := Unmarshal(headBuf)
	if err != nil {
		return false, err
	}
	if h.Cmd != AuthResponse || h.PayloadLen > AuthResponsePayload {
		return false, fmt.Errorf("expected auth response, got cmd=%d len=%d", h.Cmd, h.PayloadLen)
	}
	payload := make([]byte, h.PayloadLen)
	if _, err := io.ReadFull(ctrl, payload); err != nil {
		return false, err
	}
	if vErr := pending.verifyResponse(uint32(fromId), payload); vErr != nil {
		return false, vErr
	}
	return true, nil
}

func (s *QUICServer) relayDatagrams(conn *quic.Conn, fromId uint64) {
	for {
		data, err := conn.ReceiveDatagram(context.Background())
		if err != nil {
			s.log.Debug("datagram receive ended", "from", fromId, "err", err)
			return
		}

		if len(data) < HeaderSize {
			s.log.Warn("datagram too short", "from", fromId, "len", len(data))
			continue
		}

		h, err := Unmarshal(data[:HeaderSize])
		if err != nil {
			s.log.Warn("invalid datagram header", "from", fromId, "err", err)
			continue
		}

		if h.Cmd != Forward && h.Cmd != Probe {
			s.log.Debug("ignoring non-data datagram", "cmd", h.Cmd)
			continue
		}

		if h.Cmd == Forward {
			stampSender(data, fromId)
		}
		if relayErr := s.sessionMgr.Relay(uint64(h.ToID), data); relayErr != nil {
			if s.failLog.allow(h.ToID, time.Now()) {
				s.log.Warn("datagram relay failed", "from", fromId, "to", h.ToID, "err", relayErr)
			}
		} else {
			s.log.Debug("datagram relayed", "from", fromId, "to", h.ToID)
		}
	}
}

// handleControlStream serves the control stream: keepalive frames, plus —
// in lenient mode — the opportunistic AuthResponse that upgrades an
// already-registered session to verified.
func (s *QUICServer) handleControlStream(ctrl *quic.Stream, fromId uint64, pending *relayChallenge, sess *Session) {
	headBuf := make([]byte, HeaderSize)
	for {
		_, err := io.ReadFull(ctrl, headBuf)
		if err != nil {
			s.log.Debug("control stream closed", "from", fromId)
			return
		}

		h, err := Unmarshal(headBuf)
		if err != nil {
			s.log.Warn("invalid control header", "from", fromId, "err", err)
			return
		}

		switch {
		case h.Cmd == AuthResponse && pending != nil:
			// Size-check before allocating (bounded by AuthResponsePayload).
			if h.PayloadLen > AuthResponsePayload {
				s.log.Warn("auth response too large", "from", fromId, "bytes", h.PayloadLen)
				return
			}
			payload := make([]byte, h.PayloadLen)
			if _, err := io.ReadFull(ctrl, payload); err != nil {
				return
			}
			if vErr := pending.verifyResponse(uint32(fromId), payload); vErr != nil {
				s.log.Warn("peer-auth failed, closing session", "from", fromId, "err", vErr)
				return
			}
			s.sessionMgr.MarkVerified(fromId, sess)
			pending = nil
			s.log.Info("peer-auth verified", "from", fromId)

		case h.Cmd == KeepAlive:
			s.log.Debug("keepalive received on control stream", "from", fromId)
			// Drain any payload so the next read starts on a frame boundary.
			if h.PayloadLen > 0 {
				if h.PayloadLen > MaxForwardPayload {
					s.log.Warn("keepalive payload too large, closing control stream", "from", fromId, "bytes", h.PayloadLen)
					return
				}
				if _, err := io.CopyN(io.Discard, ctrl, int64(h.PayloadLen)); err != nil {
					return
				}
			}
		}
	}
}

// GenerateSelfSignedTLS generates a self-signed RSA 2048 TLS certificate valid for 10 years.
func GenerateSelfSignedTLS() (*tls.Config, error) {
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		return nil, err
	}

	template := &x509.Certificate{
		SerialNumber: big.NewInt(1),
		NotBefore:    time.Now(),
		NotAfter:     time.Now().Add(10 * 365 * 24 * time.Hour),
	}

	certDER, err := x509.CreateCertificate(rand.Reader, template, template, &key.PublicKey, key)
	if err != nil {
		return nil, err
	}

	keyPEM := pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(key)})
	certPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: certDER})

	tlsCert, err := tls.X509KeyPair(certPEM, keyPEM)
	if err != nil {
		return nil, err
	}

	return &tls.Config{
		Certificates: []tls.Certificate{tlsCert},
		NextProtos:   []string{"relay"},
	}, nil
}
