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
	"encoding/hex"
	"strings"
	"testing"
)

func TestBuildQUICClientTLS_CertSHA256Pin(t *testing.T) {
	srvTLS, err := GenerateSelfSignedTLS()
	if err != nil {
		t.Fatalf("GenerateSelfSignedTLS: %v", err)
	}
	fp := CertSHA256Fingerprint(srvTLS)
	if len(fp) != 64 {
		t.Fatalf("fingerprint length = %d, want 64", len(fp))
	}

	// Valid pin accepts the matching server leaf cert.
	cliTLS, err := buildQUICClientTLS(fp, "", false)
	if err != nil {
		t.Fatalf("buildQUICClientTLS valid pin: %v", err)
	}
	if err := cliTLS.VerifyPeerCertificate(srvTLS.Certificates[0].Certificate, nil); err != nil {
		t.Fatalf("expected matching cert to verify, got %v", err)
	}

	// Wrong pin rejects the server cert.
	wrongSum := sha256.Sum256([]byte("attacker-cert"))
	wrongTLS, err := buildQUICClientTLS(hex.EncodeToString(wrongSum[:]), "", false)
	if err != nil {
		t.Fatalf("buildQUICClientTLS wrong pin: %v", err)
	}
	if err := wrongTLS.VerifyPeerCertificate(srvTLS.Certificates[0].Certificate, nil); err == nil || !strings.Contains(err.Error(), "mismatch") {
		t.Fatalf("expected fingerprint mismatch error, got %v", err)
	}

	// Malformed pin fails fast.
	if _, err := buildQUICClientTLS("not-hex", "", false); err == nil {
		t.Fatal("expected error for invalid cert_sha256")
	}
}
