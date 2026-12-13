// SPDX-License-Identifier: AGPL-3.0-only

// health_test.go — LIA-15: `liaisely health` reports the board's
// liveness + build identity. Remote mode probes the public /healthz
// (no token — the container liveness path); the version field is the
// server's stamped identity (the source commit, -dirty suffixed when
// the build was dirty). Local mode answers from the in-process engine:
// the binary you are running.
package cli_test

import (
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"regexp"
	"testing"

	"github.com/Greg-GB/liaisely/internal/model"
)

// Remote mode: the readout returns the server's ldflags-stamped identity,
// and it works with no token configured (env() strips LIAISELY_*).
func TestHealthRemote(t *testing.T) {
	const stamped = "deadbeef1234-dirty"
	var gotAuth, gotPath string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		gotAuth = r.Header.Get("Authorization")
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, `{"ok":true,"version":"`+stamped+`","seq":42,"uptime_s":7}`)
	}))
	defer srv.Close()

	var h model.Health
	runOK(t, map[string]string{"LIAISELY_URL": srv.URL}, &h, "health")
	if gotPath != "/healthz" {
		t.Fatalf("probed %q, want /healthz", gotPath)
	}
	if !h.OK || h.Version != stamped || h.Seq != 42 || h.UptimeS != 7 {
		t.Fatalf("health: %+v", h)
	}
	if gotAuth != "" {
		t.Fatalf("healthz is public: no token required, got auth %q", gotAuth)
	}
}

// Local mode: the readout is the running binary's own identity. The
// contract binary is a plain `go build` from this checkout, so it
// self-stamps from the VCS (the usability audit's item 8) — the stamp
// shape, or "dev" when this checkout has no VCS information at all.
func TestHealthLocal(t *testing.T) {
	db := filepath.Join(t.TempDir(), "health.db")
	runOK(t, nil, nil, "init", "--db", db)

	var h model.Health
	runOK(t, nil, &h, "health", "--db", db)
	if !h.OK {
		t.Fatalf("health: %+v", h)
	}
	// The contract binary is built by TestMain from this checkout: a
	// plain `go build` inside the repo self-stamps from the VCS (the
	// usability audit's item 8) — the identity is the stamp shape, or
	// "dev" when this checkout carries no VCS information at all.
	if h.Version != "dev" && !regexp.MustCompile(`^[0-9a-f]{12}(-dirty)?$`).MatchString(h.Version) {
		t.Fatalf("local identity %q: want the stamp shape or the \"dev\" fallback", h.Version)
	}
}
