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
	"bytes"
	"context"
	"encoding/json"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/alatticeio/lattice/internal/agent/infra"
	"github.com/alatticeio/lattice/internal/signal"
	wgconn "golang.zx2c4.com/wireguard/conn"
	"golang.zx2c4.com/wireguard/wgctrl/wgtypes"
)

func TestWSRelay_ForwardAndProbeWithPeerAuth(t *testing.T) {
	mgr := NewSessionManager()
	wsSrv := NewWSServer(mgr, "secret-token", true)
	ts := httptest.NewServer(wsSrv)
	defer ts.Close()

	wsURL := "ws" + strings.TrimPrefix(ts.URL, "http") + "?token=secret-token"

	keyA, err := wgtypes.GeneratePrivateKey()
	if err != nil {
		t.Fatalf("gen keyA: %v", err)
	}
	keyB, err := wgtypes.GeneratePrivateKey()
	if err != nil {
		t.Fatalf("gen keyB: %v", err)
	}
	idA := infra.FromKey(keyA.PublicKey())
	idB := infra.FromKey(keyB.PublicKey())

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	gotProbe := make(chan *signal.SignalPacket, 1)
	cA, err := NewWSClient(ctx, idA, wsURL, keyA, func(_ context.Context, _ infra.PeerID, _ *signal.SignalPacket) error {
		return nil
	})
	if err != nil {
		t.Fatalf("NewWSClient A: %v", err)
	}
	defer func() { _ = cA.Close() }()

	cB, err := NewWSClient(ctx, idB, wsURL, keyB, func(_ context.Context, _ infra.PeerID, pkt *signal.SignalPacket) error {
		gotProbe <- pkt
		return nil
	})
	if err != nil {
		t.Fatalf("NewWSClient B: %v", err)
	}
	defer func() { _ = cB.Close() }()

	// Wait until both clients are connected & peer-auth verified on the server.
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if cA.Connected() && cB.Connected() && mgr.Get(idA.ToUint64()) != nil && mgr.Get(idB.ToUint64()) != nil {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if !cA.Connected() || !cB.Connected() {
		t.Fatal("WS relay clients did not connect in time")
	}

	// 1. Test Forward (WireGuard packet) from A -> B.
	recvFn := cB.ReceiveFunc()
	gotWG := make(chan []byte, 1)
	go func() {
		bufs := [][]byte{make([]byte, 2048)}
		sizes := []int{0}
		eps := make([]wgconn.Endpoint, 1)
		for {
			n, rErr := recvFn(bufs, sizes, eps)
			if rErr != nil {
				return
			}
			if n == 1 {
				out := make([]byte, sizes[0])
				copy(out, bufs[0][:sizes[0]])
				select {
				case gotWG <- out:
				default:
				}
			}
		}
	}()

	wgPayload := []byte{0x04, 0x00, 0x00, 0x00, 0xde, 0xad, 0xbe, 0xef}
	if err := cA.Send(ctx, idB.ToUint64(), Forward, wgPayload); err != nil {
		t.Fatalf("cA.Send Forward: %v", err)
	}

	select {
	case got := <-gotWG:
		if !bytes.Equal(got, wgPayload) {
			t.Fatalf("forwarded payload = %x, want %x", got, wgPayload)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for forwarded WG packet over WS relay")
	}

	// 2. Test Probe packet from A -> B.
	probePkt, _ := json.Marshal(&signal.SignalPacket{
		SenderID: idA.ToUint64(),
		Type:     signal.PacketType_HANDSHAKE_SYN,
	})
	if err := cA.Send(ctx, idB.ToUint64(), Probe, probePkt); err != nil {
		t.Fatalf("cA.Send Probe: %v", err)
	}

	select {
	case p := <-gotProbe:
		if p.Type != signal.PacketType_HANDSHAKE_SYN {
			t.Fatalf("probe type = %v, want HANDSHAKE_SYN", p.Type)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for probe packet over WS relay")
	}
}
