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

package agent

import "testing"

func TestResolveRelayURL(t *testing.T) {
	for name, tc := range map[string]struct{ override, advertised, want string }{
		"advertised used when no override":        {"", "relay.example:6266?token=a%2Bb", "relay.example:6266?token=a%2Bb"},
		"override inherits advertised token":      {"172.17.0.1:6266", "relay.example:6266?token=a%2Bb", "172.17.0.1:6266?token=a%2Bb"},
		"override keeps its own token":            {"172.17.0.1:6266?token=own", "relay.example:6266?token=adv", "172.17.0.1:6266?token=own"},
		"override without any advertised token":   {"172.17.0.1:6266", "relay.example:6266", "172.17.0.1:6266"},
		"override with no advertised url at all":  {"172.17.0.1:6266", "", "172.17.0.1:6266"},
		"nothing configured":                      {"", "", ""},
		"token found among other advertised keys": {"h:1", "r:2?x=y&token=t1&z=w", "h:1?token=t1"},
		// relay-url is also the relay server's *listen* address; agent configs
		// written from server defaults carry ":6266", which is not dialable
		// and must not shadow the relay the control plane advertises.
		"listen-style override is ignored":          {":6266", "relay.example:6266?token=t", "relay.example:6266?token=t"},
		"wildcard v4 override is ignored":           {"0.0.0.0:6266", "relay.example:6266?token=t", "relay.example:6266?token=t"},
		"wildcard v6 override is ignored":           {"[::]:6266", "relay.example:6266?token=t", "relay.example:6266?token=t"},
		"listen-style kept when nothing advertised": {":6266", "", ":6266"},
	} {
		if got := resolveRelayURL(tc.override, tc.advertised); got != tc.want {
			t.Errorf("%s: resolveRelayURL(%q, %q) = %q, want %q", name, tc.override, tc.advertised, got, tc.want)
		}
	}
}

func TestResolveRelayURLWithFallback(t *testing.T) {
	for name, tc := range map[string]struct{ override, advertised, wsFallback, serverURL, want string }{
		"empty advertised falls back to ws_relay_url": {
			"", "", "wss://lattice.example.com/ws/relay", "https://lattice.example.com",
			"wss://lattice.example.com/ws/relay",
		},
		"remote server with loopback advertised falls back to ws_relay_url and inherits token": {
			"", "127.0.0.1:6266?token=sec", "wss://lattice.example.com/ws/relay", "https://lattice.example.com",
			"wss://lattice.example.com/ws/relay?token=sec",
		},
		"local server keeps loopback advertised": {
			"", "127.0.0.1:6266", "ws://127.0.0.1:8080/ws/relay", "http://127.0.0.1:8080",
			"127.0.0.1:6266",
		},
		"public advertised tcp relay is kept": {
			"", "relay.example.com:6266", "wss://lattice.example.com/ws/relay", "https://lattice.example.com",
			"relay.example.com:6266",
		},
		"explicit override always wins": {
			"127.0.0.1:6266", "127.0.0.1:6266", "wss://lattice.example.com/ws/relay", "https://lattice.example.com",
			"127.0.0.1:6266",
		},
	} {
		if got := resolveRelayURLWithFallback(tc.override, tc.advertised, tc.wsFallback, tc.serverURL); got != tc.want {
			t.Errorf("%s: got %q, want %q", name, got, tc.want)
		}
	}
}
