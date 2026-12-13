// SPDX-License-Identifier: AGPL-3.0-only

// event_test.go — U14 (activity-log completeness, long-poll), U15 (mentions).
// See plan §25.1.
package logic

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/Greg-GB/liaisely/internal/model"
)

// U14 — the log is complete and gapless: every state change lands as exactly
// one event with a strictly increasing global seq, and the heartbeat (claim
// while holding) writes none.
func TestU14EventCompleteness(t *testing.T) {
	e := newEnv(t, model.W1Default)
	key := e.add(t, "t1", func(s *model.TaskSpec) { s.Reviewer = "bob" }).Key
	e.move(t, key, "ready", "", "alice")
	e.claim(t, "alice")
	// Heartbeat (claim while still holding the in_progress task) must
	// refresh the TTL and write NO event. (Once the task is in the review
	// role it is no longer "held" for claim purposes — see HeldTaskOf.)
	if seq := e.lastSeq(t); seq != 6 {
		t.Fatalf("last seq: %d", seq)
	}
	if res := e.claim(t, "alice"); !res.Held {
		t.Fatalf("expected held: %+v", res)
	}
	if seq := e.lastSeq(t); seq != 6 {
		t.Fatalf("heartbeat wrote an event: seq now %d", seq)
	}
	// The named reviewer is modeled as connected: the move-to-review's
	// delivery outcome is a delivered ack, not a not-reached (this test
	// pins completeness, not the reachability path).
	e.core.RegisterChannel(e.board, "bob")
	e.move(t, key, "review", "submitted", "alice")

	evs := e.events(t, 0)
	want := []model.EventKind{
		model.EventBoardCreated, // the harness creates the board
		model.EventTaskCreated,
		model.EventTaskMoved,     // backlog → ready
		model.EventFallbackFired, // the unassigned ready entry: the fallback rung (Ch 2)
		model.EventDelivered,     // the move-to-ready's delivery outcome (Ch 1+3)
		model.EventClaimed,
		model.EventTaskMoved, // in_progress → review
		model.EventMentioned, // the review-entry ping: the named reviewer (LIA-697)
		model.EventDelivered, // the move-to-review's delivery outcome (to the reviewer)
	}
	if len(evs) != len(want) {
		t.Fatalf("event count: got %d want %d: %+v", len(evs), len(evs), want)
	}
	for i, ev := range evs {
		if ev.Seq != int64(i+1) {
			t.Fatalf("seq gap: got %d want %d", ev.Seq, i+1)
		}
		if ev.Kind != want[i] {
			t.Fatalf("seq %d: kind %s want %s", ev.Seq, ev.Kind, want[i])
		}
	}
	// The claimed event carries the claim TTL (JSON numbers are float64).
	if d, ok := evs[5].Data.(map[string]any); !ok || d["ttl_min"] != float64(30) {
		t.Fatalf("claimed event data: %+v", evs[5].Data)
	}

	// The review move (and its reviewer wake) committed after the
	// heartbeat: seq is exactly 9.
	if seq := e.lastSeq(t); seq != 9 {
		t.Fatalf("last seq: %d", seq)
	}
}

// U14 — WaitEvents: a cursor at the tail waits the full bound and returns an
// empty page with the current last seq; a commit during the wait wakes the
// waiter; timeout ≤ 0 is a pure snapshot that never blocks.
func TestU14WaitEvents(t *testing.T) {
	e := newEnv(t, model.W1Default)

	since := e.lastSeq(t)
	start := time.Now()
	page, err := e.core.WaitEvents(e.ctx(), e.board, since, 300*time.Millisecond)
	if err != nil {
		t.Fatalf("quiet wait: %v", err)
	}
	if len(page.Items) != 0 || page.LastSeq != since {
		t.Fatalf("quiet wait result: %+v", page)
	}
	if elapsed := time.Since(start); elapsed < 250*time.Millisecond {
		t.Fatalf("returned before the timeout bound: %v", elapsed)
	}

	// A commit during the wait wakes it early with the new event.
	go func() {
		time.Sleep(50 * time.Millisecond)
		e.add(t, "late", nil)
	}()
	page, err = e.core.WaitEvents(e.ctx(), e.board, since, 5*time.Second)
	if err != nil {
		t.Fatalf("woken wait: %v", err)
	}
	if len(page.Items) != 1 || page.Items[0].Kind != model.EventTaskCreated {
		t.Fatalf("woken wait result: %+v", page)
	}

	// Snapshot (since=0): the whole log of this board — board-created and
	// the late task-created — returned immediately, no blocking.
	page, err = e.core.WaitEvents(e.ctx(), e.board, 0, 0)
	if err != nil {
		t.Fatalf("snapshot: %v", err)
	}
	if len(page.Items) != 2 || page.LastSeq != 2 {
		t.Fatalf("snapshot: %+v", page)
	}
}

// LIA-652 — the cursorless read is the TAIL: a new client asking "what is
// happening" gets the most recent MaxEventBatch events, not the log's
// first day. On a mature log (500 tasks: 501 events) the cursorless read
// returns 302..501; an explicit cursor (since=300) keeps the head replay
// untouched (301..500); the filtered cursorless read is the tail of the
// filtered stream (the same law, filter-scoped).
func TestLIA652CursorlessTail(t *testing.T) {
	e := newEnv(t, model.W1Default)
	for i := 0; i < 500; i++ {
		e.add(t, fmt.Sprintf("t%03d", i), nil)
	}
	if seq := e.lastSeq(t); seq != 501 {
		t.Fatalf("setup: last seq %d, want 501", seq)
	}

	// The cursorless read (since=0): the tail of the log — the last 200
	// (302..501), chronological — not the head (1..200).
	page, err := e.core.WaitEvents(e.ctx(), e.board, 0, 0)
	if err != nil {
		t.Fatalf("cursorless: %v", err)
	}
	if len(page.Items) != 200 || page.Items[0].Seq != 302 || page.Items[199].Seq != 501 {
		t.Fatalf("cursorless window: %d items, first %d, last %d",
			len(page.Items), page.Items[0].Seq, page.Items[len(page.Items)-1].Seq)
	}
	if page.LastSeq != 501 {
		t.Fatalf("last seq: %+v", page)
	}

	// The explicit cursor is untouched: since=300 replays 301..500.
	page, err = e.core.WaitEvents(e.ctx(), e.board, 300, 0)
	if err != nil {
		t.Fatalf("cursor: %v", err)
	}
	if len(page.Items) != 200 || page.Items[0].Seq != 301 || page.Items[199].Seq != 500 {
		t.Fatalf("cursor window: %d items, first %d, last %d",
			len(page.Items), page.Items[0].Seq, page.Items[len(page.Items)-1].Seq)
	}

	// The filtered cursorless read is the tail of the FILTERED stream:
	// the task-created events are 2..501, so its tail 200 is 302..501.
	page, err = e.core.WaitEventsFiltered(e.ctx(), e.board, 0, 0, model.EventFilter{
		Kind: string(model.EventTaskCreated),
	})
	if err != nil {
		t.Fatalf("filtered cursorless: %v", err)
	}
	if len(page.Items) != 200 || page.Items[0].Seq != 302 || page.Items[199].Seq != 501 {
		t.Fatalf("filtered cursorless window: %d items, first %d, last %d",
			len(page.Items), page.Items[0].Seq, page.Items[len(page.Items)-1].Seq)
	}
}

// U15 — a comment with @ produces a commented event PLUS a mentioned event
// (so the mention shows in the mentioned agent's stream); without @, only
// the commented event.
func TestU15Mention(t *testing.T) {
	e := newEnv(t, model.W1Default)
	key := e.add(t, "t", nil).Key
	e.touchBoard(t, "bob")                 // a registered target: this test pins the wake pair, not the failing wake (LIA-348)
	e.core.RegisterChannel(e.board, "bob") // bob is connected: the mention's delivery outcome is a delivered ack
	seq0 := e.lastSeq(t)

	c, err := e.core.AddComment(e.ctx(), e.board, key, "handoff: spec attached", "bob", "alice")
	if err != nil {
		t.Fatalf("comment: %v", err)
	}
	if c.At == nil || *c.At != "bob" {
		t.Fatalf("comment at: %+v", c)
	}
	evs := e.events(t, seq0)
	if len(evs) != 3 || evs[0].Kind != model.EventCommented || evs[1].Kind != model.EventMentioned || evs[2].Kind != model.EventDelivered {
		t.Fatalf("mention events: %+v", evs)
	}
	if d, ok := evs[1].Data.(map[string]any); !ok || d["at"] != "bob" {
		t.Fatalf("mention event data: %+v", evs[1].Data)
	}

	// No @ → a single commented event.
	seq1 := e.lastSeq(t)
	if _, err := e.core.AddComment(e.ctx(), e.board, key, "note to self", "", "alice"); err != nil {
		t.Fatalf("comment: %v", err)
	}
	if evs := e.events(t, seq1); len(evs) != 1 || evs[0].Kind != model.EventCommented {
		t.Fatalf("plain comment events: %+v", evs)
	}

	// An empty body is a request error.
	if _, err := e.core.AddComment(e.ctx(), e.board, key, "   ", "", "alice"); err == nil {
		t.Fatal("empty comment accepted")
	} else if code := e.code(t, err); code != model.CodeBadRequest {
		t.Fatalf("got %s", code)
	}
}

// U19 — EventsSnapshot: the filtered, non-waiting read of the log. Pins
// the tail window (last N of the FILTERED stream, returned chronological),
// the since window, kind/actor equality filters (unknown value = empty
// page, not an error), the mutual-exclusion and non-negative laws, and the
// min(Tail, Limit) cap.
func TestU19EventsSnapshot(t *testing.T) {
	e := newEnv(t, model.W1Default)
	key := e.add(t, "t1", nil).Key
	e.move(t, key, "ready", "", "alice")
	e.claim(t, "alice")
	e.touchBoard(t, "bob")                 // a registered target: the setup's event count is the point (LIA-348)
	e.core.RegisterChannel(e.board, "bob") // bob is connected: the mention's delivery outcome is a delivered ack
	if _, err := e.core.AddComment(e.ctx(), e.board, key, "hi bob", "bob", "alice"); err != nil {
		t.Fatalf("comment: %v", err)
	}
	if _, err := e.core.AddComment(e.ctx(), e.board, key, "note", "", "bob"); err != nil {
		t.Fatalf("comment: %v", err)
	}
	// Board log: board-created(1), task-created(2), task-moved(3),
	// fallback-fired(4), delivered(5), claimed(6), commented(7),
	// mentioned(8), delivered(9), commented(10).
	all := e.events(t, 0)
	if len(all) != 10 {
		t.Fatalf("setup: %d events, want 10", len(all))
	}

	// Tail: the last 3 events, chronological (8,9,10).
	page, err := e.core.EventsSnapshot(e.ctx(), model.EventFilter{Board: e.board, Tail: 3})
	if err != nil {
		t.Fatalf("tail: %v", err)
	}
	if len(page.Items) != 3 || page.Items[0].Seq != 8 || page.Items[1].Seq != 9 || page.Items[2].Seq != 10 {
		t.Fatalf("tail window: %+v", page)
	}
	if page.LastSeq != 10 {
		t.Fatalf("last seq: %+v", page)
	}

	// Since: events after 4 (5,6,7,8,9,10), the default window.
	page, err = e.core.EventsSnapshot(e.ctx(), model.EventFilter{Board: e.board, Since: 4})
	if err != nil {
		t.Fatalf("since: %v", err)
	}
	if len(page.Items) != 6 || page.Items[0].Seq != 5 {
		t.Fatalf("since window: %+v", page)
	}

	// Kind: only the commented events (7,10).
	page, err = e.core.EventsSnapshot(e.ctx(), model.EventFilter{Board: e.board, Kind: string(model.EventCommented)})
	if err != nil {
		t.Fatalf("kind: %v", err)
	}
	if len(page.Items) != 2 || page.Items[0].Seq != 7 || page.Items[1].Seq != 10 {
		t.Fatalf("kind filter: %+v", page)
	}

	// Actor: bob's single event (10).
	page, err = e.core.EventsSnapshot(e.ctx(), model.EventFilter{Board: e.board, Actor: "bob"})
	if err != nil {
		t.Fatalf("actor: %v", err)
	}
	if len(page.Items) != 1 || page.Items[0].Seq != 10 {
		t.Fatalf("actor filter: %+v", page)
	}

	// Filters compose: commented AND alice → seq 7 only.
	page, err = e.core.EventsSnapshot(e.ctx(), model.EventFilter{Board: e.board, Kind: string(model.EventCommented), Actor: "alice"})
	if err != nil {
		t.Fatalf("kind+actor: %v", err)
	}
	if len(page.Items) != 1 || page.Items[0].Seq != 7 {
		t.Fatalf("composed filters: %+v", page)
	}

	// Tail of the FILTERED stream: tail 3 of {commented} = both (7,10).
	page, err = e.core.EventsSnapshot(e.ctx(), model.EventFilter{Board: e.board, Tail: 3, Kind: string(model.EventCommented)})
	if err != nil {
		t.Fatalf("tail+kind: %v", err)
	}
	if len(page.Items) != 2 || page.Items[0].Seq != 7 || page.Items[1].Seq != 10 {
		t.Fatalf("filtered tail: %+v", page)
	}

	// The limit caps the tail window: tail 3, limit 2 → the last 2 (9,10).
	page, err = e.core.EventsSnapshot(e.ctx(), model.EventFilter{Board: e.board, Tail: 3, Limit: 2})
	if err != nil {
		t.Fatalf("tail+limit: %v", err)
	}
	if len(page.Items) != 2 || page.Items[0].Seq != 9 || page.Items[1].Seq != 10 {
		t.Fatalf("tail cap: %+v", page)
	}

	// An unknown kind matches nothing (a filter, not a validation).
	page, err = e.core.EventsSnapshot(e.ctx(), model.EventFilter{Board: e.board, Kind: "no-such-kind"})
	if err != nil {
		t.Fatalf("unknown kind: %v", err)
	}
	if len(page.Items) != 0 || page.LastSeq != 10 {
		t.Fatalf("unknown kind result: %+v", page)
	}

	// Task: the task's events (2..10), chronological; board-scoped.
	page, err = e.core.EventsSnapshot(e.ctx(), model.EventFilter{Board: e.board, Task: key})
	if err != nil {
		t.Fatalf("task filter: %v", err)
	}
	if len(page.Items) != 9 || page.Items[0].Seq != 2 || page.Items[8].Seq != 10 {
		t.Fatalf("task filter: %+v", page)
	}
	// Unscoped, the key resolves across boards (the board-created event
	// has no task — it stays excluded by the task_id join).
	page, err = e.core.EventsSnapshot(e.ctx(), model.EventFilter{Task: key})
	if err != nil {
		t.Fatalf("unscoped task filter: %v", err)
	}
	if len(page.Items) != 9 || page.Items[0].Seq != 2 {
		t.Fatalf("unscoped task filter: %+v", page)
	}
	// An unknown task key matches nothing (a filter, not a validation).
	page, err = e.core.EventsSnapshot(e.ctx(), model.EventFilter{Board: e.board, Task: "NOPE-9"})
	if err != nil {
		t.Fatalf("unknown task: %v", err)
	}
	if len(page.Items) != 0 {
		t.Fatalf("unknown task result: %+v", page)
	}
	// Task composes with kind: the task's commented events (7,10).
	page, err = e.core.EventsSnapshot(e.ctx(), model.EventFilter{Board: e.board, Task: key, Kind: string(model.EventCommented)})
	if err != nil {
		t.Fatalf("task+kind: %v", err)
	}
	if len(page.Items) != 2 || page.Items[0].Seq != 7 || page.Items[1].Seq != 10 {
		t.Fatalf("task+kind: %+v", page)
	}
	// The task-filtered tail: the last 2 of the task's events (9,10) —
	// the pack's activity read (newest 20, window order chronological on
	// the wire).
	page, err = e.core.EventsSnapshot(e.ctx(), model.EventFilter{Board: e.board, Task: key, Tail: 2})
	if err != nil {
		t.Fatalf("task+tail: %v", err)
	}
	if len(page.Items) != 2 || page.Items[0].Seq != 9 || page.Items[1].Seq != 10 {
		t.Fatalf("task+tail: %+v", page)
	}

	// The laws: mutual exclusion, then non-negative values.
	if _, err := e.core.EventsSnapshot(e.ctx(), model.EventFilter{Board: e.board, Tail: 2, Since: 1}); err == nil {
		t.Fatal("tail+since accepted")
	} else if code := e.code(t, err); code != model.CodeBadRequest {
		t.Fatalf("tail+since code: %s", code)
	}
	for _, f := range []model.EventFilter{
		{Board: e.board, Tail: -1},
		{Board: e.board, Since: -1},
		{Board: e.board, Limit: -1},
	} {
		if _, err := e.core.EventsSnapshot(e.ctx(), f); err == nil {
			t.Fatalf("negative value accepted: %+v", f)
		} else if code := e.code(t, err); code != model.CodeBadRequest {
			t.Fatalf("negative value code: %s", code)
		}
	}
}

// U22 — WaitEventsFiltered (M12, LIA-245): the filtered long-poll. A
// non-matching event in flight does not consume the poll (the bus wakes
// on it, the re-snapshot filters it out, the wait continues); a matching
// event returns the matching batch alone; a no-match timeout returns
// empty items with the current last seq, and the caller re-polls with the
// SAME since — the cursor law: skipped events are never delivered, late
// or otherwise.
func TestU22WaitEventsFiltered(t *testing.T) {
	e := newEnv(t, model.W1Default)
	t1 := e.add(t, "t1", nil).Key
	e.move(t, t1, "ready", "", "alice")
	e.claim(t, "alice")
	t2 := e.add(t, "t2", nil).Key
	// Board log: board-created(1), task-created(2), task-moved(3),
	// fallback-fired(4), delivered(5), claimed(6), task-created(7).
	since := e.lastSeq(t)
	if since != 7 {
		t.Fatalf("setup: last seq %d, want 7", since)
	}

	// 1. A non-matching event in flight does not consume the poll: the
	//    wait is woken by it, re-snapshots, finds no match, and waits on
	//    for the matching commit (the commented event must NOT appear in
	//    the result).
	go func() {
		time.Sleep(50 * time.Millisecond)
		// non-matching: a comment on t1.
		if _, err := e.core.AddComment(e.ctx(), e.board, t1, "noise", "", "alice"); err != nil {
			t.Errorf("noise comment: %v", err)
		}
	}()
	go func() {
		time.Sleep(120 * time.Millisecond)
		// matching: t2 to ready.
		e.move(t, t2, "ready", "match", "bob")
	}()
	start := time.Now()
	page, err := e.core.WaitEventsFiltered(e.ctx(), e.board, since, 5*time.Second, model.EventFilter{
		Kind: string(model.EventTaskMoved),
	})
	if err != nil {
		t.Fatalf("filtered wait: %v", err)
	}
	if len(page.Items) != 1 || page.Items[0].Kind != model.EventTaskMoved || page.Items[0].Task == nil || *page.Items[0].Task != t2 {
		t.Fatalf("filtered wait result: %+v", page)
	}
	if elapsed := time.Since(start); elapsed < 100*time.Millisecond {
		t.Fatalf("returned before the non-matching wake: %v", elapsed)
	}
	// The matching task-moved (seq 9) and its fallback-fired (seq 10)
	// and delivered (seq 11) records are all committed when the wake
	// lands — the reader sees the full state, LastSeq 11.
	if page.LastSeq != 11 {
		t.Fatalf("last seq: %d, want 11", page.LastSeq)
	}

	// 2. No match within the timeout: empty items, the current last seq
	//    (the caller re-polls with the same since — the cursor is
	//    untouched).
	since2 := e.lastSeq(t)
	start = time.Now()
	page, err = e.core.WaitEventsFiltered(e.ctx(), e.board, since2, 300*time.Millisecond, model.EventFilter{
		Kind: string(model.EventClaimed),
	})
	if err != nil {
		t.Fatalf("quiet filtered wait: %v", err)
	}
	if len(page.Items) != 0 || page.LastSeq != since2 {
		t.Fatalf("quiet filtered wait result: %+v", page)
	}
	if elapsed := time.Since(start); elapsed < 250*time.Millisecond {
		t.Fatalf("returned before the timeout bound: %v", elapsed)
	}

	// 3. The cursor law across the re-poll: a further non-matching
	//    commit (a comment) stays invisible to the filter, and the
	//    claimed commit wakes a wait from the ORIGINAL since with the
	//    match alone — nothing double-delivered, nothing skipped into
	//    the page.
	if _, err := e.core.AddComment(e.ctx(), e.board, t1, "still noise", "", "alice"); err != nil {
		t.Fatalf("comment: %v", err)
	}
	if res := e.claim(t, "bob"); res.Task == nil || res.Task.Key != t2 {
		t.Fatalf("claim t2: %+v", res)
	}
	page, err = e.core.WaitEventsFiltered(e.ctx(), e.board, since2, 5*time.Second, model.EventFilter{
		Kind: string(model.EventClaimed),
	})
	if err != nil {
		t.Fatalf("re-poll filtered wait: %v", err)
	}
	if len(page.Items) != 1 || page.Items[0].Kind != model.EventClaimed || page.Items[0].Task == nil || *page.Items[0].Task != t2 {
		t.Fatalf("re-poll filtered wait result: %+v", page)
	}

	// 4. The task filter composes with the wait (board-scoped key
	//    resolution): at the post-claim cursor t1 has no further events,
	//    and t2's claimed event is invisible to a t1-scoped wait.
	since4 := e.lastSeq(t)
	page, err = e.core.WaitEventsFiltered(e.ctx(), e.board, since4, 200*time.Millisecond, model.EventFilter{
		Task: t1,
	})
	if err != nil {
		t.Fatalf("task-filtered quiet wait: %v", err)
	}
	if len(page.Items) != 0 {
		t.Fatalf("task-filtered quiet wait must be empty: %+v", page)
	}

	// 5. A zero filter is the unfiltered wait for the scope (the U-law:
	//    WaitEvents stands untouched and is what a zero-filter wait is
	//    equal to): any commit wakes it.
	since3 := e.lastSeq(t)
	if _, err := e.core.AddComment(e.ctx(), e.board, t1, "last note", "", "bob"); err != nil {
		t.Fatalf("comment: %v", err)
	}
	page, err = e.core.WaitEventsFiltered(e.ctx(), e.board, since3, 5*time.Second, model.EventFilter{})
	if err != nil {
		t.Fatalf("zero-filter wait: %v", err)
	}
	if len(page.Items) != 1 || page.Items[0].Kind != model.EventCommented {
		t.Fatalf("zero-filter wait result: %+v", page)
	}
}

// U22 — the filtered wait's load error path (the U18 pattern): a closed
// store surfaces as an INTERNAL error, not a hang or an empty page.
func TestU22WaitEventsFilteredStoreError(t *testing.T) {
	e := newEnv(t, model.W1Default)
	if err := e.core.db.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}
	if _, err := e.core.WaitEventsFiltered(e.ctx(), e.board, 0, time.Second, model.EventFilter{
		Kind: string(model.EventCommented),
	}); err == nil {
		t.Fatal("filtered wait on a closed db must error")
	}
}

// TestLIA245WaitEventsSpin pins the wait-loop spin regression (the
// deterministic 600s hang found during the LIA-245 work): a commit the
// filter rejects must not keep the loop alive. bus.Wait returns true
// immediately once the bus seq sits past `since`, so without the cursor
// advance (and the per-pass deadline check) every pass is bus.Wait ->
// true -> empty load, forever.
func TestLIA245WaitEventsSpin(t *testing.T) {
	e := newEnv(t, model.W1Default)
	key1 := e.add(t, "t1", nil).Key
	e.move(t, key1, "ready", "", "alice")
	key2 := e.add(t, "t2", nil).Key
	e.move(t, key2, "ready", "", "alice")
	key3 := e.add(t, "t3", nil).Key
	e.move(t, key3, "ready", "", "alice")

	// 1. Non-matching commit mid-wait, no match by the bound: the wait
	// returns empty AT the bound - not before, not never.
	since := e.lastSeq(t)
	go func() {
		time.Sleep(50 * time.Millisecond)
		if _, err := e.core.AddComment(e.ctx(), e.board, key2, "noise", "", "bob"); err != nil {
			t.Errorf("noise comment: %v", err)
		}
	}()
	start := time.Now()
	page, err := e.core.WaitEventsFiltered(e.ctx(), e.board, since, 300*time.Millisecond, model.EventFilter{Kind: string(model.EventClaimed)})
	if err != nil {
		t.Fatalf("spin wait: %v", err)
	}
	if len(page.Items) != 0 {
		t.Fatalf("spin wait saw a match: %+v", page)
	}
	if time.Since(start) < 250*time.Millisecond {
		t.Fatalf("spin wait returned before the bound: %v", time.Since(start))
	}

	// 2. The cursor advance must not skip a later match: a matching
	// commit after the non-matching one still wakes the wait.
	since2 := e.lastSeq(t)
	go func() {
		time.Sleep(50 * time.Millisecond)
		if _, err := e.core.AddComment(e.ctx(), e.board, key3, "noise", "", "bob"); err != nil {
			t.Errorf("noise comment 2: %v", err)
		}
		time.Sleep(100 * time.Millisecond)
		e.claim(t, "alice")
	}()
	start = time.Now()
	page, err = e.core.WaitEventsFiltered(e.ctx(), e.board, since2, 2*time.Second, model.EventFilter{Kind: string(model.EventClaimed)})
	if err != nil {
		t.Fatalf("wake-after-noise wait: %v", err)
	}
	if len(page.Items) != 1 {
		t.Fatalf("wake-after-noise: %+v", page)
	}
	if time.Since(start) > 1500*time.Millisecond {
		t.Fatalf("wake-after-noise slow: %v", time.Since(start))
	}

	// 3. Cross-board (the unfiltered path): a commit on another board
	// must not spin the poll either - the bound is still the bound.
	if _, err := e.core.CreateBoard(e.ctx(), model.BoardSpec{Key: "b2", Name: "b2", Prefix: "B", Workflow: model.W1Default}, "setup"); err != nil {
		t.Fatalf("second board: %v", err)
	}
	since3 := e.lastSeq(t)
	go func() {
		time.Sleep(50 * time.Millisecond)
		if _, err := e.core.CreateTask(e.ctx(), "b2", model.TaskSpec{Title: "t4"}, "setup"); err != nil {
			t.Errorf("b2 task: %v", err)
		}
	}()
	start = time.Now()
	page, err = e.core.WaitEvents(e.ctx(), e.board, since3, 300*time.Millisecond)
	if err != nil {
		t.Fatalf("cross-board wait: %v", err)
	}
	if len(page.Items) != 0 {
		t.Fatalf("cross-board wait saw another board's event: %+v", page)
	}
	if time.Since(start) < 250*time.Millisecond {
		t.Fatalf("cross-board wait returned before the bound: %v", time.Since(start))
	}

	// 4. The snapshot contract with a filter: timeout 0 + nothing
	// matching returns immediately, empty - never waits, never hangs.
	start = time.Now()
	page, err = e.core.WaitEventsFiltered(e.ctx(), e.board, e.lastSeq(t), 0, model.EventFilter{Kind: "no-such-kind"})
	if err != nil {
		t.Fatalf("filtered snapshot: %v", err)
	}
	if len(page.Items) != 0 {
		t.Fatalf("filtered snapshot: %+v", page)
	}
	if time.Since(start) > 500*time.Millisecond {
		t.Fatalf("filtered snapshot waited: %v", time.Since(start))
	}

	// 5. A bus that breaks its contract - it reports a wake even after
	// the context died - cannot spin the loop: the per-pass deadline
	// check must terminate the wait AT the wall-clock bound and return
	// the current state (the contract: state, not an error).
	orig := e.core.bus
	e.core.bus = lyingBus{orig}
	defer func() { e.core.bus = orig }()
	start = time.Now()
	page, err = e.core.WaitEventsFiltered(e.ctx(), e.board, e.lastSeq(t), 200*time.Millisecond, model.EventFilter{Kind: string(model.EventClaimed)})
	if err != nil {
		t.Fatalf("lying-bus wait: %v", err)
	}
	if len(page.Items) != 0 {
		t.Fatalf("lying-bus wait saw a match: %+v", page)
	}
	elapsed := time.Since(start)
	if elapsed < 150*time.Millisecond || elapsed > 3*time.Second {
		t.Fatalf("lying-bus wait did not honor the wall-clock bound: %v", elapsed)
	}
}

// lyingBus claims the seq advanced on every Wait, even after the
// context died - the contract violation the per-pass deadline check
// in waitEventsLoop defends against (a real EventBus returns false on
// a dead context, so no test can reach that path with the real bus).
type lyingBus struct{ bus }

func (lyingBus) Wait(ctx context.Context, since int64) bool { return true }
