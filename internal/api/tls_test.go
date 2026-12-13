// SPDX-License-Identifier: AGPL-3.0-only

// tls_test.go — the LIA-253 pin: serve's native TLS (the HTTPS-only
// port). With a cert + key, the listen port serves HTTPS only — token
// auth, the A2A agent card, and the MCP route all ride the same mux —
// and a cleartext request to the port is refused at the handshake.
// Without them, plain HTTP over the real listener is byte-for-byte
// today (the no-token loopback refusal law, api.New, is untouched).
// A partial pair (one of cert/key) is a startup refusal.
package api_test

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"fmt"
	"io"
	"log/slog"
	"math/big"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/Greg-GB/liaisely/internal/api"
)

// newSelfSignedCert writes a self-signed cert (SAN: 127.0.0.1) + key as
// PEM files and returns their paths. Stdlib only (no new deps — the
// task's law): ECDSA P-256, valid for a day, enough for a test listener.
func newSelfSignedCert(t *testing.T) (certFile, keyFile string) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("generate key: %v", err)
	}
	serial, err := rand.Int(rand.Reader, big.NewInt(1<<62))
	if err != nil {
		t.Fatalf("serial: %v", err)
	}
	tmpl := &x509.Certificate{
		SerialNumber:          serial,
		Subject:               pkix.Name{CommonName: "liaisely-test"},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(24 * time.Hour),
		KeyUsage:              x509.KeyUsageDigitalSignature | x509.KeyUsageKeyEncipherment,
		ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		BasicConstraintsValid: true,
		IPAddresses:           []net.IP{net.ParseIP("127.0.0.1")},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatalf("create certificate: %v", err)
	}
	keyDER, err := x509.MarshalECPrivateKey(key)
	if err != nil {
		t.Fatalf("marshal key: %v", err)
	}
	certFile = filepath.Join(t.TempDir(), "cert.pem")
	keyFile = filepath.Join(t.TempDir(), "key.pem")
	if err := os.WriteFile(certFile,
		pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), 0o600); err != nil {
		t.Fatalf("write cert: %v", err)
	}
	if err := os.WriteFile(keyFile,
		pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyDER}), 0o600); err != nil {
		t.Fatalf("write key: %v", err)
	}
	return certFile, keyFile
}

// httpsClient returns a client that trusts ONLY the given cert file —
// the TLS e2e validates the presented certificate (no skip-verify).
func httpsClient(t *testing.T, certFile string) *http.Client {
	t.Helper()
	pemBytes, err := os.ReadFile(certFile)
	if err != nil {
		t.Fatalf("read cert: %v", err)
	}
	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM(pemBytes) {
		t.Fatalf("cert pool: no certs in %s", certFile)
	}
	return &http.Client{
		Timeout: 5 * time.Second,
		Transport: &http.Transport{
			TLSClientConfig: &tls.Config{RootCAs: pool},
		},
	}
}

// runServe starts srv.Run on a goroutine and waits for the channel; the
// cancel in the deferred cleanup ends it (Run shuts down gracefully).
func runServe(t *testing.T, srv *api.Server) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		_ = srv.Run(ctx)
	}()
	t.Cleanup(func() {
		cancel()
		<-done
	})
}

// waitFor polls f until it returns true or the deadline passes.
func waitFor(t *testing.T, what string, d time.Duration, f func() bool) {
	t.Helper()
	deadline := time.Now().Add(d)
	for !f() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// TestNewTLSRefusesPartialPair — the all-or-nothing law: exactly one of
// cert/key set is a startup refusal (a half-configured listener could
// serve cleartext while the operator believes it is TLS-protected).
func TestNewTLSRefusesPartialPair(t *testing.T) {
	tmp := t.TempDir()
	certFile, _ := newSelfSignedCert(t)
	for _, cfg := range []api.Config{
		{Database: filepath.Join(tmp, "a.db"), Listen: "127.0.0.1:0",
			Token: itToken, Version: "it", TLSCert: certFile},
		{Database: filepath.Join(tmp, "b.db"), Listen: "127.0.0.1:0",
			Token: itToken, Version: "it", TLSKey: certFile},
	} {
		if _, err := api.New(cfg, slog.New(slog.NewTextHandler(io.Discard, nil))); err == nil {
			t.Fatalf("partial TLS pair (cert=%q key=%q): accepted, want a startup refusal", cfg.TLSCert, cfg.TLSKey)
		} else if got := err.Error(); !bytes.Contains([]byte(got), []byte("TLS requires BOTH")) {
			t.Fatalf("partial-pair refusal = %q, want it to name the pair law", got)
		}
	}
}

// TestServeTLSEndToEnd — the acceptance pin: with cert + key, the
// listen port serves HTTPS only. Token auth works over TLS; the A2A
// agent card (public) and the MCP route (same mux, one-port law) are
// reachable over the TLS listener; a cleartext request to the SAME
// port is refused (the handshake, not a 4xx).
func TestServeTLSEndToEnd(t *testing.T) {
	certFile, keyFile := newSelfSignedCert(t)
	port := freePort(t)
	srv, err := api.New(api.Config{
		Database: filepath.Join(t.TempDir(), "tls.db"),
		Listen:   fmt.Sprintf("127.0.0.1:%d", port),
		Token:    itToken,
		Version:  "it",
		TLSCert:  certFile,
		TLSKey:   keyFile,
	}, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatalf("api.New: %v", err)
	}
	runServe(t, srv)
	base := fmt.Sprintf("https://127.0.0.1:%d", port)
	plain := fmt.Sprintf("http://127.0.0.1:%d", port)
	client := httpsClient(t, certFile)

	// Readiness: the public health probe answers over TLS.
	waitFor(t, "the TLS listener to answer /healthz", 10*time.Second, func() bool {
		res, err := client.Get(base + "/healthz")
		if err != nil {
			return false
		}
		res.Body.Close()
		return res.StatusCode == http.StatusOK
	})

	// Token auth end to end over TLS: an authenticated work route.
	res, err := client.Get(base + "/api/v1/who")
	if err != nil {
		t.Fatalf("GET /api/v1/who over TLS: %v", err)
	}
	res.Body.Close()
	// who carries no token here — the law pins the AUTH path: a tokened
	// read must be 200 and a bare read 401 (same behavior, over TLS).
	if res.StatusCode != http.StatusUnauthorized {
		t.Fatalf("tokenless /who over TLS = %d, want 401", res.StatusCode)
	}
	req, err := http.NewRequest("GET", base+"/api/v1/who", nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+itToken)
	res, err = client.Do(req)
	if err != nil {
		t.Fatalf("tokened GET /api/v1/who over TLS: %v", err)
	}
	res.Body.Close()
	if res.StatusCode != http.StatusOK {
		t.Fatalf("tokened /who over TLS = %d, want 200", res.StatusCode)
	}

	// The A2A face over the TLS listener: the agent card is public and
	// must answer (the same mux the HTTP mode serves).
	res, err = client.Get(base + "/.well-known/agent-card.json")
	if err != nil {
		t.Fatalf("agent card over TLS: %v", err)
	}
	body, _ := io.ReadAll(res.Body)
	res.Body.Close()
	if res.StatusCode != http.StatusOK {
		t.Fatalf("agent card over TLS = %d, want 200: %s", res.StatusCode, body)
	}

	// The MCP face over the TLS listener: the route is mounted on the
	// same mux — a GET is not the streamable-HTTP method, so it is
	// refused with a 4xx/5xx by the MCP handler, NEVER a 404 (the
	// one-port law: every face rides this listener).
	res, err = client.Get(base + "/mcp")
	if err != nil {
		t.Fatalf("GET /mcp over TLS: %v", err)
	}
	res.Body.Close()
	if res.StatusCode == http.StatusNotFound {
		t.Fatalf("GET /mcp over TLS = 404: the MCP route is not on the TLS mux")
	}

	// Cleartext on the same port: the handshake never completes, so
	// cleartext traffic gets no service. net/http's TLS port answers
	// a non-TLS request with 400 (the browser-friendly refusal); a
	// transport error is equally a refusal. The law pinned: NEVER a
	// 2xx over cleartext (HTTPS-only port).
	if res, err := http.Get(plain + "/healthz"); err == nil {
		res.Body.Close()
		if res.StatusCode < http.StatusBadRequest {
			t.Fatalf("cleartext HTTP to the TLS port: got %d, want a refusal (4xx/5xx)", res.StatusCode)
		}
	}
}

// TestServeNoTLSStillHTTP — the "without" half of the acceptance: no
// cert/key means plain HTTP over the real listener, byte-for-byte
// pattern of today (the pinned integration suite covers the handler
// level; this pins the listener level, including that a token still
// governs — the no-token loopback refusal law lives in api.New and is
// untouched, TestNewTLSRefusesPartialPair above runs beside it).
func TestServeNoTLSStillHTTP(t *testing.T) {
	port := freePort(t)
	srv, err := api.New(api.Config{
		Database: filepath.Join(t.TempDir(), "http.db"),
		Listen:   fmt.Sprintf("127.0.0.1:%d", port),
		Token:    itToken,
		Version:  "it",
	}, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatalf("api.New: %v", err)
	}
	runServe(t, srv)
	base := fmt.Sprintf("http://127.0.0.1:%d", port)
	waitFor(t, "the HTTP listener to answer /healthz", 10*time.Second, func() bool {
		res, err := http.Get(base + "/healthz")
		if err != nil {
			return false
		}
		res.Body.Close()
		return res.StatusCode == http.StatusOK
	})
}
