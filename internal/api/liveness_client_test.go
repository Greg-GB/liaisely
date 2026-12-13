// SPDX-License-Identifier: AGPL-3.0-only

// liveness_client_test.go — the client half of the process liveness law
// (LIA-464): the one-shot REST client is UNREGISTERED (no
// X-Liaisely-Host / X-Liaisely-PID headers — a one-shot's own PID dies
// the moment the command returns, and probing it would reap the claim
// on the next tick); the long-lived-host client (the mcp host's
// constructor) registers its own host:pid.
package api_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"strconv"
	"testing"

	"github.com/Greg-GB/liaisely/internal/api"
)

func TestRemoteLivenessRegistration(t *testing.T) {
	var gotHost, gotPID string
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotHost = r.Header.Get("X-Liaisely-Host")
		gotPID = r.Header.Get("X-Liaisely-PID")
		w.Header().Set("Content-Type", "application/json")
		w.Write([]byte(`{"server":"t","items":[]}`))
	}))
	defer ts.Close()
	ctx := context.Background()

	// One-shot client: no liveness headers (unregistered).
	if _, err := api.NewRemote(ts.URL, "t", "a").Who(ctx); err != nil {
		t.Fatalf("who (one-shot): %v", err)
	}
	if gotHost != "" || gotPID != "" {
		t.Fatalf("one-shot client must not register: host=%q pid=%q", gotHost, gotPID)
	}

	// Long-lived host client: registers its own host:pid.
	if _, err := api.NewRemoteLiveness(ts.URL, "t", "a").Who(ctx); err != nil {
		t.Fatalf("who (liveness): %v", err)
	}
	wantHost, _ := os.Hostname()
	if gotHost != wantHost {
		t.Fatalf("liveness client host = %q, want %q", gotHost, wantHost)
	}
	if pid, err := strconv.Atoi(gotPID); err != nil || pid != os.Getpid() {
		t.Fatalf("liveness client pid = %q (%v), want %d", gotPID, err, os.Getpid())
	}
}
