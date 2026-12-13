// SPDX-License-Identifier: AGPL-3.0-only

// board_inputcap_test.go — M13, LIA-339: the per-board free-text byte
// cap on the REST face. Two boards, one server: a 1MB-capped board
// accepts a 700KB comment that the default board refuses (the LIA-318
// key), the 65536-byte boundary is accepted on both, and the board
// read carries the cap (omitted on the default board, byte-for-byte
// the pre-LIA-339 shape).
package api_test

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"
)

const (
	restOneMB = 1024 * 1024
	restBig   = 700 * 1024
	restAtCap = 64 * 1024
)

// biTask is the create-task response shape the seed needs.
type biTask struct {
	Key string `json:"key"`
}

// biSetup seeds two boards (default cap, 1MB cap) with one task each,
// through the wire. Returns the two task keys.
func biSetup(t *testing.T, e *itEnv) (string, string) {
	t.Helper()
	for _, b := range []struct {
		key string
		cap any
	}{{key: "dcap"}, {key: "ccap", cap: restOneMB}} {
		body := map[string]any{"name": b.key, "key": b.key}
		if b.cap != nil {
			body["input_cap"] = b.cap
		}
		st, data := e.do(t, "POST", "/api/v1/boards", itHeaders(itAgent),
			jsonBody(t, body))
		if st != http.StatusCreated {
			t.Fatalf("create board %s: %d %s", b.key, st, data)
		}
	}
	var keys [2]string
	for i, b := range []string{"dcap", "ccap"} {
		st, data := e.do(t, "POST", "/api/v1/boards/"+b+"/tasks", itHeaders(itAgent),
			jsonBody(t, map[string]any{"title": b + " task"}))
		if st != http.StatusCreated {
			t.Fatalf("create task on %s: %d %s", b, st, data)
		}
		var tk biTask
		if err := json.Unmarshal(data, &tk); err != nil {
			t.Fatalf("task key: %v\n%s", err, data)
		}
		keys[i] = tk.Key
	}
	return keys[0], keys[1]
}

// biComment posts one comment body to the board's task.
func biComment(t *testing.T, e *itEnv, board, key, body string) (int, []byte) {
	t.Helper()
	return e.do(t, "POST", "/api/v1/boards/"+board+"/tasks/"+key+"/comments",
		itHeaders(itAgent), jsonBody(t, map[string]any{"body": body}))
}

// TestBoardInputCapREST — the two-board acceptance over the wire: the
// 1MB board accepts the 700KB comment, the default board refuses it
// with the LIA-318 key, the boundary passes on both.
func TestBoardInputCapREST(t *testing.T) {
	e := newItEnv(t)
	defKey, capKey := biSetup(t, e)

	// The 1MB board accepts the 700KB body...
	st, data := biComment(t, e, "ccap", capKey, strings.Repeat("x", restBig))
	if st != http.StatusCreated {
		t.Fatalf("capped board must accept the 700KB comment: %d %s", st, data)
	}
	// ...the default board refuses it with the LIA-318 key.
	st, data = biComment(t, e, "dcap", defKey, strings.Repeat("x", restBig))
	if st != http.StatusBadRequest {
		t.Fatalf("default board must refuse the 700KB comment: %d %s", st, data)
	}
	var env struct {
		Error struct {
			Code    string `json:"code"`
			Message string `json:"message"`
		} `json:"error"`
	}
	if err := json.Unmarshal(data, &env); err != nil || env.Error.Code != "BAD_REQUEST" {
		t.Fatalf("want the BAD_REQUEST envelope: %s", data)
	}
	// The 65536-byte boundary: accepted on both.
	for _, bb := range []struct {
		board, key string
	}{{"dcap", defKey}, {"ccap", capKey}} {
		st, data = biComment(t, e, bb.board, bb.key, strings.Repeat("x", restAtCap))
		if st != http.StatusCreated {
			t.Fatalf("%s must accept the cap-sized body: %d %s", bb.board, st, data)
		}
	}
}

// TestBoardInputCapRESTBoardShape — the board read carries the cap on
// the capped board and omits it on the default board (the pre-LIA-339
// shape, byte-for-byte).
// boardMap decodes one board GET body.
func boardMap(t *testing.T, data []byte) map[string]any {
	t.Helper()
	var b map[string]any
	if err := json.Unmarshal(data, &b); err != nil {
		t.Fatalf("board: %v\n%s", err, data)
	}
	return b
}

func TestBoardInputCapRESTBoardShape(t *testing.T) {
	e := newItEnv(t)
	biSetup(t, e)

	def, ddata := e.do(t, "GET", "/api/v1/boards/dcap", itHeaders(itAgent), nil)
	if def != http.StatusOK {
		t.Fatalf("get dcap: %d %s", def, ddata)
	}
	if _, ok := boardMap(t, ddata)["input_cap"]; ok {
		t.Fatalf("the default board must omit input_cap: %s", ddata)
	}

	cap, cdata := e.do(t, "GET", "/api/v1/boards/ccap", itHeaders(itAgent), nil)
	if cap != http.StatusOK {
		t.Fatalf("get ccap: %d %s", cap, cdata)
	}
	m := boardMap(t, cdata)
	if v, ok := m["input_cap"]; !ok || v != float64(restOneMB) {
		t.Fatalf("capped board must carry input_cap %d: %s", restOneMB, cdata)
	}
}
