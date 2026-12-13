// SPDX-License-Identifier: AGPL-3.0-only

// digest_test.go — the M8 D1 gate (plan M8 §5 D1): the rollup's counts are
// exact on a fixture board state (asserted, not eyeballed); the text render
// is byte-stable; the LLM layer is nil-safe and degrades on failure.
package digest

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/Greg-GB/liaisely/internal/llm"
	"github.com/Greg-GB/liaisely/internal/model"
)

var (
	now    = time.Date(2026, 11, 3, 17, 0, 0, 0, time.UTC)
	window = Window{Since: func() *time.Time { s := now.Add(-24 * time.Hour); return &s }(), Until: now}
)

func taskAt(key, status, updatedBy string, created time.Time) model.Task {
	return model.Task{Key: key, Board: "b", Status: status, UpdatedBy: updatedBy, CreatedAt: created, UpdatedAt: created}
}

func eventAt(seq int64, at time.Time, kind model.EventKind, actor, task string, data map[string]any) model.Event {
	tk := task
	return model.Event{Seq: seq, At: at, Board: "b", Task: &tk, Kind: kind, Actor: actor, Data: data}
}

// The fixture: 10 tasks across the workflow's statuses (the snapshot is
// review-empty: LIA-4's approval landed in the window and left it), 14
// events mixing the 24h window, its exact boundary, and the full history.
func fixture() (*model.Workflow, []model.Task, []model.Event) {
	h := time.Hour
	tasks := []model.Task{
		taskAt("LIA-1", "backlog", "", now.Add(-50*h)),
		taskAt("LIA-2", "backlog", "", now.Add(-40*h)),
		taskAt("LIA-3", "ready", "", now.Add(-20*h)),
		taskAt("LIA-4", "done", "greg-gb", now.Add(-19*h)),
		taskAt("LIA-5", "in_progress", "", now.Add(-18*h)),
		taskAt("LIA-6", "blocked", "", now.Add(-30*h)),
		taskAt("LIA-7", "done", "hermes", now.Add(-48*h)),
		taskAt("LIA-8", "done", "greg-gb", now.Add(-48*h)),
		taskAt("LIA-9", "done", "hermes", now.Add(-48*h)),
		taskAt("LIA-10", "cancelled", "greg-gb", now.Add(-48*h)),
	}
	hist := func(seq int64, ago time.Duration, kind model.EventKind, actor, task string, data map[string]any) model.Event {
		return eventAt(seq, now.Add(-ago), kind, actor, task, data)
	}
	moved := func(from, to string) map[string]any { return map[string]any{"from": from, "to": to} }
	events := []model.Event{
		hist(1, 72*time.Hour, model.EventTaskCreated, "hermes", "LIA-7", nil),                                    // out
		hist(2, 72*time.Hour, model.EventTaskCreated, "greg-gb", "LIA-8", nil),                                   // out
		hist(3, 49*time.Hour, model.EventTaskCreated, "hermes", "LIA-1", nil),                                    // out
		hist(4, 24*time.Hour, model.EventTaskCreated, "greg-gb", "LIA-3", nil),                                   // in (boundary, inclusive)
		hist(5, 24*time.Hour+time.Second, model.EventTaskMoved, "hermes", "LIA-9", moved("in_progress", "done")), // out (1s before)
		hist(6, 20*time.Hour, model.EventTaskMoved, "hermes", "LIA-7", moved("in_progress", "done")),
		hist(7, 19*time.Hour, model.EventTaskCreated, "hermes", "LIA-4", nil),
		hist(8, 18*time.Hour, model.EventTaskMoved, "hermes", "LIA-4", moved("in_progress", "review")), // in, uncounted
		// Engine-faithful completion: one event, kind approved, carrying
		// the planMove from/to — the review-gate path records no pair.
		hist(9, 17*time.Hour, model.EventApproved, "greg-gb", "LIA-4", moved("review", "done")),
		hist(10, 16*time.Hour, model.EventTaskCreated, "greg-gb", "LIA-5", nil),
		hist(11, 15*time.Hour, model.EventRejected, "greg-gb", "LIA-6", map[string]any{"to": "ready"}),
		hist(12, 14*time.Hour, model.EventTaskMoved, "greg-gb", "LIA-10", moved("ready", "cancelled")), // terminal, not primary end
		hist(13, 10*time.Hour, model.EventCommented, "hermes", "LIA-5", map[string]any{"comment_id": 99}),
		hist(14, 2*time.Hour, model.EventClaimed, "hermes", "LIA-5", map[string]any{"ttl_min": 30}),
	}
	return &model.W2ReviewGated, tasks, events
}

func TestCompose_ExactCounts(t *testing.T) {
	wf, tasks, events := fixture()
	r := Compose("b", wf, tasks, events, window)

	if r.Created != 3 || r.Done != 2 || r.Reviewed != 2 {
		t.Fatalf("window counts = created %d, done %d, reviewed %d; want 3, 2, 2", r.Created, r.Done, r.Reviewed)
	}
	wantStatus := map[string]int{
		"backlog": 2, "ready": 1, "in_progress": 1, "review": 0, "blocked": 1, "done": 4, "cancelled": 1,
	}
	for k, want := range wantStatus {
		if r.ByStatus[k] != want {
			t.Errorf("by_status[%s] = %d, want %d (all: %v)", k, r.ByStatus[k], want, r.ByStatus)
		}
	}
	if len(r.ByStatus) != 7 {
		t.Fatalf("by_status has %d entries, want all 7 statuses", len(r.ByStatus))
	}
	wantDone := map[string]int{"hermes": 2, "greg-gb": 3}
	for k, want := range wantDone {
		if r.CompletedByAgent[k] != want {
			t.Errorf("completed_by_agent[%s] = %d, want %d (all: %v)", k, r.CompletedByAgent[k], want, r.CompletedByAgent)
		}
	}
	if len(r.CompletedByAgent) != 2 {
		t.Fatalf("completed_by_agent = %v, want exactly hermes/greg-gb", r.CompletedByAgent)
	}
	if r.OldestOpen == nil || r.OldestOpen.Key != "LIA-1" || r.OldestOpen.AgeH != 50.00 {
		t.Fatalf("oldest open = %+v, want LIA-1 (50.00h)", r.OldestOpen)
	}
}

// Boundary and exclusion semantics: exactly-at-since is in; 1s earlier is
// out; a move to a non-primary terminal status (cancelled) is not "done".
func TestCompose_WindowSemantics(t *testing.T) {
	wf, tasks, events := fixture()

	// Full history: the three older creates and the pre-boundary done join.
	full := Compose("b", wf, tasks, events, Window{Until: now})
	if full.Created != 6 || full.Done != 3 || full.Reviewed != 2 {
		t.Fatalf("full history = created %d, done %d, reviewed %d; want 6, 3, 2", full.Created, full.Done, full.Reviewed)
	}
	if full.Window.Since != nil {
		t.Fatalf("full history must carry no since")
	}

	// A window that ends before the activity: nothing counted, the snapshot
	// still reflects the current state (it is not window-scoped). The
	// newest fixture event (seq 14) is 2h old, so the 1h window is empty.
	empty := Compose("b", wf, tasks, events, Window{
		Since: func() *time.Time { s := now.Add(-1 * time.Hour); return &s }(),
		Until: now,
	})
	if empty.Created != 0 || empty.Done != 0 || empty.Reviewed != 0 {
		t.Fatalf("1h window = created %d, done %d, reviewed %d; want 0, 0, 0 (newest event is 2h old)", empty.Created, empty.Done, empty.Reviewed)
	}
}

func TestCompose_EmptyBoard(t *testing.T) {
	wf := &model.W1Default
	r := Compose("b", wf, nil, nil, window)
	if r.Created != 0 || r.Done != 0 || r.Reviewed != 0 {
		t.Fatalf("empty board counts = %d/%d/%d, want 0/0/0", r.Created, r.Done, r.Reviewed)
	}
	for k, n := range r.ByStatus {
		if n != 0 {
			t.Fatalf("empty board by_status[%s] = %d, want 0", k, n)
		}
	}
	if len(r.ByStatus) != len(wf.Statuses) {
		t.Fatalf("by_status has %d entries, want all %d workflow statuses", len(r.ByStatus), len(wf.Statuses))
	}
	if r.CompletedByAgent != nil {
		t.Fatalf("completed_by_agent = %v, want nil (omitted)", r.CompletedByAgent)
	}
	if r.OldestOpen != nil {
		t.Fatalf("oldest open = %+v, want nil", r.OldestOpen)
	}
}

// The deterministic text is the exact output, asserted byte-for-byte.
func TestText_Exact(t *testing.T) {
	wf, tasks, events := fixture()
	r := Compose("b", wf, tasks, events, window)
	got := r.Text()
	lines := strings.Split(got, "\n")
	checks := []string{
		"board: b · window 2026-11-02T17:00:00Z→2026-11-03T17:00:00Z (24h0m0s)",
		"flow: created 3 · done 2 · reviewed 2",
		"status: backlog 2 · blocked 1 · cancelled 1 · done 4 · in_progress 1 · ready 1 · review 0",
		"completed: greg-gb 3 · hermes 2",
		"oldest open: LIA-1 (50.00h)",
	}
	if len(lines) != len(checks) {
		t.Fatalf("text has %d lines, want %d:\n%s", len(lines), len(checks), got)
	}
	for i, wantLine := range checks {
		if lines[i] != wantLine {
			t.Fatalf("line %d = %q\nwant      %q", i+1, lines[i], wantLine)
		}
	}
}

func TestText_FullHistoryAndEmpty(t *testing.T) {
	wf, tasks, events := fixture()
	full := Compose("b", wf, tasks, events, Window{Until: now})
	if !strings.Contains(full.Text(), "window: all history") {
		t.Fatalf("full-history text must say all history:\n%s", full.Text())
	}

	empty := Compose("b", &model.W1Default, nil, nil, window)
	txt := empty.Text()
	if !strings.Contains(txt, "completed: none") || strings.Contains(txt, "oldest open") {
		t.Fatalf("empty-board text wrong:\n%s", txt)
	}
}

// ---- the LLM layer --------------------------------------------------------

func stubLLM(t *testing.T, status int, content string, hits *int) *httptest.Server {
	t.Helper()
	body := `{"choices":[{"message":{"content":` + jsonString(content) + `}}]}`
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		*hits++
		w.WriteHeader(status)
		fmt.Fprint(w, body)
	}))
	t.Cleanup(srv.Close)
	return srv
}

func jsonString(s string) string {
	out, _ := json.Marshal(s)
	return string(out)
}

func TestRender_NilClientIsDeterministicOnly(t *testing.T) {
	wf, tasks, events := fixture()
	r := Compose("b", wf, tasks, events, window)
	text, prose, err := Render(context.Background(), nil, r)
	if err != nil || prose != "" || text != r.Text() {
		t.Fatalf("nil client: text %q, prose %q, err %v — want the plain rollup", text, prose, err)
	}
	var disabled *llm.Client
	if _, prose, err := Render(context.Background(), disabled, r); err != nil || prose != "" {
		t.Fatalf("nil typed client: prose %q, err %v — want none", prose, err)
	}
}

func TestRender_StubAppendsProse(t *testing.T) {
	var hits int
	srv := stubLLM(t, http.StatusOK, "Three tasks created and two finished in the window; review traffic was light.", &hits)
	c := llm.New(srv.URL, "test-model", time.Second)
	wf, tasks, events := fixture()
	r := Compose("b", wf, tasks, events, window)
	text, prose, err := Render(context.Background(), c, r)
	if err != nil {
		t.Fatalf("render: %v", err)
	}
	if hits != 1 {
		t.Fatalf("LLM called %d times, want exactly 1", hits)
	}
	if text != r.Text() {
		t.Fatalf("deterministic text must be unchanged by the LLM")
	}
	if prose != "Three tasks created and two finished in the window; review traffic was light." {
		t.Fatalf("prose = %q", prose)
	}
}

func TestRender_LLMDownDegrades(t *testing.T) {
	var hits int
	srv := stubLLM(t, http.StatusInternalServerError, "", &hits)
	c := llm.New(srv.URL, "test-model", time.Second)
	wf, tasks, events := fixture()
	r := Compose("b", wf, tasks, events, window)
	text, prose, err := Render(context.Background(), c, r)
	if err == nil {
		t.Fatalf("LLM 500 must surface as an error")
	}
	if prose != "" || text != r.Text() {
		t.Fatalf("degraded render: prose %q, text %q — want the plain rollup standing", prose, text)
	}
	if hits != 1 {
		t.Fatalf("LLM called %d times, want 1 (the failure is reported, not retried)", hits)
	}
}

func TestSanitizeProse_Bounded(t *testing.T) {
	in := "  line one\n\nline two  " + strings.Repeat("x", 700) + " "
	got := sanitizeProse(in)
	if len([]rune(got)) > 601 { // 600 + the ellipsis
		t.Fatalf("prose not bounded: %d runes", len([]rune(got)))
	}
	if !strings.HasSuffix(got, "…") {
		t.Fatalf("truncated prose must carry the ellipsis: %q", got)
	}
	if strings.Contains(got, "  ") {
		t.Fatalf("whitespace must be collapsed: %q", got)
	}
}
