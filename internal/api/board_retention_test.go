// SPDX-License-Identifier: AGPL-3.0-only

// board_retention_test.go — M13, LIA-338: the per-board event retention
// window on the REST face. Created through the wire: the window comes
// back on the board read (carried when set, omitted when 0 — byte-for-
// byte the pre-LIA-338 shape), and a negative window is refused with the
// canonical BAD_REQUEST envelope.
package api_test

import (
	"encoding/json"
	"net/http"
	"testing"
)

// brSetup creates one board through the wire with the given body and
// returns its document.
func brCreate(t *testing.T, e *itEnv, body map[string]any) map[string]any {
	t.Helper()
	st, data := e.do(t, "POST", "/api/v1/boards", itHeaders(itAgent), jsonBody(t, body))
	if st != http.StatusCreated {
		t.Fatalf("create board: %d %s", st, data)
	}
	var b map[string]any
	if err := json.Unmarshal(data, &b); err != nil {
		t.Fatalf("board document: %v\n%s", err, data)
	}
	return b
}

// TestBoardRetentionREST — the window set at create is carried on the
// board read; absent (0) omits the key, byte-for-byte the pre-LIA-338
// shape; a negative window is refused.
func TestBoardRetentionREST(t *testing.T) {
	e := newItEnv(t)

	brCreate(t, e, map[string]any{"name": "wide", "key": "wide", "retention": 3600})
	st, data := e.do(t, "GET", "/api/v1/boards/wide", itHeaders(itAgent), nil)
	if st != http.StatusOK {
		t.Fatalf("get wide: %d %s", st, data)
	}
	var wide map[string]any
	if err := json.Unmarshal(data, &wide); err != nil {
		t.Fatalf("wide board: %v\n%s", err, data)
	}
	if v, ok := wide["retention"]; !ok || v != float64(3600) {
		t.Fatalf("wide board must carry retention 3600: %s", data)
	}

	brCreate(t, e, map[string]any{"name": "plain", "key": "plain"})
	st, data = e.do(t, "GET", "/api/v1/boards/plain", itHeaders(itAgent), nil)
	if st != http.StatusOK {
		t.Fatalf("get plain: %d %s", st, data)
	}
	var plain map[string]any
	if err := json.Unmarshal(data, &plain); err != nil {
		t.Fatalf("plain board: %v\n%s", err, data)
	}
	if _, ok := plain["retention"]; ok {
		t.Fatalf("plain board must omit retention (byte-for-byte the pre-LIA-338 shape): %s", data)
	}

	st, data = e.do(t, "POST", "/api/v1/boards", itHeaders(itAgent),
		jsonBody(t, map[string]any{"name": "neg", "key": "neg", "retention": -1}))
	if st != http.StatusBadRequest {
		t.Fatalf("negative window must be refused: %d %s", st, data)
	}
	var env struct {
		Error struct {
			Code string `json:"code"`
		} `json:"error"`
	}
	if err := json.Unmarshal(data, &env); err != nil || env.Error.Code != "BAD_REQUEST" {
		t.Fatalf("want the BAD_REQUEST envelope: %s", data)
	}
}
