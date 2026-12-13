// SPDX-License-Identifier: AGPL-3.0-only

// me_test.go — the signed-in identity route (M13, LIA-387): every
// token class the page's header chip renders — the shared token
// (X-Agent honored), the personal agent token (identity locked),
// the operator token (the human authority), the mode B account token,
// and the tokenless server (the open class).
package api_test

import (
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"

	"github.com/Greg-GB/liaisely/internal/api"
)

type meRes struct {
	Agent string `json:"agent"`
	Kind  string `json:"kind"`
}

func meOf(t *testing.T, data []byte) meRes {
	t.Helper()
	var m meRes
	if err := json.Unmarshal(data, &m); err != nil {
		t.Fatalf("/me body is not {agent, kind}: %v (%s)", err, data)
	}
	return m
}

// TestMeShared — the shared token honors X-Agent; kind is the shared class.
func TestMeShared(t *testing.T) {
	e := newItEnv(t)
	defer e.srv.Close()
	st, data := e.do(t, "GET", "/api/v1/me", itHeaders("alice"), nil)
	if st != http.StatusOK {
		t.Fatalf("GET /me (shared): status = %d, want 200: %s", st, data)
	}
	if m := meOf(t, data); m.Agent != "alice" || m.Kind != "shared" {
		t.Fatalf("me = %+v, want {alice shared}", m)
	}
}

// TestMePersonal — a personal token locks the identity; X-Agent is ignored.
func TestMePersonal(t *testing.T) {
	e := newItEnv(t)
	defer e.srv.Close()
	st, data := e.do(t, "POST", "/api/v1/agents/w1/token", itHeaders("setup"), nil)
	if st != http.StatusCreated {
		t.Fatalf("POST token: status = %d, want 201: %s", st, data)
	}
	var tr struct {
		Token string `json:"token"`
	}
	if err := json.Unmarshal(data, &tr); err != nil || tr.Token == "" {
		t.Fatalf("POST token: no token in the response: %s", data)
	}
	st, data = e.do(t, "GET", "/api/v1/me", mbHeaders(tr.Token, "imposter"), nil)
	if st != http.StatusOK {
		t.Fatalf("GET /me (personal): status = %d, want 200: %s", st, data)
	}
	if m := meOf(t, data); m.Agent != "w1" || m.Kind != "agent" {
		t.Fatalf("me = %+v, want {w1 agent} (X-Agent must be ignored)", m)
	}
}

// TestMeOperator — the operator's personal token carries the operator kind.
func TestMeOperator(t *testing.T) {
	e := newItEnv(t)
	defer e.srv.Close()
	st, data := e.do(t, "POST", "/api/v1/agents/boss/token?kind=operator", itHeaders("setup"), nil)
	if st != http.StatusCreated {
		t.Fatalf("POST token (operator): status = %d, want 201: %s", st, data)
	}
	var tr struct {
		Token string `json:"token"`
		Kind  string `json:"kind"`
	}
	if err := json.Unmarshal(data, &tr); err != nil || tr.Token == "" {
		t.Fatalf("POST token (operator): no token in the response: %s", data)
	}
	st, data = e.do(t, "GET", "/api/v1/me", mbHeaders(tr.Token, "imposter"), nil)
	if st != http.StatusOK {
		t.Fatalf("GET /me (operator): status = %d, want 200: %s", st, data)
	}
	if m := meOf(t, data); m.Agent != "boss" || m.Kind != "operator" {
		t.Fatalf("me = %+v, want {boss operator}", m)
	}
}

// TestMeAccount — the mode B account token carries the account kind.
func TestMeAccount(t *testing.T) {
	e := newItEnv(t)
	defer e.srv.Close()
	st, data := e.do(t, "POST", "/api/v1/accounts", itHeaders("setup"), []byte(`{"name":"alice"}`))
	if st != http.StatusCreated {
		t.Fatalf("POST account: status = %d, want 201: %s", st, data)
	}
	var ar struct {
		Token string `json:"token"`
	}
	if err := json.Unmarshal(data, &ar); err != nil || ar.Token == "" {
		t.Fatalf("POST account: no token in the response: %s", data)
	}
	st, data = e.do(t, "GET", "/api/v1/me", mbHeaders(ar.Token, "imposter"), nil)
	if st != http.StatusOK {
		t.Fatalf("GET /me (account): status = %d, want 200: %s", st, data)
	}
	if m := meOf(t, data); m.Agent != "alice" || m.Kind != "account" {
		t.Fatalf("me = %+v, want {alice account}", m)
	}
}

// TestMeRequiresAuth — no token: the canonical 401.
func TestMeRequiresAuth(t *testing.T) {
	e := newItEnv(t)
	defer e.srv.Close()
	st, _ := e.do(t, "GET", "/api/v1/me", nil, nil)
	if st != http.StatusUnauthorized {
		t.Fatalf("GET /me (no token): status = %d, want 401", st)
	}
}

// TestMeOpenServer — a tokenless server: the open class (no credential,
// no lock; the identity is whatever X-Agent says).
func TestMeOpenServer(t *testing.T) {
	srv, err := api.New(api.Config{
		RateLimit: &api.RateLimit{Capacity: 1_000_000, RefillPerMin: 1_000_000,
			TokenCapacity: 1_000_000, TokenRefillPerMin: 1_000_000},
		Database: filepath.Join(t.TempDir(), "me.db"),
		Listen:   "127.0.0.1:0", // not dialed: Handler() is served by httptest
		Version:  "it",
	}, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatalf("api.New: %v", err)
	}
	defer srv.Close()
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	st, data := eDo(t, ts.URL+"/api/v1/me", nil)
	if st != http.StatusOK {
		t.Fatalf("GET /me (open): status = %d, want 200: %s", st, data)
	}
	if m := meOf(t, data); m.Kind != "open" {
		t.Fatalf("me = %+v, want kind open", m)
	}
}

// eDo — a plain GET against a raw URL (TestMeOpenServer has no itEnv).
func eDo(t *testing.T, url string, hdrs map[string]string) (int, []byte) {
	t.Helper()
	req, err := http.NewRequest(http.MethodGet, url, nil)
	if err != nil {
		t.Fatalf("build request: %v", err)
	}
	for k, v := range hdrs {
		req.Header.Set(k, v)
	}
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("GET %s: %v", url, err)
	}
	defer res.Body.Close()
	data, err := io.ReadAll(res.Body)
	if err != nil {
		t.Fatalf("GET %s: read body: %v", url, err)
	}
	return res.StatusCode, data
}
