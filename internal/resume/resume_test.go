// SPDX-License-Identifier: AGPL-3.0-only

// resume_test.go — the M8 D2 gate (plan M8 §5 D2): the resume brief on a
// fixture task is exact — the facts section is verbatim from the log, an
// unanswered mention is listed exactly once, a replied mention is not
// listed, and a bare task gets the facts section only. The render is
// byte-stable; the composer is order-independent; the LLM layer is
// nil-safe, thread-input-only, and degrades on failure.
package resume

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/Greg-GB/liaisely/internal/llm"
	"github.com/Greg-GB/liaisely/internal/model"
)

var (
	fxNow  = time.Date(2026, 11, 3, 17, 0, 0, 0, time.UTC)
	fxHour = time.Hour
)

func fxEvent(seq int64, at time.Time, kind model.EventKind, actor, task string, data map[string]any) model.Event {
	tk := task
	return model.Event{Seq: seq, At: at, Board: "b", Task: &tk, Kind: kind, Actor: actor, Data: data}
}

func fxComment(id int64, at time.Time, author, body string, mention *string) model.Comment {
	return model.Comment{ID: id, Task: "LIA-9", Author: author, Body: body, At: mention, CreatedAt: at}
}

func ptr(s string) *string { return &s }

// fixture builds the canonical thread: task LIA-9's full life within one
// day (fxNow = 17:00Z) — claimed, moves, a rejected-then-approved review
// detour, one unanswered mention and one answered mention, and the done
// note carried on the approval. The event times are distinct so
// "newest first" is exact.
func fixture() []model.Event {
	h := fxHour
	return []model.Event{
		fxEvent(1, fxNow.Add(-16*h), model.EventTaskCreated, "greg-gb", "LIA-9", nil),
		fxEvent(2, fxNow.Add(-15*h), model.EventClaimed, "hermes", "LIA-9", map[string]any{"ttl_min": 30}),
		fxEvent(3, fxNow.Add(-14*h), model.EventTaskMoved, "hermes", "LIA-9", map[string]any{"from": "ready", "to": "in_progress"}),
		fxEvent(4, fxNow.Add(-12*h), model.EventTaskMoved, "hermes", "LIA-9", map[string]any{"from": "in_progress", "to": "review"}),
		fxEvent(5, fxNow.Add(-11*h), model.EventRejected, "greg-gb", "LIA-9", map[string]any{"from": "review", "to": "in_progress", "note": "needs the bar evidence"}),
		fxEvent(6, fxNow.Add(-10*h), model.EventTaskMoved, "hermes", "LIA-9", map[string]any{"from": "in_progress", "to": "review"}),
		fxEvent(7, fxNow.Add(-2*h), model.EventApproved, "greg-gb", "LIA-9",
			map[string]any{"from": "review", "to": "done", "note": "PR #29 merged 2026-11-03; 14 packages green under -race."}),
		// A spine event on ANOTHER task: must not appear in the brief.
		fxEvent(8, fxNow.Add(-1*h), model.EventTaskMoved, "hermes", "LIA-3", map[string]any{"from": "ready", "to": "in_progress"}),
		// A non-spine event on this task (comments are not facts).
		fxEvent(9, fxNow.Add(-1*h), model.EventCommented, "hermes", "LIA-9", map[string]any{"comment_id": 3}),
	}
}

func fixtureComments() []model.Comment {
	h := fxHour
	return []model.Comment{
		fxComment(1, fxNow.Add(-13*h), "greg-gb", "What is the plan for the bar evidence?", nil),
		fxComment(2, fxNow.Add(-12*h), "greg-gb", "Is the schema migration safe to replay?", ptr("hermes")),
		fxComment(3, fxNow.Add(-11*h), "hermes", "Yes — verified on a scratch DB, will add the evidence note.", nil), // replies to 2
		fxComment(4, fxNow.Add(-10*h), "greg-gb", "Who can confirm the review-gate path?", ptr("opencode")),
		fxComment(5, fxNow.Add(-9*h), "hermes", "On it.", nil),
	}
}

func TestCompose_ExactBrief(t *testing.T) {
	b := Compose("LIA-9", "done", fixtureComments(), fixture())

	// Facts: the spine, verbatim, newest first (the LIA-3 move and the
	// commented event are not on this task's spine).
	wantFacts := []string{
		"approved review→done by greg-gb (2026-11-03T15:00:00Z)",
		"moved in_progress→review by hermes (2026-11-03T07:00:00Z)",
		"rejected review→in_progress by greg-gb (2026-11-03T06:00:00Z)",
		"moved in_progress→review by hermes (2026-11-03T05:00:00Z)",
		"moved ready→in_progress by hermes (2026-11-03T03:00:00Z)",
		"claimed by hermes (2026-11-03T02:00:00Z)",
		"created by greg-gb (2026-11-03T01:00:00Z)",
	}
	if len(b.Facts) != len(wantFacts) {
		t.Fatalf("facts = %d lines, want %d:\n%s", len(b.Facts), len(wantFacts), b.Text())
	}
	for i, f := range b.Facts {
		if got := factLine(f); got != wantFacts[i] {
			t.Fatalf("fact %d = %q\nwant      %q", i+1, got, wantFacts[i])
		}
	}

	// Open questions: the mention to opencode (comment 4) has no later
	// reply by opencode → listed exactly once. The mention to hermes
	// (comment 2) was replied by hermes (comment 3, greater id) → not
	// listed. The plain comment (1) names no one → not a question.
	if len(b.Questions) != 1 {
		t.Fatalf("questions = %d, want exactly 1:\n%s", len(b.Questions), b.Text())
	}
	q := b.Questions[0]
	if q.Mentioned != "opencode" || q.Author != "greg-gb" {
		t.Fatalf("question = @%s from %s, want @opencode from greg-gb", q.Mentioned, q.Author)
	}
	if q.Body != "Who can confirm the review-gate path?" {
		t.Fatalf("question body = %q", q.Body)
	}

	// Decisions: the approve-note (a done with a note on the gated path).
	// The reject note is review feedback, not a decision (plan M8 §5 D2:
	// done-notes and approve-notes).
	if len(b.Decisions) != 1 {
		t.Fatalf("decisions = %d, want 1:\n%s", len(b.Decisions), b.Text())
	}
	d := b.Decisions[0]
	if d.Kind != "approved" || d.Actor != "greg-gb" ||
		d.Note != "PR #29 merged 2026-11-03; 14 packages green under -race." {
		t.Fatalf("decision = %+v", d)
	}
}

// The byte-stable render: the exact brief, asserted line for line.
func TestText_Exact(t *testing.T) {
	b := Compose("LIA-9", "done", fixtureComments(), fixture())
	want := "facts:\n" +
		"  approved review→done by greg-gb (2026-11-03T15:00:00Z)\n" +
		"  moved in_progress→review by hermes (2026-11-03T07:00:00Z)\n" +
		"  rejected review→in_progress by greg-gb (2026-11-03T06:00:00Z)\n" +
		"  moved in_progress→review by hermes (2026-11-03T05:00:00Z)\n" +
		"  moved ready→in_progress by hermes (2026-11-03T03:00:00Z)\n" +
		"  claimed by hermes (2026-11-03T02:00:00Z)\n" +
		"  created by greg-gb (2026-11-03T01:00:00Z)\n" +
		"open questions:\n" +
		"  @opencode from greg-gb (2026-11-03T07:00:00Z): Who can confirm the review-gate path?\n" +
		"decisions:\n" +
		"  approved by greg-gb (2026-11-03T15:00:00Z): PR #29 merged 2026-11-03; 14 packages green under -race."
	if got := b.Text(); got != want {
		t.Fatalf("brief = %q\nwant    %q", got, want)
	}
}

// A bare task — no thread beyond its own events — gets the facts section
// only (the empty sections are omitted by the render).
func TestBareTaskFactsOnly(t *testing.T) {
	evs := []model.Event{
		fxEvent(1, fxNow.Add(-2*fxHour), model.EventTaskCreated, "a", "LIA-1", nil),
		fxEvent(2, fxNow.Add(-fxHour), model.EventTaskMoved, "a", "LIA-1", map[string]any{"from": "backlog", "to": "ready"}),
	}
	b := Compose("LIA-1", "done", nil, evs)
	want := "facts:\n" +
		"  moved backlog→ready by a (2026-11-03T16:00:00Z)\n" +
		"  created by a (2026-11-03T15:00:00Z)"
	if got := b.Text(); got != want {
		t.Fatalf("bare brief = %q, want %q", got, want)
	}
}

// The composer is order-independent: the same thread in any input order
// gives the same byte-stable brief (it sorts; it does not trust order).
func TestCompose_OrderIndependent(t *testing.T) {
	a := Compose("LIA-9", "done", fixtureComments(), fixture())
	evs := append([]model.Event(nil), fixture()...)
	for i, j := 0, len(evs)-1; i < j; i, j = i+1, j-1 {
		evs[i], evs[j] = evs[j], evs[i]
	}
	cmts := append([]model.Comment(nil), fixtureComments()...)
	for i, j := 0, len(cmts)-1; i < j; i, j = i+1, j-1 {
		cmts[i], cmts[j] = cmts[j], cmts[i]
	}
	b := Compose("LIA-9", "done", cmts, evs)
	if a.Text() != b.Text() {
		t.Fatalf("reversed inputs changed the brief:\n%s\n---\n%s", a.Text(), b.Text())
	}
}

// A done move (ungated path) with a note is a decision; without the
// workflow's end key (degraded read) the decisions section carries
// approve-notes only.
func TestDoneNoteAndDegradedEnd(t *testing.T) {
	evs := []model.Event{
		fxEvent(1, fxNow.Add(-5*fxHour), model.EventTaskMoved, "a", "LIA-2", map[string]any{"from": "backlog", "to": "ready"}),
		fxEvent(2, fxNow.Add(-4*fxHour), model.EventClaimed, "a", "LIA-2", map[string]any{"ttl_min": 30}),
		fxEvent(3, fxNow.Add(-3*fxHour), model.EventTaskMoved, "a", "LIA-2",
			map[string]any{"from": "in_progress", "to": "done", "note": "PR #13 merged; bar green."}),
	}
	b := Compose("LIA-2", "done", nil, evs)
	if len(b.Decisions) != 1 || b.Decisions[0].Kind != "done" ||
		b.Decisions[0].Note != "PR #13 merged; bar green." {
		t.Fatalf("decisions = %+v, want the done note", b.Decisions)
	}

	// Degraded workflow read: no end key → the move note is not a
	// decision (only approve-notes survive that degradation).
	b2 := Compose("LIA-2", "", nil, evs)
	if len(b2.Decisions) != 0 {
		t.Fatalf("degraded end status: decisions = %+v, want none", b2.Decisions)
	}
}

// The bounds: a long thread keeps the newest facts.
func TestBounds(t *testing.T) {
	var evs []model.Event
	for i := 0; i < maxFacts+3; i++ {
		evs = append(evs, fxEvent(int64(i+1), fxNow.Add(-fxHour*time.Duration(i)),
			model.EventClaimed, "a", "LIA-3", map[string]any{"ttl_min": 30}))
	}
	b := Compose("LIA-3", "done", nil, evs)
	if len(b.Facts) != maxFacts {
		t.Fatalf("facts = %d, want the bound %d", len(b.Facts), maxFacts)
	}
	// Newest kept: the first line is the most recent claim.
	if got := factLine(b.Facts[0]); !strings.Contains(got, "claimed by a (2026-11-03T17:00:00Z)") {
		t.Fatalf("newest fact = %q", got)
	}
}

// ---- the LLM layer --------------------------------------------------------

func stubLLM(t *testing.T, status int, content string, hits *int) *httptest.Server {
	t.Helper()
	raw, _ := json.Marshal(content)
	body := `{"choices":[{"message":{"content":` + string(raw) + `}}]}`
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		*hits++
		w.WriteHeader(status)
		fmt.Fprint(w, body)
	}))
	t.Cleanup(srv.Close)
	return srv
}

func TestRender_NilClientIsDeterministicOnly(t *testing.T) {
	b := Compose("LIA-9", "done", fixtureComments(), fixture())
	text, prose, err := Render(context.Background(), nil, b, fixtureComments())
	if err != nil || prose != "" || text != b.Text() {
		t.Fatalf("nil client: text %q, prose %q, err %v — want the plain brief", text, prose, err)
	}
}

// An empty thread is never sent to the LLM (a bare task's brief is
// complete without prose).
func TestRender_EmptyThreadZeroCalls(t *testing.T) {
	hits := new(int)
	srv := stubLLM(t, http.StatusOK, "prose", hits)
	b := Compose("LIA-1", "done", nil, []model.Event{
		fxEvent(1, fxNow, model.EventTaskMoved, "a", "LIA-1", map[string]any{"from": "backlog", "to": "ready"}),
	})
	if _, prose, err := Render(context.Background(), llm.New(srv.URL, "m", time.Second), b, nil); err != nil || prose != "" {
		t.Fatalf("empty thread: prose %q, err %v — want none", prose, err)
	}
	if *hits != 0 {
		t.Fatalf("LLM contacted %d times on an empty thread", *hits)
	}
}

func TestRender_StubAppendsProse(t *testing.T) {
	hits := new(int)
	var reqBody []byte
	canned := "The team verified the migration and closed the review gate."
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		*hits++
		raw, _ := io.ReadAll(r.Body)
		reqBody = raw
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprintf(w, `{"choices":[{"message":{"content":%q}}]}`, canned)
	}))
	t.Cleanup(srv.Close)

	b := Compose("LIA-9", "done", fixtureComments(), fixture())
	text, prose, err := Render(context.Background(), llm.New(srv.URL, "m", time.Second), b, fixtureComments())
	if err != nil {
		t.Fatalf("render: %v", err)
	}
	if *hits != 1 {
		t.Fatalf("LLM called %d times, want exactly 1", *hits)
	}
	if text != b.Text() {
		t.Fatalf("deterministic text must be unchanged by the LLM")
	}
	if prose != canned {
		t.Fatalf("prose = %q", prose)
	}
	body := string(reqBody)
	// The thread is the LLM's only input: the comment bodies are in, and
	// the facts section (the log spine) is never LLM-touched.
	if !strings.Contains(body, "Who can confirm the review-gate path?") {
		t.Fatalf("the comment thread was not sent to the LLM:\n%s", body)
	}
	if strings.Contains(body, "claimed by hermes") || strings.Contains(body, "approved review→done") {
		t.Fatalf("the facts section leaked into the LLM input:\n%s", body)
	}
}

func TestRender_LLMDownDegrades(t *testing.T) {
	hits := new(int)
	srv := stubLLM(t, http.StatusInternalServerError, "", hits)
	b := Compose("LIA-9", "done", fixtureComments(), fixture())
	text, prose, err := Render(context.Background(), llm.New(srv.URL, "m", time.Second), b, fixtureComments())
	if err == nil {
		t.Fatalf("LLM 500 must surface as an error")
	}
	if prose != "" || text != b.Text() {
		t.Fatalf("degraded render: prose %q — want the plain brief standing", prose)
	}
	if *hits != 1 {
		t.Fatalf("LLM called %d times, want 1 (no retry)", *hits)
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
