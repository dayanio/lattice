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

// Package ws implements Lattice's 443-friendly WebSocket signaling transport
// (Phase 3), providing an in-memory server EventBus hub and a reconnecting
// client that satisfies infra.SignalService.
package ws

import "time"

const (
	FrameSubscribe = "sub"
	FramePublish   = "pub"
	FrameMessage   = "msg"
	FrameRequest   = "req"
	FrameResponse  = "resp"
)

const (
	pingInterval = 25 * time.Second
	pongWait     = 75 * time.Second
	writeWait    = 10 * time.Second
	sendBufDepth = 256
)

// Frame is the JSON envelope exchanged over /ws/signal.
type Frame struct {
	Type    string `json:"type"`
	Subject string `json:"subject,omitempty"`
	ReplyID string `json:"reply_id,omitempty"`
	Data    []byte `json:"data,omitempty"`
	Error   string `json:"error,omitempty"`
}
