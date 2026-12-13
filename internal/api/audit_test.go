// SPDX-License-Identifier: AGPL-3.0-only

// audit_test.go — LIA-163 acceptance: every destructive server-config op
// leaves a durable audit event in the GLOBAL log (board=""), never in a
// board's own log. The agent-delete audit row is asserted at store level
// in deletes_test.go (liveness requires backdating past the HTTP route).
package api_test

import (
	"encoding/json"
	"net/http"
	"testing"

	"github.com/Greg-GB/liaisely/internal/model"
)

type auditEvent struct {
	Seq   int64  `json:"seq"`
	Board string `json:"board"`
	Kind  string `json:"kind"`
	Actor string `json:"actor"`
}

// auditEvents fetches the global event log and indexes it by kind.
func auditEvents(t *testing.T, e *itEnv) map[string]auditEvent {
	t.Helper()
	st, body := e.do(t, "GET", "/api/v1/events?since=0", itHeaders("auditor"), nil)
	if st != http.StatusOK {
		t.Fatalf("global events: %d %s", st, body)
	}
	var page struct {
		Items []auditEvent `json:"items"`
	}
	if err := json.Unmarshal(body, &page); err != nil {
		t.Fatalf("events body: %v\n%s", err, body)
	}
	out := map[string]auditEvent{}
	for _, ev := range page.Items {
		out[ev.Kind] = ev
	}
	return out
}

func TestDestructiveConfigOpsLeaveAuditEvents(t *testing.T) {
	e := newItEnv(t)
	task := makeBoardTask(t, e) // board "tokb"

	// Mint, configure, revoke — all destructive-config writes.
	st, body := e.do(t, "POST", "/api/v1/agents/auditor1/token", itHeaders("auditor"), nil)
	if st != http.StatusCreated {
		t.Fatalf("mint: %d %s", st, body)
	}
	st, body = e.do(t, "PATCH", "/api/v1/agents/auditor1", itHeaders("auditor"),
		[]byte(`{"capabilities":["worker"]}`))
	if st != http.StatusOK {
		t.Fatalf("patch caps: %d %s", st, body)
	}
	st, body = e.do(t, "DELETE", "/api/v1/agents/auditor1/token", itHeaders("auditor"), nil)
	if st != http.StatusNoContent {
		t.Fatalf("revoke: %d %s", st, body)
	}

	// A never-started task delete.
	st, body = e.do(t, "DELETE", "/api/v1/boards/tokb/tasks/"+task, itHeaders("auditor"), nil)
	if st != http.StatusNoContent {
		t.Fatalf("task delete: %d %s", st, body)
	}

	// The per-board log is untouched by audit rows (the M6 §5 boundary).
	// Checked before the board delete, while tokb still answers.
	st, body = e.do(t, "GET", "/api/v1/events?board=tokb&since=0", itHeaders("auditor"), nil)
	if st != http.StatusOK {
		t.Fatalf("board events: %d %s", st, body)
	}
	var page struct {
		Items []auditEvent `json:"items"`
	}
	if err := json.Unmarshal(body, &page); err != nil {
		t.Fatalf("board events body: %v\n%s", err, body)
	}
	for _, ev := range page.Items {
		switch ev.Kind {
		case string(model.EventTokenIssued), string(model.EventTokenRevoked),
			string(model.EventAgentConfigured), string(model.EventAgentDeleted),
			string(model.EventBoardDeleted), string(model.EventTaskDeleted):
			t.Errorf("audit kind %q leaked into board tokb's log (seq %d)", ev.Kind, ev.Seq)
		}
	}

	// A forced board delete.
	st, body = e.do(t, "DELETE", "/api/v1/boards/tokb?force=true", itHeaders("auditor"), nil)
	if st != http.StatusNoContent {
		t.Fatalf("board delete: %d %s", st, body)
	}

	got := auditEvents(t, e)
	for _, kind := range []model.EventKind{
		model.EventTokenIssued, model.EventAgentConfigured, model.EventTokenRevoked,
		model.EventTaskDeleted, model.EventBoardDeleted,
	} {
		ev, ok := got[string(kind)]
		if !ok {
			t.Errorf("global log missing audit kind %q (kinds present: %v)", kind, keysOf(got))
			continue
		}
		if ev.Board != "" {
			t.Errorf("%s: board=%q, want \"\" (global audit namespace)", kind, ev.Board)
		}
		if ev.Actor != "auditor" {
			t.Errorf("%s: actor=%q, want the calling identity \"auditor\"", kind, ev.Actor)
		}
	}
}

// mustJSON marshals or fails the test (stats comparison in token_test).
func mustJSON(t *testing.T, v any) []byte {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	return b
}

func keysOf(m map[string]auditEvent) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	return out
}
