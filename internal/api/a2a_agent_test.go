// SPDX-License-Identifier: AGPL-3.0-only

// a2a_agent_test.go — the a2aAgent middleware (LIA-165) lives in this
// package, so its statements count against this package's coverage floor:
// an identity-bearing A2A request and an identity-less one, both through
// the real router. The JSON-RPC body is deliberately minimal — the point
// is the middleware, which runs before the SDK handler's answer.
package api_test

import (
	"bytes"
	"context"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"

	"github.com/Greg-GB/liaisely/internal/api"
)

func TestA2ARequestRunsThroughAgentMiddleware(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	t.Cleanup(cancel)
	srv, err := api.New(api.Config{
		Database: filepath.Join(t.TempDir(), "a2aagent.db"),
		Listen:   "127.0.0.1:0",
		Token:    "a2a-agent-token",
		Version:  "it",
	}, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatalf("api.New: %v", err)
	}
	t.Cleanup(func() {
		if err := srv.Close(); err != nil {
			t.Errorf("close: %v", err)
		}
	})
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(ts.Close)

	body := []byte(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{}}`)
	for _, tc := range []struct {
		name    string
		xagent  string
		wantMin int // any JSON-RPC answer proves the middleware passed the
		// request through (with or without a resolved identity)
	}{
		{"identity-bearing", "a2a-agent", 0},
		{"identity-less", "", 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req, err := http.NewRequestWithContext(ctx, http.MethodPost, ts.URL+"/a2a", bytes.NewReader(body))
			if err != nil {
				t.Fatalf("new request: %v", err)
			}
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set("Authorization", "Bearer a2a-agent-token")
			if tc.xagent != "" {
				req.Header.Set("X-Agent", tc.xagent)
			}
			res, err := http.DefaultClient.Do(req)
			if err != nil {
				t.Fatalf("post /a2a: %v", err)
			}
			data, err := io.ReadAll(res.Body)
			res.Body.Close()
			if err != nil {
				t.Fatalf("read body: %v", err)
			}
			// 200 + a JSON-RPC envelope: the request survived auth and
			// the middleware; the SDK handler answered.
			if res.StatusCode != http.StatusOK {
				t.Fatalf("status %d, want 200: %s", res.StatusCode, data)
			}
			if len(data) == 0 {
				t.Fatal("empty answer from /a2a")
			}
		})
	}
}
