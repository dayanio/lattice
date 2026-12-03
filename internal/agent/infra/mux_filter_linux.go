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

//go:build linux

package infra

import (
	"errors"
	"net"

	"golang.org/x/net/ipv4"
	"golang.org/x/net/ipv6"
)

const linuxReadBatchSize = 64

// readLoopBatch uses Linux recvmmsg (ipv4/ipv6.PacketConn.ReadBatch) when
// realConn is a *net.UDPConn, returning true once the socket closes.
// Returns false for non-UDPConn PacketConns (e.g. test mocks) so the caller
// falls back to ReadFrom.
func (f *FilteringUDPMux) readLoopBatch() bool {
	udpConn, ok := f.realConn.(*net.UDPConn)
	if !ok {
		return false
	}

	isV6 := false
	if la, ok := udpConn.LocalAddr().(*net.UDPAddr); ok && la.IP != nil && la.IP.To4() == nil {
		isV6 = true
	}

	if isV6 {
		pc := ipv6.NewPacketConn(udpConn)
		msgs := make([]ipv6.Message, linuxReadBatchSize)
		for i := range msgs {
			msgs[i].Buffers = [][]byte{make([]byte, passThroughBufSize)}
		}
		for {
			n, err := pc.ReadBatch(msgs, 0)
			if n > 0 {
				for i := 0; i < n; i++ {
					f.dispatchPacket(msgs[i].Buffers[0][:msgs[i].N], msgs[i].Addr)
				}
			}
			if err != nil {
				if errors.Is(err, net.ErrClosed) {
					return true
				}
				continue
			}
		}
	}

	pc := ipv4.NewPacketConn(udpConn)
	msgs := make([]ipv4.Message, linuxReadBatchSize)
	for i := range msgs {
		msgs[i].Buffers = [][]byte{make([]byte, passThroughBufSize)}
	}
	for {
		n, err := pc.ReadBatch(msgs, 0)
		if n > 0 {
			for i := 0; i < n; i++ {
				f.dispatchPacket(msgs[i].Buffers[0][:msgs[i].N], msgs[i].Addr)
			}
		}
		if err != nil {
			if errors.Is(err, net.ErrClosed) {
				return true
			}
			continue
		}
	}
}
