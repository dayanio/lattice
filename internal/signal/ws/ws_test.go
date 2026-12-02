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
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/alatticeio/lattice/internal/agent/infra"
	"github.com/alatticeio/lattice/internal/signal"
)

func wsURLFor(ts *httptest.Server) string {
	return "ws" + strings.TrimPrefix(ts.URL, "http")
}

func TestWS_PeerToPeerSignalAndPublish(t *testing.T) {
	hub := NewHub()
	ts := httptest.NewServer(hub)
	defer ts.Close()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	c1, err := NewClient(ctx, wsURLFor(ts), "")
	if err != nil {
		t.Fatalf("dial c1: %v", err)
	}
	defer c1.Close()

	c2, err := NewClient(ctx, wsURLFor(ts), "")
	if err != nil {
		t.Fatalf("dial c2: %v", err)
	}
	defer c2.Close()

	peerA := infra.FromUint64(101)
	peerB := infra.FromUint64(202)

	gotSig := make(chan *signal.SignalPacket, 1)
	if err := c2.Subscribe("lattice.signals.peers."+peerB.String(), func(_ context.Context, remoteId infra.PeerID, pkt *signal.SignalPacket) error {
		if remoteId != peerA {
			t.Errorf("remoteId = %v, want %v", remoteId, peerA)
		}
		gotSig <- pkt
		return nil
	}); err != nil {
		t.Fatalf("subscribe: %v", err)
	}

	gotNetmap := make(chan struct{}, 1)
	if err := c2.SubscribeRaw("lattice.netmap.peer-b", func() {
		gotNetmap <- struct{}{}
	}); err != nil {
		t.Fatalf("subscribe raw: %v", err)
	}

	gotCast := make(chan string, 1)
	if err := c2.SubscribeRawPayload("lattice.cast.peer-b.cmd", func(payload []byte) {
		gotCast <- string(payload)
	}); err != nil {
		t.Fatalf("subscribe raw payload: %v", err)
	}

	// Give the hub a brief moment to process the sub frames.
	time.Sleep(30 * time.Millisecond)

	pkt := &signal.SignalPacket{
		SenderID: peerA.ToUint64(),
		Type:     signal.PacketType_HANDSHAKE_SYN,
	}
	raw, _ := json.Marshal(pkt)
	if err := c1.Send(ctx, peerB, raw); err != nil {
		t.Fatalf("c1.Send: %v", err)
	}
	if err := hub.Publish(ctx, "lattice.netmap.peer-b", nil); err != nil {
		t.Fatalf("hub.Publish netmap: %v", err)
	}
	if err := hub.Publish(ctx, "lattice.cast.peer-b.cmd", []byte(`{"op":"play"}`)); err != nil {
		t.Fatalf("hub.Publish cast: %v", err)
	}

	select {
	case p := <-gotSig:
		if p.Type != signal.PacketType_HANDSHAKE_SYN {
			t.Fatalf("packet type = %v, want HANDSHAKE_SYN", p.Type)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for peer-to-peer signal")
	}

	select {
	case <-gotNetmap:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for netmap notification")
	}

	select {
	case cmd := <-gotCast:
		if cmd != `{"op":"play"}` {
			t.Fatalf("cast payload = %q, want play json", cmd)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for cast payload")
	}
}

func TestWS_RequestReplyRPC(t *testing.T) {
	hub := NewHub()
	hub.Service("lattice.mgmt.echo", "q", func(data []byte) ([]byte, error) {
		if string(data) == "fail" {
			return nil, errors.New("boom")
		}
		return append([]byte("ok:"), data...), nil
	})

	ts := httptest.NewServer(hub)
	defer ts.Close()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	c, err := NewClient(ctx, wsURLFor(ts), "test-token")
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	defer c.Close()

	resp, err := c.Request(ctx, "lattice.mgmt", "echo", []byte("hello"))
	if err != nil {
		t.Fatalf("Request ok: %v", err)
	}
	if string(resp) != "ok:hello" {
		t.Fatalf("resp = %q, want ok:hello", string(resp))
	}

	if _, err := c.Request(ctx, "lattice.mgmt", "echo", []byte("fail")); err == nil || !strings.Contains(err.Error(), "boom") {
		t.Fatalf("expected boom error, got %v", err)
	}
}

func TestWS_ReconnectReplaysSubscriptions(t *testing.T) {
	hub := NewHub()
	ts := httptest.NewServer(hub)
	defer ts.Close()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	c, err := NewClient(ctx, wsURLFor(ts), "")
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	defer c.Close()

	reconnected := make(chan struct{}, 1)
	c.SetReconnectedHandler(func() {
		select {
		case reconnected <- struct{}{}:
		default:
		}
	})

	got := make(chan string, 1)
	if err := c.SubscribeRawPayload("lattice.test.replay", func(payload []byte) {
		got <- string(payload)
	}); err != nil {
		t.Fatalf("subscribe: %v", err)
	}

	// Force-close the underlying socket to simulate a transient network drop.
	c.mu.RLock()
	conn := c.conn
	c.mu.RUnlock()
	_ = conn.Close()

	select {
	case <-reconnected:
	case <-time.After(4 * time.Second):
		t.Fatal("timed out waiting for reconnect callback")
	}

	// Give the hub a brief moment to register the replayed subscription.
	time.Sleep(30 * time.Millisecond)

	if err := hub.Publish(ctx, "lattice.test.replay", []byte("after-reconnect")); err != nil {
		t.Fatalf("publish after reconnect: %v", err)
	}

	select {
	case msg := <-got:
		if msg != "after-reconnect" {
			t.Fatalf("got = %q, want after-reconnect", msg)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for message on replayed subscription")
	}
}
