// SPDX-License-Identifier: AGPL-3.0-only

// tls_test.go — the LIA-253 CLI pin, the real binary (the process
// surface is the contract): serve's TLS flags. A partial pair (exactly
// one of --tls-cert/--tls-key) is a startup refusal — a half-configured
// listener must not fall back to plain HTTP — exit 1, the canonical
// envelope naming the pair law. (The full TLS e2e — https + token auth
// on the port, cleartext refused, A2A/MCP on the same listener — is
// pinned at the Run level: internal/api/tls_test.go.)
package cli_test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestServeTLSPartialPairRefused(t *testing.T) {
	tmp := t.TempDir()
	db := filepath.Join(tmp, "board.db")
	cert := filepath.Join(tmp, "cert.pem")
	key := filepath.Join(tmp, "key.pem")
	os.WriteFile(cert, []byte("not-read: the pair check precedes the file reads"), 0o600)
	os.WriteFile(key, []byte("not-read"), 0o600)

	// Partial pair, cert without a key.
	code, _, stderr := run(t, nil, "serve", "--db", db,
		"--listen", "127.0.0.1:0", "--token", "t",
		"--tls-cert", cert)
	if code == 0 {
		t.Fatalf("serve with a partial TLS pair: exit 0, want a refusal")
	}
	if !strings.Contains(string(stderr), "TLS requires BOTH") {
		t.Fatalf("partial-pair serve: stderr must name the pair law: %s", stderr)
	}

	// The mirror: key without a cert.
	code, _, stderr = run(t, nil, "serve", "--db", db,
		"--listen", "127.0.0.1:0", "--token", "t",
		"--tls-key", key)
	if code == 0 {
		t.Fatalf("serve with a partial TLS pair (key only): exit 0, want a refusal")
	}
	if !strings.Contains(string(stderr), "TLS requires BOTH") {
		t.Fatalf("partial-pair serve (key only): stderr must name the pair law: %s", stderr)
	}
}
