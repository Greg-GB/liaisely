// SPDX-License-Identifier: AGPL-3.0-only

// mention_unresolved_test.go — the failing-wake audit trail (M13,
// LIA-348, the mark retired by LIA-713, docs/llm-surfaces.md §4b):
// a comment's mention that resolves to no agent (and no account) in
// the board's scope writes a durable mention-unresolved event — the
// audit trail of a wake that went nowhere.
//
// The laws pinned here:
//   - the comment is never refused (a typo in a mention must not break
//     the comment);
//   - resolved mentions stay byte-for-byte on today's wake path (no new
//     event, no mark);
//   - the event names ONLY the unresolved names (sorted), one per
//     comment; body @names count (the `at` field is a single name on
//     every face), and email local-parts are not mentions;
//   - the event carries NO attention mark (LIA-713): an unresolved name
//     is unresolvable history, not a pending decision — a departed
//     agent never reads the board again, and a name never seen on the
//     board is more likely decorative prose (the decorative-@ class);
//   - a row carrying a legacy mention-unresolved mark (the pre-LIA-713
//     shape) has it cleared by the next sweep tick, and the clear is
//     stable (a further sweep writes nothing);
//   - the comment path never touches a stored mark of any class, and
//     the stats attention array carries no mention-unresolved entry.
//
// Clock: the fake clock starts at 2026-01-01T12:00:00Z.
package logic

import (
	"database/sql"
	"strings"
	"testing"
	"time"

	"github.com/Greg-GB/liaisely/internal/model"
	"github.com/Greg-GB/liaisely/internal/store"
)

// touchBoard makes name a board-roster agent: the agents-table row plus
// the per-board touch (the liveness surface the resolver reads).
func (e *env) touchBoard(t *testing.T, name string) {
	t.Helper()
	e.register(t, name)
	if err := store.TouchAgentBoard(e.ctx(), e.core.db, e.board, name, e.clock.now); err != nil {
		t.Fatalf("touch board %s: %v", name, err)
	}
}

// addAccount registers a mode B account (the second resolution surface).
func (e *env) addAccount(t *testing.T, name string) {
	t.Helper()
	if _, err := store.CreateAccount(e.ctx(), e.core.db, name, "tok-"+name, e.clock.now); err != nil {
		t.Fatalf("create account %s: %v", name, err)
	}
}

// mentionUnresolvedEvents returns the board's mention-unresolved events
// with seq > since.
func (e *env) mentionUnresolvedEvents(t *testing.T, since int64) []model.Event {
	t.Helper()
	var out []model.Event
	for _, ev := range e.events(t, since) {
		if ev.Kind == model.EventMentionUnresolved {
			out = append(out, ev)
		}
	}
	return out
}

// seedLegacyMark stamps a pre-LIA-713 mention-unresolved mark directly
// on the row (the stored-shape seed: the LIA-676 instance — a departed
// agent's name, the mark that lit forever and nothing could clear).
func (e *env) seedLegacyMark(t *testing.T, key, name string) {
	t.Helper()
	row, err := store.GetTaskByBoardKey(e.ctx(), e.core.db, e.board, key)
	if err != nil {
		t.Fatalf("get task %s: %v", key, err)
	}
	reason := "mention-unresolved: " + name + " since 2026-01-01T12:00:00Z"
	since := "2026-01-01T12:00:00Z"
	if err := store.WriteTx(e.ctx(), e.core.db, func(tx *sql.Tx) error {
		return store.SetAttention(e.ctx(), tx, row.ID, &reason, &since)
	}); err != nil {
		t.Fatalf("seed legacy mark: %v", err)
	}
}

func TestMentionUnresolvedEventNoMark(t *testing.T) {
	e := newEnv(t, longTTLWorkflow())
	e.touchBoard(t, "alice")
	key := e.add(t, "task", nil).Key
	e.move(t, key, "ready", "", "setup")
	before := e.lastSeq(t)

	// The comment lands (a typo in a mention must not break the
	// comment) ...
	cm, err := e.core.AddComment(e.ctx(), e.board, key, "anyone there?", "nosuch", "bob")
	if err != nil {
		t.Fatalf("comment refused: %v", err)
	}
	if cm.ID == 0 {
		t.Fatalf("comment did not land: %+v", cm)
	}
	// ... and the failing wake leaves its event, naming the unresolved
	// name and the comment (the durable audit trail).
	evs := e.mentionUnresolvedEvents(t, before)
	if len(evs) != 1 {
		t.Fatalf("mention-unresolved events = %d, want 1", len(evs))
	}
	ev := evs[0]
	d, ok := ev.Data.(map[string]any)
	if !ok {
		t.Fatalf("event data = %T, want object", ev.Data)
	}
	names, _ := d["names"].([]any)
	if len(names) != 1 || names[0] != "nosuch" {
		t.Fatalf("event names = %v, want [nosuch]", d["names"])
	}
	if d["comment_id"] != float64(cm.ID) {
		t.Fatalf("event comment_id = %v, want %d", d["comment_id"], cm.ID)
	}
	// ... and NO mark (LIA-713): a name off the board's roster is
	// unresolvable history, not a pending decision.
	task := e.task(t, key)
	if task.AttentionReason != nil {
		t.Fatalf("mark = %q, want none (unresolved names carry no mark)", markOf(task))
	}
}

func TestMentionUnresolvedResolvedNoEvent(t *testing.T) {
	e := newEnv(t, longTTLWorkflow())
	e.touchBoard(t, "alice")
	key := e.add(t, "task", nil).Key
	e.move(t, key, "ready", "", "setup")
	before := e.lastSeq(t)

	cm, err := e.core.AddComment(e.ctx(), e.board, key, "thanks for the review", "alice", "bob")
	if err != nil {
		t.Fatalf("comment refused: %v", err)
	}
	// Resolved mention: no new event kind, no mark — byte-for-byte
	// today's wake path.
	if evs := e.mentionUnresolvedEvents(t, before); len(evs) != 0 {
		t.Fatalf("resolved mention wrote %d mention-unresolved event(s)", len(evs))
	}
	var mentioned bool
	for _, ev := range e.events(t, before) {
		if ev.Kind == model.EventMentioned {
			d, _ := ev.Data.(map[string]any)
			if d["at"] == "alice" {
				mentioned = true
			}
		}
	}
	if !mentioned {
		t.Fatalf("the wake (mentioned) event is missing for the resolved at")
	}
	task := e.task(t, key)
	if task.AttentionReason != nil {
		t.Fatalf("mark = %q, want none", markOf(task))
	}
	_ = cm
}

func TestMentionUnresolvedTwoNames(t *testing.T) {
	e := newEnv(t, longTTLWorkflow())
	e.touchBoard(t, "alice")
	key := e.add(t, "task", nil).Key
	e.move(t, key, "ready", "", "setup")
	before := e.lastSeq(t)

	// One name resolves (the explicit at), one does not (the body):
	// the event names only the unresolved one.
	if _, err := e.core.AddComment(e.ctx(), e.board, key,
		"alice, cc @nosuch — see the thread", "alice", "bob"); err != nil {
		t.Fatalf("comment refused: %v", err)
	}
	evs := e.mentionUnresolvedEvents(t, before)
	if len(evs) != 1 {
		t.Fatalf("mention-unresolved events = %d, want 1", len(evs))
	}
	d, _ := evs[0].Data.(map[string]any)
	if names, _ := d["names"].([]any); len(names) != 1 || names[0] != "nosuch" {
		t.Fatalf("event names = %v, want [nosuch] only", d["names"])
	}
	task := e.task(t, key)
	if task.AttentionReason != nil {
		t.Fatalf("mark = %q, want none (unresolved names carry no mark)", markOf(task))
	}
}

func TestMentionUnresolvedBodyOnlyMention(t *testing.T) {
	e := newEnv(t, longTTLWorkflow())
	e.touchBoard(t, "alice")
	key := e.add(t, "task", nil).Key
	e.move(t, key, "ready", "", "setup")
	before := e.lastSeq(t)

	// No explicit at: the body scan carries the mention set. The email
	// local-part is not a mention; the bare @name is.
	if _, err := e.core.AddComment(e.ctx(), e.board, key,
		"mail foo@bar.com or ping @nosuch", "", "bob"); err != nil {
		t.Fatalf("comment refused: %v", err)
	}
	evs := e.mentionUnresolvedEvents(t, before)
	if len(evs) != 1 {
		t.Fatalf("mention-unresolved events = %d, want 1", len(evs))
	}
	d, _ := evs[0].Data.(map[string]any)
	if names, _ := d["names"].([]any); len(names) != 1 || names[0] != "nosuch" {
		t.Fatalf("event names = %v, want [nosuch] (email excluded)", d["names"])
	}
	// No explicit at: no wake event either (today's path).
	for _, ev := range e.events(t, before) {
		if ev.Kind == model.EventMentioned {
			t.Fatalf("a mentioned event was written without an at field")
		}
	}
	// And no mark: the body-mention failing wake is an event only.
	if e.task(t, key).AttentionReason != nil {
		t.Fatalf("mark = %q, want none", markOf(e.task(t, key)))
	}
}

func TestMentionNamesExtraction(t *testing.T) {
	cases := []struct {
		at, body string
		want     []string
	}{
		{"", "no mentions here", nil},
		{"alice", "", []string{"alice"}},
		{"", "ping @bob", []string{"bob"}},
		{"alice", "@alice and @bob", []string{"alice", "bob"}}, // dedupe at+body
		{"", "mail foo@bar.com, user@host.example", nil},       // emails are not mentions
		{"", "cc @bob_2-x and (at @carol).", []string{"bob_2-x", "carol"}},
		{"", "@9digit-start", nil}, // must start with a letter
	}
	for _, c := range cases {
		got := mentionNames(c.at, c.body)
		if len(got) != len(c.want) {
			t.Fatalf("mentionNames(%q, %q) = %v, want %v", c.at, c.body, got, c.want)
		}
		for i := range got {
			if got[i] != c.want[i] {
				t.Fatalf("mentionNames(%q, %q) = %v, want %v", c.at, c.body, got, c.want)
			}
		}
	}
}

func TestMentionUnresolvedLegacyMarkCleared(t *testing.T) {
	e := newEnv(t, longTTLWorkflow())
	key := e.add(t, "task", nil).Key
	e.move(t, key, "ready", "", "setup")
	// The LIA-676 shape: a mark on a departed agent's name (hermes left
	// the roster; the pre-LIA-713 sweep kept it lit forever, and nothing
	// could clear it — a dead name never comes to resolve).
	e.seedLegacyMark(t, key, "hermes")
	// The next sweep clears it: the class no longer computes, so the
	// stored mark no longer matches the row's desired mark.
	if n := e.sweep(t); n != 1 {
		t.Fatalf("first sweep changed %d rows, want 1 (the legacy clear)", n)
	}
	task := e.task(t, key)
	if task.AttentionReason != nil {
		t.Fatalf("mark = %q after the sweep, want cleared", markOf(task))
	}
	// The clear is stable: a further sweep writes nothing (no
	// re-light, no rewrite — the mark is gone, not deferred).
	e.clock.advance(3 * time.Hour)
	if n := e.sweep(t); n != 0 {
		t.Fatalf("second sweep changed %d rows, want 0 (the clear stands)", n)
	}
	if e.task(t, key).AttentionReason != nil {
		t.Fatalf("mark = %q after the second sweep, want none", markOf(e.task(t, key)))
	}
}

func TestMentionUnresolvedNoMarkAcrossSweeps(t *testing.T) {
	e := newEnv(t, longTTLWorkflow())
	key := e.add(t, "task", nil).Key
	e.move(t, key, "ready", "", "setup")
	if _, err := e.core.AddComment(e.ctx(), e.board, key, "hello?", "nosuch", "bob"); err != nil {
		t.Fatalf("comment refused: %v", err)
	}
	// No mark, ever: the failing wake is an event, not a mark.
	if e.task(t, key).AttentionReason != nil {
		t.Fatalf("mark set for an unresolved mention: %q", markOf(e.task(t, key)))
	}
	// The name later registers on the board: the row stays unmarked —
	// there was no mark to clear, and none appears (the old law's
	// "clears the tick a name comes to resolve" had nothing to clear).
	e.touchBoard(t, "nosuch")
	if n := e.sweep(t); n != 0 {
		t.Fatalf("sweep changed %d rows, want 0 (no mark to clear, none to set)", n)
	}
	if e.task(t, key).AttentionReason != nil {
		t.Fatalf("mark = %q after the name registered, want none", markOf(e.task(t, key)))
	}
}

func TestMentionUnresolvedNeverTouchesStoredMark(t *testing.T) {
	e := newEnv(t, longTTLWorkflow())
	e.touchBoard(t, "alice")
	key := e.add(t, "task", nil).Key
	e.move(t, key, "ready", "", "setup")
	e.claim(t, "alice") // the artifact patch is assignee-gated
	// A merged PR on the row: the merged-pr mark — a stronger class.
	if _, err := e.patchArtifacts(t, key,
		[]model.Artifact{{Kind: "pr", Ref: "7"}}, "alice"); err != nil {
		t.Fatalf("patch artifacts: %v", err)
	}
	mergedAt := time.Date(2026, 1, 1, 13, 0, 0, 0, time.UTC)
	e.report(t, key, model.PRFactReport{
		PR: "7", State: model.PRStateMerged, MergedAt: &mergedAt, MergeCommit: "deadbeef",
	}, "alice")
	e.sweep(t)
	task := e.task(t, key)
	if task.AttentionReason == nil || !strings.HasPrefix(*task.AttentionReason, "merged-pr:") {
		t.Fatalf("merged-pr mark = %q, want the merged-pr class", markOf(task))
	}
	before := e.lastSeq(t)
	// The failing wake still leaves its event ...
	if _, err := e.core.AddComment(e.ctx(), e.board, key, "hello?", "nosuch", "bob"); err != nil {
		t.Fatalf("comment refused: %v", err)
	}
	if evs := e.mentionUnresolvedEvents(t, before); len(evs) != 1 {
		t.Fatalf("mention-unresolved events = %d, want 1", len(evs))
	}
	// ... and the comment path writes NO mark at all (LIA-713): the
	// stored mark is byte-identical after the comment.
	after := e.task(t, key)
	if after.AttentionReason == nil || *after.AttentionReason != *task.AttentionReason {
		t.Fatalf("mark changed: %q → %q", markOf(task), markOf(after))
	}
	// The sweep agrees: the stronger class stands, nothing else fires.
	if n := e.sweep(t); n != 0 {
		t.Fatalf("sweep changed %d rows, want 0 (merged-pr stands)", n)
	}
}

func TestMentionUnresolvedNotInStatsAttention(t *testing.T) {
	e := newEnv(t, longTTLWorkflow())
	key := e.add(t, "task", nil).Key
	e.move(t, key, "ready", "", "setup")
	if _, err := e.core.AddComment(e.ctx(), e.board, key, "hello?", "nosuch", "bob"); err != nil {
		t.Fatalf("comment refused: %v", err)
	}
	// The event does not surface in the stats attention array (no
	// mark, no attention).
	st, err := e.core.Stats(e.ctx())
	if err != nil {
		t.Fatalf("stats: %v", err)
	}
	for _, k := range st.Attention {
		if k == key {
			t.Fatalf("stats attention = %v, carries the row: an unresolved mention is an event, not a mark", st.Attention)
		}
	}
	// The pre-LIA-713 shape (a stored mark) surfaces until the sweep
	// clears it, and is gone after.
	key2 := e.add(t, "task two", nil).Key
	e.move(t, key2, "ready", "", "setup")
	e.seedLegacyMark(t, key2, "hermes")
	st, err = e.core.Stats(e.ctx())
	if err != nil {
		t.Fatalf("stats: %v", err)
	}
	found := false
	for _, k := range st.Attention {
		if k == key2 {
			found = true
		}
	}
	if !found {
		t.Fatalf("stats attention = %v, want the legacy-marked row %q before the sweep", st.Attention, key2)
	}
	e.sweep(t)
	st, err = e.core.Stats(e.ctx())
	if err != nil {
		t.Fatalf("stats: %v", err)
	}
	for _, k := range st.Attention {
		if k == key2 {
			t.Fatalf("stats attention = %v, still carries the legacy-marked row after the sweep", st.Attention)
		}
	}
}

func TestMentionUnresolvedDecorativeAt(t *testing.T) {
	e := newEnv(t, longTTLWorkflow())
	e.touchBoard(t, "alice")
	key := e.add(t, "task", nil).Key
	e.move(t, key, "ready", "", "setup")
	before := e.lastSeq(t)

	// The LIA-697 shape: prose with a decorative @ (a field name with
	// an @ in it) — a name never seen on this board. The extractor
	// reads it as a mention, the audit trail records it, and the mark
	// does not light (a never-seen name is more likely prose than a
	// wake).
	if _, err := e.core.AddComment(e.ctx(), e.board, key,
		"the web renderer shows @at and ignores comment_id", "alice", "bob"); err != nil {
		t.Fatalf("comment refused: %v", err)
	}
	evs := e.mentionUnresolvedEvents(t, before)
	if len(evs) != 1 {
		t.Fatalf("mention-unresolved events = %d, want 1", len(evs))
	}
	d, _ := evs[0].Data.(map[string]any)
	if names, _ := d["names"].([]any); len(names) != 1 || names[0] != "at" {
		t.Fatalf("event names = %v, want [at]", d["names"])
	}
	task := e.task(t, key)
	if task.AttentionReason != nil {
		t.Fatalf("mark = %q, want none (decorative-@ prose carries no mark)", markOf(task))
	}
}

func TestMentionUnresolvedAccountResolves(t *testing.T) {
	e := newEnv(t, longTTLWorkflow())
	e.addAccount(t, "owner1")
	key := e.add(t, "task", nil).Key
	e.move(t, key, "ready", "", "setup")
	before := e.lastSeq(t)

	// A mode B account is a resolution surface: the mention lands
	// somewhere, no failing-wake event.
	if _, err := e.core.AddComment(e.ctx(), e.board, key, "for the owner", "owner1", "bob"); err != nil {
		t.Fatalf("comment refused: %v", err)
	}
	if evs := e.mentionUnresolvedEvents(t, before); len(evs) != 0 {
		t.Fatalf("account mention wrote %d mention-unresolved event(s)", len(evs))
	}
	if e.task(t, key).AttentionReason != nil {
		t.Fatalf("mark set for a resolved (account) mention")
	}
}
