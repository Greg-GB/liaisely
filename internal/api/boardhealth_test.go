// SPDX-License-Identifier: AGPL-3.0-only

// boardhealth_test.go — the REST face of the board health probe
// (LIA-465, docs/engine-features.md): the route answers over a live
// server, an unknown board 404s, and the read is authenticated.
package api_test

import (
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Greg-GB/liaisely/internal/api"
	"github.com/Greg-GB/liaisely/internal/model"
)

func TestBoardHealthRoute(t *testing.T) {
	dir := t.TempDir()
	srv, err := api.New(api.Config{
		Database: filepath.Join(dir, "health.db"),
		Listen:   "127.0.0.1:0",
		Token:    itToken,
		Version:  "it",
		Agent:    itAgent,
	}, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatalf("api.New: %v", err)
	}
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(func() {
		ts.Close()
		if err := srv.Close(); err != nil {
			t.Errorf("close: %v", err)
		}
	})

	// A board first (an unknown board is a 404, not a verdict).
	reqBoard, _ := http.NewRequest(http.MethodPost, ts.URL+"/api/v1/boards",
		strings.NewReader(`{"name": "Health"}`))
	for k, v := range itHeaders(itAgent) {
		reqBoard.Header.Set(k, v)
	}
	resBoard, err := http.DefaultClient.Do(reqBoard)
	if err != nil {
		t.Fatalf("create board: %v", err)
	}
	st := resBoard.StatusCode
	defer resBoard.Body.Close()
	body, _ := io.ReadAll(resBoard.Body)
	if st != http.StatusCreated {
		t.Fatalf("create board: %d %s", st, body)
	}
	var board model.Board
	if err := json.Unmarshal(body, &board); err != nil {
		t.Fatalf("board: %v", err)
	}

	// The probe over REST: 200, verdict healthy, the five checks.
	req, _ := http.NewRequest(http.MethodGet, ts.URL+"/api/v1/boards/"+board.Key+"/health", nil)
	for k, v := range itHeaders(itAgent) {
		req.Header.Set(k, v)
	}
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("health GET: %v", err)
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(res.Body)
		t.Fatalf("health GET = %d: %s", res.StatusCode, body)
	}
	var rep model.HealthReport
	if err := json.NewDecoder(res.Body).Decode(&rep); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if rep.Board != board.Key {
		t.Fatalf("board = %q, want %q", rep.Board, board.Key)
	}
	if rep.Verdict != model.HealthVerdictHealthy {
		t.Fatalf("verdict = %q, want healthy (%+v)", rep.Verdict, rep.Checks)
	}
	if len(rep.Checks) != 6 {
		t.Fatalf("checks = %d, want 6", len(rep.Checks))
	}

	// Unknown board: 404.
	req404, _ := http.NewRequest(http.MethodGet, ts.URL+"/api/v1/boards/nope/health", nil)
	for k, v := range itHeaders(itAgent) {
		req404.Header.Set(k, v)
	}
	res404, err := http.DefaultClient.Do(req404)
	if err != nil {
		t.Fatalf("404 GET: %v", err)
	}
	res404.Body.Close()
	if res404.StatusCode != http.StatusNotFound {
		t.Fatalf("unknown board = %d, want 404", res404.StatusCode)
	}

	// No token: 401 (the read is authenticated; /healthz is the
	// unauthenticated liveness probe).
	req401, _ := http.NewRequest(http.MethodGet, ts.URL+"/api/v1/boards/"+board.Key+"/health", nil)
	res401, err := http.DefaultClient.Do(req401)
	if err != nil {
		t.Fatalf("401 GET: %v", err)
	}
	res401.Body.Close()
	if res401.StatusCode != http.StatusUnauthorized {
		t.Fatalf("no token = %d, want 401", res401.StatusCode)
	}
}

// TestBoardHealthRouteVersionLag — the version-lag check over REST:
// a serve whose build commit matches its deploy marker
// (LIAISELY_MAIN_REF, Config.MainRef) reads healthy; a serve built
// from a stale main reads degraded with the check named.
func TestBoardHealthRouteVersionLag(t *testing.T) {
	for _, tc := range []struct {
		name    string
		version string
		mainRef string
		verdict string
		detail  string
	}{
		{"matched", "4e1593d1a2b3", "4e1593d1a2b3", model.HealthVerdictHealthy, "is at main ref"},
		{"stale deploy", "4e1593d1a2b3", "c2967a648ef6", model.HealthVerdictDegraded, "lags main ref"},
		{"no marker", "4e1593d1a2b3", "", model.HealthVerdictHealthy, "no marker"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			srv, err := api.New(api.Config{
				Database: filepath.Join(dir, "health.db"),
				Listen:   "127.0.0.1:0",
				Token:    itToken,
				Version:  tc.version,
				MainRef:  tc.mainRef,
				Agent:    itAgent,
			}, slog.New(slog.NewTextHandler(io.Discard, nil)))
			if err != nil {
				t.Fatalf("api.New: %v", err)
			}
			ts := httptest.NewServer(srv.Handler())
			t.Cleanup(func() {
				ts.Close()
				if err := srv.Close(); err != nil {
					t.Errorf("close: %v", err)
				}
			})

			reqBoard, _ := http.NewRequest(http.MethodPost, ts.URL+"/api/v1/boards",
				strings.NewReader(`{"name": "Lag"}`))
			for k, v := range itHeaders(itAgent) {
				reqBoard.Header.Set(k, v)
			}
			resBoard, err := http.DefaultClient.Do(reqBoard)
			if err != nil {
				t.Fatalf("create board: %v", err)
			}
			st := resBoard.StatusCode
			defer resBoard.Body.Close()
			body, _ := io.ReadAll(resBoard.Body)
			if st != http.StatusCreated {
				t.Fatalf("create board: %d %s", st, body)
			}
			var board model.Board
			if err := json.Unmarshal(body, &board); err != nil {
				t.Fatalf("board: %v", err)
			}

			req, _ := http.NewRequest(http.MethodGet, ts.URL+"/api/v1/boards/"+board.Key+"/health", nil)
			for k, v := range itHeaders(itAgent) {
				req.Header.Set(k, v)
			}
			res, err := http.DefaultClient.Do(req)
			if err != nil {
				t.Fatalf("health GET: %v", err)
			}
			defer res.Body.Close()
			if res.StatusCode != http.StatusOK {
				b, _ := io.ReadAll(res.Body)
				t.Fatalf("health GET = %d: %s", res.StatusCode, b)
			}
			var rep model.HealthReport
			if err := json.NewDecoder(res.Body).Decode(&rep); err != nil {
				t.Fatalf("decode: %v", err)
			}
			if rep.Verdict != tc.verdict {
				t.Fatalf("verdict = %q, want %q (%+v)", rep.Verdict, tc.verdict, rep.Checks)
			}
			found := false
			for _, c := range rep.Checks {
				if c.Name == model.HealthCheckVersionLag {
					found = true
					if !strings.Contains(c.Detail, tc.detail) {
						t.Fatalf("version-lag detail = %q, want it to contain %q", c.Detail, tc.detail)
					}
				}
			}
			if !found {
				t.Fatalf("version-lag check missing from report %+v", rep.Checks)
			}
		})
	}
}
