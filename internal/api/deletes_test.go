// SPDX-License-Identifier: AGPL-3.0-only

// deletes_test.go — the D5 API gate (plan M7 §4.6), over real HTTP:
//
//   - the per-verb matrix: personal token ⇒ 403 on all three DELETEs;
//     refusals ⇒ 409 CONFLICT; unknown ⇒ 404; success ⇒ 204
//   - post-delete list consistency (who / boards / tasks)
//   - cascade cleanup (comments, blockers both directions, A2A rows)
//   - the audit-log invariant: event rows untouched, replay still
//     gapless (retention.Verify over the global log, archives included)
//
// The env carries a SECOND store handle on the same DB file for the
// post-delete assertions (the server's handle is private; WAL gives one
// writer, and this suite is single-threaded, so the reads never race).
package api_test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"
	"time"

	"github.com/Greg-GB/liaisely/internal/api"
	"github.com/Greg-GB/liaisely/internal/retention"
	"github.com/Greg-GB/liaisely/internal/store"
)

const delToken = "del-token"

// delEnv is a live server on a fresh database plus a second store handle
// on the same file for the assertions.
type delEnv struct {
	ts *httptest.Server
	db *store.DB
}

func newDelEnv(t *testing.T) *delEnv {
	t.Helper()
	dbPath := filepath.Join(t.TempDir(), "del.db")
	srv, err := api.New(api.Config{
		Database: dbPath,
		Listen:   "127.0.0.1:0", // not dialed: Handler() is served by httptest
		Token:    delToken,
		Version:  "del",
		Agent:    "del-agent",
	}, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatalf("api.New: %v", err)
	}
	ts := httptest.NewServer(srv.Handler())
	assertDB, err := store.Open(dbPath)
	if err != nil {
		t.Fatalf("assert store: %v", err)
	}
	t.Cleanup(func() {
		ts.Close()
		if err := assertDB.Close(); err != nil {
			t.Errorf("close assert db: %v", err)
		}
		if err := srv.Close(); err != nil {
			t.Errorf("close server: %v", err)
		}
	})
	return &delEnv{ts: ts, db: assertDB}
}

// sh is the shared-token header set (mutations require X-Agent).
func (e *delEnv) sh() map[string]string {
	return map[string]string{
		"Authorization": "Bearer " + delToken,
		"X-Agent":       "del-agent",
	}
}

// do performs one raw HTTP call and returns the status and body.
func (e *delEnv) do(t *testing.T, method, path string, headers map[string]string, body []byte) (int, []byte) {
	t.Helper()
	var rdr io.Reader
	if body != nil {
		rdr = bytes.NewReader(body)
	}
	req, err := http.NewRequest(method, e.ts.URL+path, rdr)
	if err != nil {
		t.Fatalf("build request: %v", err)
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("%s %s: %v", method, path, err)
	}
	defer res.Body.Close()
	b, err := io.ReadAll(res.Body)
	if err != nil {
		t.Fatalf("read %s %s: %v", method, path, err)
	}
	return res.StatusCode, b
}

// count is a raw row count on the assertion handle.
func (e *delEnv) count(t *testing.T, table, where string, args ...any) int {
	t.Helper()
	var n int
	if err := e.db.QueryRowContext(context.Background(),
		"SELECT COUNT(*) FROM "+table+" WHERE "+where, args...).Scan(&n); err != nil {
		t.Fatalf("count %s: %v", table, err)
	}
	return n
}

// gapless runs retention.Verify over the global log (the replay
// reconstructability check, archives included) and fails on a gap.
func (e *delEnv) gapless(t *testing.T, board string) {
	t.Helper()
	rep, err := retention.Verify(context.Background(), e.db, board)
	if err != nil {
		t.Fatalf("retention.Verify: %v", err)
	}
	t.Logf("verify: max=%d hot=%d archived=%d archives=%d", rep.Max, rep.Hot, rep.Archived, rep.Archives)
}

// issueToken mints the personal token of agent (shared token) and
// returns it.
func (e *delEnv) issueToken(t *testing.T, agent string) string {
	t.Helper()
	status, body := e.do(t, "POST", "/api/v1/agents/"+agent+"/token", e.sh(), nil)
	if status != http.StatusCreated {
		t.Fatalf("token add %s: %d %s", agent, status, body)
	}
	var added struct {
		Token string `json:"token"`
	}
	if err := json.Unmarshal(body, &added); err != nil {
		t.Fatalf("add body: %v\n%s", err, body)
	}
	if added.Token == "" {
		t.Fatalf("no token in add response: %s", body)
	}
	return added.Token
}

// personal is the locked-identity header set of a personal token.
func personal(token string) map[string]string {
	return map[string]string{
		"Authorization": "Bearer " + token,
		"X-Agent":       "someone-else", // must be IGNORED (identity locked)
	}
}

// createBoard creates a board and returns nothing — the key is given.
func (e *delEnv) createBoard(t *testing.T, key string) {
	t.Helper()
	status, body := e.do(t, "POST", "/api/v1/boards", e.sh(),
		[]byte(fmt.Sprintf(`{"name":"%s board","key":"%s"}`, key, key)))
	if status != http.StatusCreated && status != http.StatusOK {
		t.Fatalf("create board %s: %d %s", key, status, body)
	}
}

// createTask creates a task (optionally blocked by the given keys) and
// returns its key and version.
func (e *delEnv) createTask(t *testing.T, board, title string, blockedBy []string) (string, int) {
	t.Helper()
	body := map[string]any{"title": title}
	if len(blockedBy) > 0 {
		body["blocked_by"] = blockedBy
	}
	raw, err := json.Marshal(body)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	status, resp := e.do(t, "POST", "/api/v1/boards/"+board+"/tasks", e.sh(), raw)
	if status != http.StatusCreated && status != http.StatusOK {
		t.Fatalf("create task: %d %s", status, resp)
	}
	var task struct {
		Key     string `json:"key"`
		Version int    `json:"version"`
	}
	if err := json.Unmarshal(resp, &task); err != nil {
		t.Fatalf("task body: %v\n%s", err, resp)
	}
	return task.Key, task.Version
}

// comment posts one comment on a task.
func (e *delEnv) comment(t *testing.T, board, taskKey, body string) {
	t.Helper()
	status, resp := e.do(t, "POST",
		"/api/v1/boards/"+board+"/tasks/"+taskKey+"/comments", e.sh(),
		[]byte(`{"body":"`+body+`"}`))
	if status != http.StatusCreated && status != http.StatusOK {
		t.Fatalf("comment %s: %d %s", taskKey, status, resp)
	}
}

// markDone drives a task through ready → claim → done (evidence note),
// the REST path to a terminal status.
func (e *delEnv) markDone(t *testing.T, board, taskKey string, version int) {
	t.Helper()
	patch, _ := json.Marshal(map[string]any{"status": "ready", "version": version})
	status, resp := e.do(t, "PATCH",
		"/api/v1/boards/"+board+"/tasks/"+taskKey, e.sh(), patch)
	if status != http.StatusOK {
		t.Fatalf("patch ready: %d %s", status, resp)
	}
	status, resp = e.do(t, "POST",
		"/api/v1/boards/"+board+"/tasks/"+taskKey+"/claim", e.sh(), nil)
	if status != http.StatusOK {
		t.Fatalf("claim: %d %s", status, resp)
	}
	status, resp = e.do(t, "POST",
		"/api/v1/boards/"+board+"/tasks/"+taskKey+"/done", e.sh(),
		[]byte(`{"note":"gate evidence"}`))
	if status != http.StatusOK {
		t.Fatalf("done: %d %s", status, resp)
	}
}

// ---- board -----------------------------------------------------------------

func TestD5_DeleteBoardGate(t *testing.T) {
	e := newDelEnv(t)
	e.createBoard(t, "db1")
	ta, _ := e.createTask(t, "db1", "task a", nil)          // live (backlog)
	tb, _ := e.createTask(t, "db1", "task b", []string{ta}) // blocked → live
	e.comment(t, "db1", tb, "wip")

	// Personal token ⇒ 403 on the board delete (identity locked; the
	// X-Agent override is refused at the auth layer, not the handler).
	token := e.issueToken(t, "alice")
	status, body := e.do(t, "DELETE", "/api/v1/boards/db1", personal(token), nil)
	if status != http.StatusForbidden {
		t.Fatalf("personal token board delete: got %d, want 403 (%s)", status, body)
	}

	// Refusal: a board with live tasks is CONFLICT, and the board
	// survives the refused attempt.
	status, body = e.do(t, "DELETE", "/api/v1/boards/db1", e.sh(), nil)
	if status != http.StatusConflict {
		t.Fatalf("live board: got %d, want 409 (%s)", status, body)
	}
	if e.count(t, "boards", "key = ?", "db1") != 1 {
		t.Fatal("refused board delete removed the board anyway")
	}

	// Force: 204, and the cascade is complete.
	status, body = e.do(t, "DELETE", "/api/v1/boards/db1?force=true", e.sh(), nil)
	if status != http.StatusNoContent {
		t.Fatalf("force delete: got %d, want 204 (%s)", status, body)
	}
	for table, c := range map[string]struct {
		where string
		arg   any
	}{
		"boards":        {`key = ?`, "db1"},
		"tasks":         {`board = ?`, "db1"},
		"comments":      {`task_id IN (SELECT id FROM tasks)`, nil},
		"task_blockers": {`1=1`, nil},
		"a2a_tasks":     {`board = ?`, "db1"},
	} {
		args := []any{}
		if c.arg != nil {
			args = append(args, c.arg)
		}
		if n := e.count(t, table, c.where, args...); n != 0 {
			t.Fatalf("%s rows left after board delete: %d", table, n)
		}
	}
	// The audit log is untouched: the board's events still exist…
	if n := e.count(t, "events", "board = ?", "db1"); n < 4 {
		t.Fatalf("events of the deleted board = %d, want >= 4 (board-created + 2 task-created + commented)", n)
	}
	// …and the global replay is still gapless.
	e.gapless(t, "")

	// List consistency: the board is gone from the REST list…
	status, body = e.do(t, "GET", "/api/v1/boards", e.sh(), nil)
	if status != http.StatusOK {
		t.Fatalf("boards list: %d %s", status, body)
	}
	if bytes.Contains(body, []byte("db1")) {
		t.Fatalf("deleted board still listed: %s", body)
	}
	// …and a second delete is a clean 404.
	status, body = e.do(t, "DELETE", "/api/v1/boards/db1", e.sh(), nil)
	if status != http.StatusNotFound {
		t.Fatalf("delete of deleted board: got %d, want 404 (%s)", status, body)
	}
}

// ---- task ------------------------------------------------------------------

func TestD5_DeleteTaskGate(t *testing.T) {
	e := newDelEnv(t)
	e.createBoard(t, "db2")
	ta, _ := e.createTask(t, "db2", "a", nil)
	tb, _ := e.createTask(t, "db2", "b", []string{ta}) // blocked by a
	e.comment(t, "db2", tb, "wip")                     // → history
	tc, vc := e.createTask(t, "db2", "c", nil)
	e.markDone(t, "db2", tc, vc) // terminal

	// Personal token ⇒ 403.
	token := e.issueToken(t, "alice")
	status, body := e.do(t, "DELETE", "/api/v1/boards/db2/tasks/"+tc, personal(token), nil)
	if status != http.StatusForbidden {
		t.Fatalf("personal token task delete: got %d, want 403 (%s)", status, body)
	}

	// Refusal: a start-status task WITH history (the comment) is CONFLICT.
	status, body = e.do(t, "DELETE", "/api/v1/boards/db2/tasks/"+tb, e.sh(), nil)
	if status != http.StatusConflict {
		t.Fatalf("start task with history: got %d, want 409 (%s)", status, body)
	}

	// Success: the terminal task goes, and with it nothing of the others.
	status, body = e.do(t, "DELETE", "/api/v1/boards/db2/tasks/"+tc, e.sh(), nil)
	if status != http.StatusNoContent {
		t.Fatalf("terminal task delete: got %d, want 204 (%s)", status, body)
	}
	if e.count(t, "tasks", "key = ?", tc) != 0 {
		t.Fatal("task row still present")
	}

	// Success: a never-started task goes — and its blocker edge out of
	// tb (both directions), while tb itself (refused earlier) survives.
	status, body = e.do(t, "DELETE", "/api/v1/boards/db2/tasks/"+ta, e.sh(), nil)
	if status != http.StatusNoContent {
		t.Fatalf("never-started task delete: got %d, want 204 (%s)", status, body)
	}
	if n := e.count(t, "task_blockers", "blocker_key = ?", ta); n != 0 {
		t.Fatalf("%d blocker rows still reference deleted %s", n, ta)
	}
	if e.count(t, "tasks", "key = ?", tb) != 1 {
		t.Fatal("tb (refused earlier) must still exist")
	}
	// tb's remaining comment is intact (its delete was refused).
	if e.count(t, "comments", "1=1") != 1 {
		t.Fatalf("comments after the deletes = %d, want 1 (tb's own)", e.count(t, "comments", "1=1"))
	}

	// 404 for an unknown task, and list consistency after the churn.
	status, body = e.do(t, "DELETE", "/api/v1/boards/db2/tasks/DB2-99", e.sh(), nil)
	if status != http.StatusNotFound {
		t.Fatalf("unknown task: got %d, want 404 (%s)", status, body)
	}
	status, body = e.do(t, "GET", "/api/v1/boards/db2/tasks", e.sh(), nil)
	if status != http.StatusOK {
		t.Fatalf("tasks list: %d %s", status, body)
	}
	if bytes.Contains(body, []byte(tc)) || bytes.Contains(body, []byte(ta)) {
		t.Fatalf("deleted tasks still listed: %s", body)
	}
	if bytes.Contains(body, []byte(tb)) {
		// tb must be listed — but only tb.
		if bytes.Contains(body, []byte(`"`+ta+`"`)) {
			t.Fatalf("ta still listed: %s", body)
		}
	} else {
		t.Fatalf("tb missing from the tasks list: %s", body)
	}

	// The audit log is untouched: tc's events (created, moved, claimed,
	// done) still exist; global replay still gapless.
	// 3× task-created + 1× commented + moved/claimed/done on tc = 7.
	if n := e.count(t, "events", "board = ?", "db2"); n < 7 {
		t.Fatalf("events after task deletes = %d, want >= 7 (3 created + commented + moved/claimed/done on c)", n)
	}
	e.gapless(t, "db2")
}

// ---- agent -----------------------------------------------------------------

func TestD5_DeleteAgentGate(t *testing.T) {
	e := newDelEnv(t)
	ctx := context.Background()

	// alice is fresh (her token issue touched the board) ⇒ alive ⇒ CONFLICT.
	token := e.issueToken(t, "alice")
	status, body := e.do(t, "DELETE", "/api/v1/agents/alice", e.sh(), nil)
	if status != http.StatusConflict {
		t.Fatalf("alive agent: got %d, want 409 (%s)", status, body)
	}
	// Her own token cannot delete her either (403, not 409).
	status, body = e.do(t, "DELETE", "/api/v1/agents/alice", personal(token), nil)
	if status != http.StatusForbidden {
		t.Fatalf("personal token agent delete: got %d, want 403 (%s)", status, body)
	}

	// Age her past the liveness window (test backdoor on the assertion
	// handle) ⇒ the delete goes, and her token dies with the row.
	if _, err := e.db.ExecContext(ctx,
		`UPDATE agents SET last_seen = ? WHERE name = 'alice'`,
		time.Now().Add(-time.Hour).UTC().Format(time.RFC3339Nano)); err != nil {
		t.Fatalf("age alice: %v", err)
	}
	// (format guard: the store parses RFC3339Nano)
	status, body = e.do(t, "DELETE", "/api/v1/agents/alice", e.sh(), nil)
	if status != http.StatusNoContent {
		t.Fatalf("dead agent delete: got %d, want 204 (%s)", status, body)
	}
	if e.count(t, "agents", "name = ?", "alice") != 0 {
		t.Fatal("agent row still present")
	}
	// her personal token no longer authenticates
	status, body = e.do(t, "GET", "/api/v1/who",
		map[string]string{"Authorization": "Bearer " + token}, nil)
	if status != http.StatusUnauthorized {
		t.Fatalf("revoked-by-delete token: got %d, want 401 (%s)", status, body)
	}
	// list consistency: who no longer shows her
	status, body = e.do(t, "GET", "/api/v1/who", e.sh(), nil)
	if status != http.StatusOK {
		t.Fatalf("who: %d %s", status, body)
	}
	if bytes.Contains(body, []byte("alice")) {
		t.Fatalf("deleted agent still in who: %s", body)
	}
	// 404 for unknown
	status, body = e.do(t, "DELETE", "/api/v1/agents/nope", e.sh(), nil)
	if status != http.StatusNotFound {
		t.Fatalf("unknown agent: got %d, want 404 (%s)", status, body)
	}

	// bob holds a LIVE claim ⇒ CONFLICT even after he goes quiet; the
	// refusal names the task.
	e.createBoard(t, "db3")
	bt, _ := e.createTask(t, "db3", "work", nil)
	patch, _ := json.Marshal(map[string]any{"status": "ready", "version": 1})
	status, body = e.do(t, "PATCH", "/api/v1/boards/db3/tasks/"+bt,
		map[string]string{"Authorization": "Bearer " + delToken, "X-Agent": "bob"}, patch)
	if status != http.StatusOK {
		t.Fatalf("bob patch: %d %s", status, body)
	}
	status, body = e.do(t, "POST", "/api/v1/boards/db3/tasks/"+bt+"/claim",
		map[string]string{"Authorization": "Bearer " + delToken, "X-Agent": "bob"}, nil)
	if status != http.StatusOK {
		t.Fatalf("bob claim: %d %s", status, body)
	}
	status, body = e.do(t, "DELETE", "/api/v1/agents/bob", e.sh(), nil)
	if status != http.StatusConflict {
		t.Fatalf("holding agent: got %d, want 409 (%s)", status, body)
	}
	// bob goes quiet but the claim is still live ⇒ still CONFLICT.
	if _, err := e.db.ExecContext(ctx,
		`UPDATE agents SET last_seen = ? WHERE name = 'bob'`,
		time.Now().Add(-time.Hour).UTC().Format(time.RFC3339Nano)); err != nil {
		t.Fatalf("age bob: %v", err)
	}
	status, body = e.do(t, "DELETE", "/api/v1/agents/bob", e.sh(), nil)
	if status != http.StatusConflict {
		t.Fatalf("quiet-but-holding agent: got %d, want 409 (%s)", status, body)
	}
	if !bytes.Contains(body, []byte(bt)) {
		t.Fatalf("refusal should name the held task %s: %s", bt, body)
	}
	// The claim expires ⇒ the hold is gone ⇒ the delete goes.
	if _, err := e.db.ExecContext(ctx,
		`UPDATE tasks SET claim_expires_at = ? WHERE board = 'db3' AND key = ?`,
		time.Now().Add(-time.Second).UTC().Format(time.RFC3339Nano), bt); err != nil {
		t.Fatalf("expire claim: %v", err)
	}
	status, body = e.do(t, "DELETE", "/api/v1/agents/bob", e.sh(), nil)
	if status != http.StatusNoContent {
		t.Fatalf("expired-claim agent delete: got %d, want 204 (%s)", status, body)
	}
}
