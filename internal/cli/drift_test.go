// SPDX-License-Identifier: AGPL-3.0-only

// drift_test.go — the client-drift check, CLI wiring (M11, LIA-122):
// remote mode compares the client's stamp against the server's /healthz
// version once per session start. On mismatch it warns on stderr — never
// an error (a working client keeps working; the command still exits 0).
// Equal versions are silent.
package cli_test

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/Greg-GB/liaisely/internal/model"
)

// healthServer fakes a board server whose /healthz carries the given
// build stamp (the only surface the drift check and `health` need).
func healthServer(t *testing.T, stamp string) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, `{"ok":true,"version":"`+stamp+`","seq":1,"uptime_s":1}`)
	}))
}

// clientStamp is the contract binary's own build stamp: `version` prints
// "liaisely <stamp>" (the local-mode identity, self-stamped from the VCS
// by TestMain's plain go build — or "dev").
func clientStamp(t *testing.T) string {
	t.Helper()
	code, out, errOut := run(t, nil, "version")
	if code != 0 {
		t.Fatalf("version: exit %d: %s", code, errOut)
	}
	const prefix = "liaisely "
	s := strings.TrimSpace(string(out))
	if !strings.HasPrefix(s, prefix) {
		t.Fatalf("version output %q: want the 'liaisely <stamp>' shape", s)
	}
	return strings.TrimPrefix(s, prefix)
}

// TestDriftWarningRemote — the server carries a different build stamp:
// the command warns on stderr (naming both stamps and the fix) and still
// succeeds with exit 0 — drift warns, does not fail.
func TestDriftWarningRemote(t *testing.T) {
	const serverStamp = "server-drift-1"
	srv := healthServer(t, serverStamp)
	defer srv.Close()

	client := clientStamp(t)
	if client == serverStamp {
		t.Fatalf("test setup: the client stamp equals the fake server's stamp")
	}

	code, out, errOut := run(t, map[string]string{"LIAISELY_URL": srv.URL}, "health")
	if code != 0 {
		t.Fatalf("health: exit %d, want 0 (drift warns, does not fail)\nstderr: %s", code, errOut)
	}
	var h model.Health
	if err := json.Unmarshal(out, &h); err != nil {
		t.Fatalf("stdout is not Health JSON: %v\n%s", err, out)
	}
	if !h.OK || h.Version != serverStamp {
		t.Fatalf("health: %+v, want the server's stamp %q", h, serverStamp)
	}
	stderr := string(errOut)
	if !strings.Contains(stderr, "client drift") ||
		!strings.Contains(stderr, client) ||
		!strings.Contains(stderr, serverStamp) {
		t.Fatalf("stderr %q: want the drift warning naming both stamps (%q and %q)", stderr, client, serverStamp)
	}
}

// TestDriftSilentWhenMatch — the server carries the client's own stamp:
// no warning on stderr.
func TestDriftSilentWhenMatch(t *testing.T) {
	client := clientStamp(t)
	srv := healthServer(t, client)
	defer srv.Close()

	code, _, errOut := run(t, map[string]string{"LIAISELY_URL": srv.URL}, "health")
	if code != 0 {
		t.Fatalf("health: exit %d, want 0\nstderr: %s", code, errOut)
	}
	if strings.Contains(string(errOut), "client drift") {
		t.Fatalf("the stamps match: stderr %q carries a drift warning", errOut)
	}
}
