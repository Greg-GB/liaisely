// SPDX-License-Identifier: AGPL-3.0-only

package briefing

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/Greg-GB/liaisely/internal/model"
)

func strp(s string) *string { return &s }

// fixtureTask is the briefing's task: blocked by two (one row present in
// the task set, one absent), blocking two of its own.
func fixtureTask() *model.Task {
	return &model.Task{
		Key:       "T-1",
		Title:     "the briefing's task",
		Status:    "in_progress",
		Assignee:  "hermes",
		BlockedBy: []string{"T-2", "T-9"},
	}
}

// fixtureTasks is the board's task set: the two blockers (T-9 is absent —
// the ref is real, the row is not in the set) and the two blockees.
func fixtureTasks() []model.Task {
	return []model.Task{
		{Key: "T-2", Status: "ready", Assignee: "opencode", BlockedBy: []string{}},
		{Key: "T-3", Status: "in_progress", Assignee: "", BlockedBy: []string{"T-1"}},
		{Key: "T-4", Status: "done", Assignee: "greg", BlockedBy: []string{"T-1", "T-2"}},
	}
}

func fixtureEvents() []model.Event {
	// The fixture clock is PINNED, not time.Now: TestNoLLMDeterministic
	// composes twice from freshly-built fixtures and compares the
	// marshaled bytes — a live clock straddling a second boundary
	// between the two builds is a legitimate byte difference (the flake
	// found in the 2026-12-29 bar run: the window is microseconds wide,
	// but over a CI history it fires). The composer never reads the wall
	// clock — the events' At is pack payload — so a fixed date makes
	// every fixture consumer deterministic by construction.
	now := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	return []model.Event{
		{Seq: 1, At: now, Board: "b", Task: strp("T-1"), Kind: model.EventTaskCreated, Actor: "hermes"},
		{Seq: 2, At: now, Board: "b", Task: strp("T-1"), Kind: model.EventTaskMoved, Actor: "hermes"},
	}
}

func fixtureLaw() *model.LawSummary {
	return &model.LawSummary{
		Claim:  model.ClaimConf{From: "ready", To: "in_progress", TTLMin: 30, MaxHeld: 1},
		Review: model.ReviewConf{GatedBy: "done"},
	}
}

// lawEqual is the LawSummary's deep equality: the struct embeds a
// ReviewConf that carries a slice (the routing table, R2) — a slice
// field makes the struct non-comparable, so the law's equality is its
// canonical JSON (the wire shape is the identity).
func lawEqual(a, b model.LawSummary) bool {
	aJSON, _ := json.Marshal(a)
	bJSON, _ := json.Marshal(b)
	return string(aJSON) == string(bJSON)
}

// TestPackShape pins the pack: the task, the dependency summaries (each
// blocker and each blocked dependent: key, status, assignee — blockers
// in the task's declared order, blockees in the task set's order), the
// events, the law. A blocker whose row the task set lacks is named with
// status "unknown" (the pack degrades a dependency, never drops it).
func TestPackShape(t *testing.T) {
	p := Compose(fixtureTask(), fixtureTasks(), fixtureEvents(), fixtureLaw(), nil)
	if p.Task == nil || p.Task.Key != "T-1" {
		t.Fatalf("pack carries no task: %+v", p)
	}
	wantBlockers := []model.DepRef{
		{Key: "T-2", Status: "ready", Assignee: "opencode"},
		{Key: "T-9", Status: "unknown", Assignee: ""},
	}
	if len(p.Blockers) != len(wantBlockers) {
		t.Fatalf("blockers: got %+v, want %+v", p.Blockers, wantBlockers)
	}
	for i := range wantBlockers {
		if p.Blockers[i] != wantBlockers[i] {
			t.Fatalf("blockers[%d]: got %+v, want %+v", i, p.Blockers[i], wantBlockers[i])
		}
	}
	wantBlockees := []model.DepRef{
		{Key: "T-3", Status: "in_progress", Assignee: ""},
		{Key: "T-4", Status: "done", Assignee: "greg"},
	}
	if len(p.Blockees) != len(wantBlockees) {
		t.Fatalf("blockees: got %+v, want %+v", p.Blockees, wantBlockees)
	}
	for i := range wantBlockees {
		if p.Blockees[i] != wantBlockees[i] {
			t.Fatalf("blockees[%d]: got %+v, want %+v", i, p.Blockees[i], wantBlockees[i])
		}
	}
	if len(p.Events) != 2 || p.Events[1].Seq != 2 {
		t.Fatalf("events: got %+v", p.Events)
	}
	if !lawEqual(p.Law, *fixtureLaw()) {
		t.Fatalf("law: got %+v", p.Law)
	}
	// No notes: the Related work section is the empty slice (never nil —
	// the wire is [] on every face).
	if p.RelatedWork == nil || len(p.RelatedWork) != 0 {
		t.Fatalf("related work: %+v, want the empty slice", p.RelatedWork)
	}
}

// TestBareTask pins the bare shape: no dependencies, no events, no
// notes → empty slices (never nil — the wire is [] on every face), the
// law passes through.
func TestBareTask(t *testing.T) {
	p := Compose(&model.Task{Key: "T-1"}, nil, nil, fixtureLaw(), nil)
	if p.Blockers == nil || len(p.Blockers) != 0 {
		t.Fatalf("bare blockers: %+v", p.Blockers)
	}
	if p.Blockees == nil || len(p.Blockees) != 0 {
		t.Fatalf("bare blockees: %+v", p.Blockees)
	}
	if p.Events == nil || len(p.Events) != 0 {
		t.Fatalf("bare events: %+v", p.Events)
	}
	if p.RelatedWork == nil || len(p.RelatedWork) != 0 {
		t.Fatalf("bare related work: %+v, want the empty slice", p.RelatedWork)
	}
	if !lawEqual(p.Law, *fixtureLaw()) {
		t.Fatalf("law: got %+v", p.Law)
	}
}

// TestNoLLMDeterministic pins the no-LLM default (the row's law): the
// deterministic path never calls the LLM substrate — the composer takes
// no context, no client, no LLM config (its signature is the pin), and
// the same values compose to the same bytes, every time.
func TestNoLLMDeterministic(t *testing.T) {
	notes := []model.Note{{Key: "NT-1", TaskKey: "T-2", Title: "one", Body: "T-1 was done first"}}
	a, _ := json.Marshal(Compose(fixtureTask(), fixtureTasks(), fixtureEvents(), fixtureLaw(), notes))
	b, _ := json.Marshal(Compose(fixtureTask(), fixtureTasks(), fixtureEvents(), fixtureLaw(), notes))
	if string(a) != string(b) {
		t.Fatalf("the same values composed to different bytes:\n%s\nvs\n%s", a, b)
	}
}

// relatedFixture is the ranking fixture: the briefing's task T-1 (paths
// ["a/*"], parent P-1, label x, a description that names T-5) beside six
// done tasks, one per relation class — and one with no relation at all.
func relatedFixture() (*model.Task, []model.Task, []model.Note) {
	task := &model.Task{
		Key:         "T-1",
		Title:       "the briefing's task",
		Description: "see T-5 for context",
		Paths:       []string{"a/*"},
		Parent:      strp("P-1"),
		Labels:      []string{"x"},
	}
	tasks := []model.Task{
		{Key: "T-2", Paths: []string{"a/*"}}, // tier 0: shared glob
		{Key: "T-3", Parent: strp("P-1")},    // tier 1: same parent
		{Key: "T-4"},                         // tier 2: its note's body names T-1
		{Key: "T-5"},                         // tier 2: T-1's description names it
		{Key: "T-6", Labels: []string{"x"}},  // tier 3: label overlap
		{Key: "T-7"},                         // no relation
	}
	notes := []model.Note{
		{Key: "NT-1", TaskKey: "T-2", Title: "two", Body: "independent work"},
		{Key: "NT-2", TaskKey: "T-3", Title: "three", Body: "independent work"},
		{Key: "NT-3", TaskKey: "T-4", Title: "four", Body: "T-1 was the parent of this work"},
		{Key: "NT-4", TaskKey: "T-5", Title: "five", Body: "independent work"},
		{Key: "NT-5", TaskKey: "T-6", Title: "six", Body: "independent work"},
		{Key: "NT-6", TaskKey: "T-7", Title: "seven", Body: "independent work"},
	}
	return task, tasks, notes
}

// TestRelatedRanking pins the Related work law (docs/engine-features.md,
// LIA-748 PR 2): the four relation classes in strength order — shares a
// paths glob > same parent > key cross-referenced in either direction's
// text > label overlap — with the note key as the tie-break, and a note
// with no relation excluded (the section is the relations; the budget
// belongs to the strongest of them).
func TestRelatedRanking(t *testing.T) {
	task, tasks, notes := relatedFixture()
	p := Compose(task, tasks, nil, fixtureLaw(), notes)
	want := []string{"NT-1", "NT-2", "NT-3", "NT-4", "NT-5"}
	if len(p.RelatedWork) != len(want) {
		t.Fatalf("related work: got %d entries (%+v), want %d", len(p.RelatedWork), p.RelatedWork, len(want))
	}
	for i, k := range want {
		if p.RelatedWork[i].Key != k {
			t.Fatalf("related[%d] = %s, want %s (full: %+v)", i, p.RelatedWork[i].Key, k, p.RelatedWork)
		}
	}
	// The cross-referenced entries carry the right task keys.
	if p.RelatedWork[2].Task != "T-4" || p.RelatedWork[3].Task != "T-5" {
		t.Fatalf("cross-ref entries: %+v", p.RelatedWork[2:4])
	}
	// The unrelated note (NT-6) is not related work.
	for _, r := range p.RelatedWork {
		if r.Key == "NT-6" {
			t.Fatalf("the unrelated note NT-6 entered the section: %+v", p.RelatedWork)
		}
	}
}

// TestRelatedBudget pins the budget law: the section fills the ~10 KB
// budget, strongest relation first; a body that does not fit is
// truncated at a word boundary (the ellipsis marks it); an entry whose
// shell no longer fits ends the section.
func TestRelatedBudget(t *testing.T) {
	body := strings.Repeat("word ", 1000) // 5000 chars
	task := &model.Task{Key: "T-1", Labels: []string{"x"}}
	tasks := []model.Task{
		{Key: "T-2", Labels: []string{"x"}},
		{Key: "T-3", Labels: []string{"x"}},
		{Key: "T-4", Labels: []string{"x"}},
		{Key: "T-5", Labels: []string{"x"}},
	}
	mk := func(key, taskKey, title string) model.Note {
		return model.Note{Key: key, TaskKey: taskKey, Title: title, Body: body}
	}
	notes := []model.Note{mk("NT-1", "T-2", "one"), mk("NT-2", "T-3", "two"), mk("NT-3", "T-4", "three"), mk("NT-4", "T-5", "four")}
	p := Compose(task, tasks, nil, fixtureLaw(), notes)
	if len(p.RelatedWork) != 3 {
		t.Fatalf("budget: got %d entries, want 3 (the fourth's shell no longer fits): %+v", len(p.RelatedWork), p.RelatedWork)
	}
	// The first two bodies fit whole; the third is truncated.
	if p.RelatedWork[0].Body != body || p.RelatedWork[1].Body != body {
		t.Fatalf("first two bodies must be whole: %d, %d chars", len(p.RelatedWork[0].Body), len(p.RelatedWork[1].Body))
	}
	if p.RelatedWork[2].Body == body {
		t.Fatal("the third body was not truncated")
	}
	if !strings.HasSuffix(p.RelatedWork[2].Body, "…") {
		t.Fatalf("the truncation must carry the ellipsis: %q", p.RelatedWork[2].Body)
	}
	// The cut is on a word boundary: the last full word before the
	// ellipsis is "word".
	stem := strings.TrimSuffix(p.RelatedWork[2].Body, "…")
	if !strings.HasSuffix(stem, "word") {
		t.Fatalf("the truncation is not on a word boundary: %q", stem)
	}
	// The pack fits its budget (the entry cost law: shell + body).
	total := 0
	for _, r := range p.RelatedWork {
		total += len(r.Key) + len(r.Task) + len(r.Title) + relatedEntryOverhead + len(r.Body)
	}
	if total > relatedBudget {
		t.Fatalf("the section exceeds its budget: %d > %d", total, relatedBudget)
	}
}

// TestRelatedAbsentRow pins the degradation: a note whose task row the
// task set does not carry keeps only the text relation (the body's
// mention of the briefing's task) — the pack degrades a note, never
// drops it with an error; a note with neither row nor text relation is
// not related work.
func TestRelatedAbsentRow(t *testing.T) {
	task := &model.Task{Key: "T-1"}
	notes := []model.Note{
		{Key: "NT-1", TaskKey: "T-9", Title: "orphan one", Body: "T-1 taught this"},
		{Key: "NT-2", TaskKey: "T-10", Title: "orphan two", Body: "independent work"},
	}
	p := Compose(task, nil, nil, fixtureLaw(), notes)
	if len(p.RelatedWork) != 1 || p.RelatedWork[0].Key != "NT-1" {
		t.Fatalf("degraded notes: %+v, want NT-1 alone", p.RelatedWork)
	}
}

// TestTruncateWord pins the strict-cap law: the ellipsis sits INSIDE
// the cap (a truncated result never exceeds cap bytes), the cut is on
// a word boundary, and a cap below the ellipsis yields the ellipsis
// alone (the defensive branch — the budget loop breaks before calling
// with a cap below three).
func TestTruncateWord(t *testing.T) {
	s := strings.Repeat("word ", 10) // 50 bytes
	if got := truncateWord(s, 50); got != s {
		t.Fatalf("no truncation under the cap: %q", got)
	}
	if got := truncateWord(s, 8); got != "word…" {
		t.Fatalf("cap 8: %q, want word… (the word boundary at the cut)", got)
	}
	if got := truncateWord(s, 2); got != "…" {
		t.Fatalf("cap below the ellipsis: %q, want the ellipsis alone", got)
	}
	got := truncateWord(s, 10)
	if len(got) > 10 {
		t.Fatalf("the truncation exceeds its cap: %d bytes in %q", len(got), got)
	}
	if !strings.HasSuffix(got, "…") || !strings.HasSuffix(strings.TrimSuffix(got, "…"), "word") {
		t.Fatalf("the truncation is not on a word boundary: %q", got)
	}
}

// TestRelatedMentions pins the word-boundary match: "T-1" is
// mentioned at a string edge and between non-word characters, but not
// inside "T-12" (the digit after is a word character) or "XT-1" (the
// letter before is).
func TestRelatedMentions(t *testing.T) {
	cases := []struct {
		text, key string
		want      bool
	}{
		{"T-1 done first", "T-1", true},
		{"done T-1", "T-1", true},
		{"(T-1) done", "T-1", true},
		{"T-12 done first", "T-1", false},
		{"XT-1 done first", "T-1", false},
		{"done first", "T-1", false},
		{"", "T-1", false},
		{"T-1", "", false},
	}
	for _, c := range cases {
		if got := mentions(c.text, c.key); got != c.want {
			t.Fatalf("mentions(%q, %q) = %v, want %v", c.text, c.key, got, c.want)
		}
	}
}
