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
	"crypto/sha256"
	"crypto/subtle"
	"crypto/tls"
	"crypto/x509"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"strings"
)

// CertSHA256Fingerprint returns the lowercase hex SHA-256 fingerprint of the
// leaf certificate in tlsCfg, or empty string if no certificate is present.
func CertSHA256Fingerprint(tlsCfg *tls.Config) string {
	if tlsCfg == nil || len(tlsCfg.Certificates) == 0 || len(tlsCfg.Certificates[0].Certificate) == 0 {
		return ""
	}
	sum := sha256.Sum256(tlsCfg.Certificates[0].Certificate[0])
	return hex.EncodeToString(sum[:])
}

// extractURLQueryParam returns the value of key from a "host:port?k=v&..." string.
func extractURLQueryParam(rawURL, key string) string {
	_, query, ok := strings.Cut(rawURL, "?")
	if !ok {
		return ""
	}
	prefix := key + "="
	for _, kv := range strings.Split(query, "&") {
		if v, found := strings.CutPrefix(kv, prefix); found {
			return strings.TrimSpace(v)
		}
	}
	return ""
}

// buildQUICClientTLS constructs the TLS config for QUICClient:
//  1. If certSHA256 (from ?cert_sha256= or LATTICE_RELAY_CERT_SHA256) is set,
//     pins the server's leaf certificate SHA-256 fingerprint (ideal for self-signed
//     QUIC relays; rejects MITM certificates).
//  2. Else if caFile (from LATTICE_RELAY_CA_FILE) is set, verifies against that CA.
//  3. Else if strictTLS (LATTICE_RELAY_STRICT_TLS=1), verifies against system roots.
//  4. Otherwise preserves backwards-compatible self-signed relay connectivity.
func buildQUICClientTLS(certSHA256, caFile string, strictTLS bool) (*tls.Config, error) {
	cfg := &tls.Config{
		MinVersion: tls.VersionTLS13,
		NextProtos: []string{"relay"},
	}

	if certSHA256 != "" {
		normalized := strings.ToLower(strings.ReplaceAll(strings.TrimSpace(certSHA256), ":", ""))
		expected, err := hex.DecodeString(normalized)
		if err != nil || len(expected) != sha256.Size {
			return nil, fmt.Errorf("relay: invalid cert_sha256 fingerprint %q (want 64 hex chars)", certSHA256)
		}
		// Bypass CA/hostname validation so self-signed certs work, while enforcing
		// exact SHA-256 leaf certificate pinning via VerifyPeerCertificate.
		cfg.InsecureSkipVerify = true //nolint:gosec // verified via SHA-256 pin below
		cfg.VerifyPeerCertificate = func(rawCerts [][]byte, _ [][]*x509.Certificate) error {
			if len(rawCerts) == 0 {
				return errors.New("relay: server presented no TLS certificate")
			}
			got := sha256.Sum256(rawCerts[0])
			if subtle.ConstantTimeCompare(got[:], expected) != 1 {
				return fmt.Errorf("relay: TLS certificate fingerprint mismatch (got %s)", hex.EncodeToString(got[:]))
			}
			return nil
		}
		return cfg, nil
	}

	if caFile != "" {
		pemBytes, err := os.ReadFile(caFile)
		if err != nil {
			return nil, fmt.Errorf("relay: read CA file %s: %w", caFile, err)
		}
		pool := x509.NewCertPool()
		if !pool.AppendCertsFromPEM(pemBytes) {
			return nil, fmt.Errorf("relay: no valid certificates in CA file %s", caFile)
		}
		cfg.RootCAs = pool
		return cfg, nil
	}

	if strictTLS {
		return cfg, nil
	}

	cfg.InsecureSkipVerify = true //nolint:gosec // legacy self-signed relay compatibility when no pin/CA configured
	return cfg, nil
}
