// SPDX-License-Identifier: AGPL-3.0-only

// drift_test.go — the client-drift check (M11, LIA-122): a local client
// binary can silently lag the deployed engine (the engine moves when its
// PRs merge; the build does not). Once per session start the client
// compares its stamp against the server's /healthz version; on mismatch
// it warns, and the call still succeeds. These tests pin both halves:
// the warning is emitted on a mismatch, and the client keeps working.
package api_test

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/Greg-GB/liaisely/internal/api"
)

// driftServer fakes a board server: /healthz carries the given build
// stamp, and /api/v1/boards serves an empty page so a real client call
// can prove the client still works after a drift warning.
func driftServer(t *testing.T, stamp string) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/healthz":
			io.WriteString(w, `{"ok":true,"version":"`+stamp+`","seq":1,"uptime_s":1}`)
		case "/api/v1/boards":
			io.WriteString(w, `{"items":[]}`)
		default:
			http.NotFound(w, r)
		}
	}))
}

// TestDriftCheckMismatch — the server's stamp differs from the client's:
// DriftCheck returns the server's stamp, the message names both stamps
// and the fix, and the client's call still succeeds — a working client
// keeps working.
func TestDriftCheckMismatch(t *testing.T) {
	const client = "client-stamp"
	srv := driftServer(t, "server-stamp")
	defer srv.Close()
	c := api.NewRemote(srv.URL, "", "drift-test")

	if got := api.DriftCheck(context.Background(), c, client); got != "server-stamp" {
		t.Fatalf("DriftCheck = %q, want the server's stamp", got)
	}
	msg := api.DriftMessage(client, "server-stamp")
	for _, want := range []string{client, "server-stamp", "rebuild the local client from the deployed base"} {
		if !strings.Contains(msg, want) {
			t.Fatalf("drift message %q: want it to name %q", msg, want)
		}
	}

	// The call still succeeds: drift warns, does not fail.
	boards, err := c.ListBoards(context.Background())
	if err != nil {
		t.Fatalf("ListBoards after the drift warning: %v", err)
	}
	if len(boards) != 0 {
		t.Fatalf("ListBoards = %v, want the empty page", boards)
	}
}

// TestDriftCheckMatch — the stamps are equal: silent.
func TestDriftCheckMatch(t *testing.T) {
	srv := driftServer(t, "same-stamp")
	defer srv.Close()
	c := api.NewRemote(srv.URL, "", "drift-test")
	if got := api.DriftCheck(context.Background(), c, "same-stamp"); got != "" {
		t.Fatalf("DriftCheck = %q, want silent (\"\") — the stamps match", got)
	}
}

// TestDriftCheckInconclusive — the server is unreachable, or reports no
// stamp: silent (no error, no warning). A broken server surfaces on the
// command's own call; a server that predates build identity has nothing
// to compare against.
func TestDriftCheckInconclusive(t *testing.T) {
	srv := driftServer(t, "server-stamp")
	c := api.NewRemote(srv.URL, "", "drift-test")
	srv.Close() // unreachable
	if got := api.DriftCheck(context.Background(), c, "client-stamp"); got != "" {
		t.Fatalf("unreachable server: DriftCheck = %q, want silent", got)
	}

	empty := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, `{"ok":true,"version":"","seq":1,"uptime_s":1}`)
	}))
	defer empty.Close()
	c2 := api.NewRemote(empty.URL, "", "drift-test")
	if got := api.DriftCheck(context.Background(), c2, "client-stamp"); got != "" {
		t.Fatalf("empty server stamp: DriftCheck = %q, want silent", got)
	}
}
