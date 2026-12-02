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
	"bytes"
	"net"
	"runtime"
	"testing"

	"golang.zx2c4.com/wireguard/conn"
)

func TestDefaultBind_BatchSizeDarwinAndLinux(t *testing.T) {
	b := NewBind(&BindConfig{})
	if runtime.GOOS == "linux" || runtime.GOOS == "darwin" {
		if got := b.BatchSize(); got != conn.IdealBatchSize {
			t.Fatalf("BatchSize() = %d, want %d on %s", got, conn.IdealBatchSize, runtime.GOOS)
		}
	}
}

func TestDefaultBind_MakeReceiveIPv4_BatchesAndClosesCleanly(t *testing.T) {
	ch := make(chan PassThroughPacket, 8)
	b := NewBind(&BindConfig{PassThrough: ch})
	recv := b.makeReceiveIPv4()

	addr := &net.UDPAddr{IP: net.IPv4(198, 51, 100, 10), Port: 51820}
	for i := 0; i < 5; i++ {
		bp := passThroughBufPool.Get().(*[]byte)
		data := (*bp)[:4]
		data[0], data[1], data[2], data[3] = 4, 0, 0, byte(i)
		ch <- PassThroughPacket{Data: data, Addr: addr, poolBuf: bp}
	}
	close(ch)

	bufs := make([][]byte, 8)
	for i := range bufs {
		bufs[i] = make([]byte, 64)
	}
	sizes := make([]int, 8)
	eps := make([]conn.Endpoint, 8)

	// First call should drain all 5 queued packets in one batch without returning ErrClosed yet.
	n, err := recv(bufs, sizes, eps)
	if err != nil {
		t.Fatalf("first recv err = %v, want nil", err)
	}
	if n != 5 {
		t.Fatalf("first recv n = %d, want 5", n)
	}
	for i := 0; i < n; i++ {
		if sizes[i] != 4 {
			t.Fatalf("sizes[%d] = %d, want 4", i, sizes[i])
		}
		want := []byte{4, 0, 0, byte(i)}
		if !bytes.Equal(bufs[i][:sizes[i]], want) {
			t.Fatalf("bufs[%d] = %v, want %v", i, bufs[i][:sizes[i]], want)
		}
		if i > 0 && eps[i] != eps[0] {
			t.Fatalf("expected cached immutable endpoint reuse for same AddrPort")
		}
	}

	// Second call observes the closed channel and returns net.ErrClosed.
	n, err = recv(bufs, sizes, eps)
	if n != 0 || err != net.ErrClosed {
		t.Fatalf("second recv = (%d, %v), want (0, %v)", n, err, net.ErrClosed)
	}
}

func BenchmarkDefaultBindBatchReceive(b *testing.B) {
	const batch = 64
	ch := make(chan PassThroughPacket, batch)
	bind := NewBind(&BindConfig{PassThrough: ch})
	recv := bind.makeReceiveIPv4()

	addr := &net.UDPAddr{IP: net.IPv4(198, 51, 100, 10), Port: 51820}
	payload := make([]byte, 1280)
	payload[0] = 0x04

	bufs := make([][]byte, batch)
	for i := range bufs {
		bufs[i] = make([]byte, 2048)
	}
	sizes := make([]int, batch)
	eps := make([]conn.Endpoint, batch)

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		for j := 0; j < batch; j++ {
			bp := passThroughBufPool.Get().(*[]byte)
			data := (*bp)[:len(payload)]
			copy(data, payload)
			ch <- PassThroughPacket{Data: data, Addr: addr, poolBuf: bp}
		}
		n, err := recv(bufs, sizes, eps)
		if err != nil || n != batch {
			b.Fatalf("recv = (%d, %v), want (%d, nil)", n, err, batch)
		}
	}
}
