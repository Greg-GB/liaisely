// SPDX-License-Identifier: AGPL-3.0-only

// wake_test.go — the wake payload's pins (docs/dispatcher-engagement.md
// §6, LIA-756): the fixture battery over the wake-targeted shapes
// (the five rules' non-self-wake forms, plus the fallback rung), the
// self-wake suppression, the unclaimed kinds, the fault injection (the
// gone row — degrade, never silence), and the budget end-to-end.
//
// The payload is the pack's existing composition (the no-new-content-
// source law) plus two fields of its own: Target (the address the
// watcher routes by) and Reason (the triggering event's story). The
// shed law itself is pinned in internal/briefing/wake_test.go.
//
// The decision law judges the event against the row AS IT IS at read
// time (the payload is a function of the event and the current row),
// so a fixture's wake-targeting is pinned at the read: the shapes
// below are the non-self forms of the five rules (an operator moves a
// held row; the assignee moves a reviewer-less row into review), and
// the fallback rung's shapes are the named field empty at read time
// (an unassigned row, a row with no reviewer).

package logic

import (
	"database/sql"
	"encoding/json"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/Greg-GB/liaisely/internal/briefing"
	"github.com/Greg-GB/liaisely/internal/model"
	"github.com/Greg-GB/liaisely/internal/store"
)

// wakePage is the long-poll read the watcher makes (snapshot mode:
// timeout 0 — the payload rides every page the wait returns).
func wakePage(t *testing.T, e *env, since int64) *model.EventsPage {
	t.Helper()
	page, err := e.core.WaitEvents(e.ctx(), e.board, since, 0)
	if err != nil {
		t.Fatalf("wait events: %v", err)
	}
	return page
}

// seqOf finds the first event of kind in the page. taskKey ("" = any
// row) narrows to one row; field/want ("" = any) match one string
// field of the event's data.
func seqOf(t *testing.T, page *model.EventsPage, kind model.EventKind, taskKey, field, want string) int64 {
	t.Helper()
	for i := range page.Items {
		ev := &page.Items[i]
		if ev.Kind != kind {
			continue
		}
		if taskKey != "" && (ev.Task == nil || *ev.Task != taskKey) {
			continue
		}
		if field != "" {
			m, _ := ev.Data.(map[string]any)
			if s, _ := m[field].(string); s != want {
				continue
			}
		}
		return ev.Seq
	}
	t.Fatalf("no %s event (task %q, data %s=%q) in the page", kind, taskKey, field, want)
	return 0
}

// lastSeqOf is seqOf over the page's tail: the LAST matching event
// (the row's current story).
func lastSeqOf(t *testing.T, page *model.EventsPage, kind model.EventKind, taskKey, field, want string) int64 {
	t.Helper()
	var found int64
	seen := false
	for i := range page.Items {
		ev := &page.Items[i]
		if ev.Kind != kind {
			continue
		}
		if taskKey != "" && (ev.Task == nil || *ev.Task != taskKey) {
			continue
		}
		if field != "" {
			m, _ := ev.Data.(map[string]any)
			if s, _ := m[field].(string); s != want {
				continue
			}
		}
		found = ev.Seq
		seen = true
	}
	if !seen {
		t.Fatalf("no %s event (task %q, data %s=%q) in the page", kind, taskKey, field, want)
	}
	return found
}

// seqStr is the page's wakes-map key for a seq (the decimal string).
func seqStr(seq int64) string { return strconv.FormatInt(seq, 10) }

// assertWake asserts the page carries the wake payload for seq:
// composed on the row, with the triggering event as reason. An empty
// target asserts a named (non-empty) target without pinning it (the
// fallback rung's pick is a fairness heuristic, not a law).
func assertWake(t *testing.T, page *model.EventsPage, seq int64, target, taskKey string) *model.TaskBriefing {
	t.Helper()
	pack, ok := page.Wakes[seqStr(seq)]
	if !ok {
		t.Fatalf("no wake payload for seq %d (wakes: %v)", seq, wakeKeys(page))
	}
	if target == "" {
		if pack.Target == "" {
			t.Fatalf("the wake payload for seq %d names no target", seq)
		}
	} else if pack.Target != target {
		t.Fatalf("the wake payload for seq %d targets %q, want %q", seq, pack.Target, target)
	}
	if pack.Task == nil || pack.Task.Key != taskKey {
		t.Fatalf("the wake payload for seq %d is on the wrong row: %+v", seq, pack.Task)
	}
	if pack.Reason == nil || pack.Reason.Seq != seq {
		t.Fatalf("the wake payload for seq %d carries the wrong reason: %+v", seq, pack.Reason)
	}
	return pack
}

// assertNoWake asserts the event carries no payload — the self-wake
// suppression, the unclaimed kinds, the gone-row degrade.
func assertNoWake(t *testing.T, page *model.EventsPage, seq int64) {
	t.Helper()
	if _, ok := page.Wakes[seqStr(seq)]; ok {
		t.Fatalf("seq %d carries a wake payload; the law says none", seq)
	}
}

func wakeKeys(page *model.EventsPage) []string {
	keys := []string{}
	for k := range page.Wakes {
		keys = append(keys, k)
	}
	return keys
}

// TestWakeClaim — rule 1 (the claim rung): a move of an assigned row
// to a non-review, non-end status names the assignee (a different
// agent than the mover — the assignee invariant makes the mover the
// operator here). The claimer's own claim self-wakes and carries no
// payload.
func TestWakeClaim(t *testing.T) {
	e := newEnv(t, model.W1Default)
	key := e.add(t, "the claim wake", nil).Key
	e.move(t, key, "ready", "to the pool", "a1")
	e.claim(t, "b1")
	seedOperator(t, e, "ops")
	e.move(t, key, "blocked", "stalled", "ops") // the operator moves b1's held row

	page := wakePage(t, e, 0)
	assertWake(t, page, seqOf(t, page, model.EventTaskMoved, key, "to", "blocked"), "b1", key)
	assertNoWake(t, page, seqOf(t, page, model.EventClaimed, key, "", ""))
}

// TestWakeReview — rule 2: a move into the review role names the
// reviewer (a different agent than the mover).
func TestWakeReview(t *testing.T) {
	e := newEnv(t, model.W1Default)
	key := e.add(t, "the review wake", nil).Key
	qualifyReviewer(t, e, "c1")
	e.move(t, key, "ready", "to the pool", "a1")
	e.claim(t, "b1")
	v := e.task(t, key).Version
	c1 := "c1"
	if _, err := e.core.PatchTask(e.ctx(), e.board, key, TaskPatch{Reviewer: &c1}, &v, "b1"); err != nil {
		t.Fatalf("patch the reviewer: %v", err)
	}
	seedOperator(t, e, "ops")
	e.move(t, key, "review", "for eyes", "ops") // the operator moves b1's row into review

	page := wakePage(t, e, 0)
	assertWake(t, page, seqOf(t, page, model.EventTaskMoved, key, "to", "review"), "c1", key)
}

// TestWakeMention — rule 3: a mention on a comment names the agent.
// The §6 no-second-round-trip law: the mention-wake's reason carries
// the triggering comment's author + body — the session reads the
// comment inline and never fetches it; the durable event stays raw.
func TestWakeMention(t *testing.T) {
	e := newEnv(t, model.W1Default)
	key := e.add(t, "the mention wake", nil).Key
	if _, err := e.core.AddComment(e.ctx(), e.board, key, "please look", "c1", "a1"); err != nil {
		t.Fatalf("comment: %v", err)
	}

	page := wakePage(t, e, 0)
	pack := assertWake(t, page, seqOf(t, page, model.EventMentioned, key, "", ""), "c1", key)
	// The enrichment: the reason carries the comment's author + body.
	m, _ := pack.Reason.Data.(map[string]any)
	if m["at"] != "c1" || m["author"] != "a1" || m["body"] != "please look" {
		t.Fatalf("the mention-wake's reason does not carry the comment's author + body: %+v", m)
	}
	// The durable event log is unchanged: the mentioned event in Items
	// records only {at, comment_id} — the comment entity stays the
	// source of truth; the enrichment rides the payload's copy.
	for i := range page.Items {
		ev := &page.Items[i]
		if ev.Kind != model.EventMentioned || ev.Task == nil || *ev.Task != key {
			continue
		}
		d, _ := ev.Data.(map[string]any)
		if _, has := d["body"]; has {
			t.Fatalf("the durable event carries the enrichment; the log must stay raw: %+v", d)
		}
	}
}

// TestWakeTerminal — rule 4: a terminal fact on a row names its holder
// (the assignee), when a different agent acts.
func TestWakeTerminal(t *testing.T) {
	e := newEnv(t, model.W1Default)
	key := e.add(t, "the terminal wake", nil).Key
	e.move(t, key, "ready", "", "a1")
	e.claim(t, "b1")
	seedOperator(t, e, "ops")
	e.move(t, key, "done", "shipped", "ops") // the operator closes b1's row

	page := wakePage(t, e, 0)
	assertWake(t, page, seqOf(t, page, model.EventTaskMoved, key, "to", "done"), "b1", key)
}

// TestWakeStaleSkip — LIA-862: the stale-wake skip. A FALLBACK wake on
// a row that is ALREADY terminal at composition time wakes a bystander
// for finished work, so the briefing is withheld — the trigger event
// stays raw in Items (degrade, never silence), only the payload is
// suppressed. The named rule wakes are untouched: rule 4's terminal-move
// wake to the assignee (the counter-shape pinned below, and in
// TestWakeTerminal) still composes. TestWakeFallback is the third leg —
// an UNASSIGNED move to a NON-terminal status composes — so the skip is
// terminal-specific, not fallback-wide.
func TestWakeStaleSkip(t *testing.T) {
	e := newEnv(t, model.W1Default)
	seedOperator(t, e, "ops")

	stale := e.add(t, "stale: the unassigned close", nil).Key
	held := e.add(t, "preserved: the assigned close", nil).Key
	// A regular agent must be ALIVE before the stale close: the
	// fallback's candidate set is the liveness-filtered roster less the
	// row's creator, and operators take no part in it (WhoBoard skips
	// AgentKindOperator). a1 touches the board by publishing the held
	// row, b1 by claiming it.
	e.move(t, held, "ready", "to the pool", "a1")
	e.claim(t, "b1")

	// The suppressed shape (LIA-858): the operator closes the UNASSIGNED
	// stale row. Rule 4's named field (the assignee) is empty, so the
	// move takes the fallback rung and the board picks a bystander —
	// but the row is terminal, so the skip withholds the payload. The
	// fallback-fired record still rides the batch (the board DID pick a
	// target); only the briefing is suppressed.
	e.move(t, stale, "done", "closed unassigned", "ops")

	// The preserved shape: the operator closes the ASSIGNED held row.
	// Rule 4 names the assignee (a real stakeholder), so the payload
	// composes even though the row is terminal.
	e.move(t, held, "done", "shipped", "ops")

	page := wakePage(t, e, 0)

	// The unassigned close: the fallback fired (the record proves the
	// board picked a bystander), but the stale-wake skip withholds the
	// payload — the event stays raw.
	seqStale := seqOf(t, page, model.EventTaskMoved, stale, "to", "done")
	fallbackRecord(t, page, stale, seqStale)
	assertNoWake(t, page, seqStale)

	// The assigned close: the named rule-4 wake still composes.
	assertWake(t, page, seqOf(t, page, model.EventTaskMoved, held, "to", "done"), "b1", held)
}

// TestWakeVerdict — rule 5: a verdict on the row's PR fact names its
// author (created_by). The open fact is not claimed (the closed
// vocabulary) and carries no payload.
func TestWakeVerdict(t *testing.T) {
	e := newEnv(t, model.W1Default)
	key := e.add(t, "the verdict wake", nil).Key // created by "setup"
	e.move(t, key, "ready", "", "setup")
	e.claim(t, "a1")
	v := e.task(t, key).Version
	arts := []model.Artifact{{Kind: "pr", Ref: "7"}}
	if _, err := e.core.PatchTask(e.ctx(), e.board, key, TaskPatch{Artifacts: &arts}, &v, "a1"); err != nil {
		t.Fatalf("patch the artifacts: %v", err)
	}
	e.report(t, key, model.PRFactReport{PR: "7", State: model.PRStateOpen}, "a1")
	e.report(t, key, model.PRFactReport{PR: "7", ReviewVerdict: model.PRVerdictPass, ReviewNote: "the findings"}, "a1")

	page := wakePage(t, e, 0)
	assertNoWake(t, page, seqOf(t, page, model.EventPRFact, key, "to", model.PRStateOpen))
	assertWake(t, page, seqOf(t, page, model.EventPRFact, key, "to", model.PRVerdictPass), "setup", key)
}

// TestWakeFallback — the fallback rung: a claimed kind whose named
// field is empty at read time takes the board's own pick (the
// fallback-fired record the seam wrote at commit time). The payload
// composes for the record's target — never a re-pick (the pick is a
// process-local fairness heuristic; the payload must match the
// board's decision). The shape: a GENUINE work signal — an operator
// moves an unassigned row to the pool (the move rung's named field is
// the assignee, empty here), and the board picks a successor at commit.
//
// The drip law is the counter-shape: a reaped claim (claim-expired) is
// a PASSIVE lapse, not a call to action. The reaper clears the
// assignee, so the claim-expired event's named field is empty at read
// time — but a lapse names no rung (no fallback, no payload). The row
// returns to the pool and the next claim picks it up; firing a wake for
// a lapse is the claim→expire→wake→re-claim loop.
func TestWakeFallback(t *testing.T) {
	e := newEnv(t, model.W1Default)
	key1 := e.add(t, "fallback: the unassigned move", nil).Key
	e.move(t, key1, "ready", "to the pool", "a1") // unassigned → named "" → fallback
	key2 := e.add(t, "fallback: the reaped claim", nil).Key
	e.move(t, key2, "ready", "to the pool", "a1")
	if _, err := e.core.ClaimTask(e.ctx(), e.board, key2, "b1"); err != nil {
		t.Fatalf("claim %s: %v", key2, err)
	}
	e.clock.advance(31 * time.Minute) // the 30-min claim TTL lapses
	// A plain comment triggers the reaper (no mention: the fixture
	// stays one engagement at a time). The row returns to ready,
	// unassigned.
	if _, err := e.core.AddComment(e.ctx(), e.board, key2, "still here?", "", "a1"); err != nil {
		t.Fatalf("comment: %v", err)
	}

	page := wakePage(t, e, 0)

	// The genuine work signal: an operator moves an unassigned row to
	// the pool. The fallback rung fires at commit (the board picks a
	// successor), and the payload composes for the record's target —
	// never a re-pick.
	seq1 := seqOf(t, page, model.EventTaskMoved, key1, "to", "ready")
	pack1 := assertWake(t, page, seq1, "", key1)
	rec1 := fallbackRecord(t, page, key1, seq1)
	if pack1.Target != rec1 {
		t.Fatalf("the payload for %s targets %q; the board's own record says %q", key1, pack1.Target, rec1)
	}

	// The drip law (the counter-shape): a reaped claim is a passive
	// lapse, not a call to action. The reaper cleared the assignee, so
	// the claim-expired event names no one — no rung, no fallback, no
	// payload. The row is back in the pool; the next claim picks it up.
	seq2 := seqOf(t, page, model.EventClaimExpired, key2, "", "")
	assertNoWake(t, page, seq2)

	// The commit-time / read-time divergence: the claim event was a
	// self-wake at commit time (the claimer is the new assignee — the
	// seam wrote no record), so at read time it carries no payload —
	// the board decided not to engage, and the reader never re-decides.
	assertNoWake(t, page, seqOf(t, page, model.EventClaimed, key2, "", ""))
}

// fallbackRecord finds the fallback-fired record for the trigger seq
// in the batch (its data carries the trigger's seq as "source") and
// returns its target.
func fallbackRecord(t *testing.T, page *model.EventsPage, taskKey string, seq int64) string {
	t.Helper()
	for i := range page.Items {
		f := &page.Items[i]
		if f.Kind != model.EventFallbackFired {
			continue
		}
		if f.Task == nil || *f.Task != taskKey {
			continue
		}
		m, _ := f.Data.(map[string]any)
		src, _ := m["source"].(float64) // the JSON decode of a number
		if src != float64(seq) {
			continue
		}
		target, _ := m["target"].(string)
		if target == "" {
			t.Fatalf("the fallback-fired record for seq %d names no target: %+v", seq, f.Data)
		}
		return target
	}
	t.Fatalf("no fallback-fired record for task %s seq %d in the batch", taskKey, seq)
	return ""
}

// TestWakeSelfWakes — the suppression: an event's actor has just
// acted, so it is awake by definition — the claim, the self-mention,
// and the self-close all carry no payload.
func TestWakeSelfWakes(t *testing.T) {
	e := newEnv(t, model.W1Default)
	key1 := e.add(t, "self claim and close", nil).Key
	e.move(t, key1, "ready", "", "a1")
	e.claim(t, "b1")
	e.move(t, key1, "done", "my own", "b1") // b1 closes b1's row
	key2 := e.add(t, "self mention", nil).Key
	if _, err := e.core.AddComment(e.ctx(), e.board, key2, "to me", "b1", "b1"); err != nil {
		t.Fatalf("comment: %v", err)
	}

	page := wakePage(t, e, 0)
	assertNoWake(t, page, seqOf(t, page, model.EventClaimed, key1, "", ""))
	assertNoWake(t, page, seqOf(t, page, model.EventTaskMoved, key1, "to", "done"))
	assertNoWake(t, page, seqOf(t, page, model.EventMentioned, key2, "", ""))
}

// TestWakeUnclaimed — the kinds outside the closed vocabulary carry no
// payload at all: the wakes map is absent, not empty.
func TestWakeUnclaimed(t *testing.T) {
	e := newEnv(t, model.W1Default)
	key := e.add(t, "the unclaimed batch", nil).Key
	if _, err := e.core.AddComment(e.ctx(), e.board, key, "no mention here", "", "a1"); err != nil {
		t.Fatalf("comment: %v", err)
	}

	page := wakePage(t, e, 0)
	if page.Wakes != nil {
		t.Fatalf("no event in the batch is an engagement; the wakes map should be absent, got %v", page.Wakes)
	}
}

// TestWakeGoneRow — the fault injection: the row the wake-targeted
// events reference is deleted (the terminal row; the events table is
// the durable log and survives the cascade). The events are always
// delivered — degrade, never silence: only the payload is
// conditional, and it is absent.
func TestWakeGoneRow(t *testing.T) {
	e := newEnv(t, model.W1Default)
	key := e.add(t, "the gone row", nil).Key
	e.move(t, key, "ready", "", "a1")
	e.claim(t, "b1")
	if _, err := e.core.AddComment(e.ctx(), e.board, key, "look", "b1", "a1"); err != nil {
		t.Fatalf("comment: %v", err)
	}
	seedOperator(t, e, "ops")
	e.move(t, key, "done", "shipped", "ops")
	if err := store.DeleteTask(e.ctx(), e.core.db, e.board, key, "a1"); err != nil {
		t.Fatalf("delete the terminal row: %v", err)
	}

	page := wakePage(t, e, 0)
	if len(page.Items) == 0 {
		t.Fatal("the events must survive the row's deletion (the durable log)")
	}
	// The gone row's events are delivered with an unresolvable task
	// ref (the events keep the row id, not the key — the deleted row
	// resolves to nothing). The payload degrades: nothing composes.
	foundMention, foundDone := false, false
	for i := range page.Items {
		ev := &page.Items[i]
		if ev.Kind == model.EventMentioned && ev.Task == nil {
			foundMention = true
		}
		if ev.Kind == model.EventTaskMoved {
			if m, _ := ev.Data.(map[string]any); m["to"] == "done" && ev.Task == nil {
				foundDone = true
			}
		}
	}
	if !foundMention || !foundDone {
		t.Fatalf("the row's events must survive the deletion with an unresolvable task ref (mention=%v done=%v)", foundMention, foundDone)
	}
	if page.Wakes != nil {
		t.Fatalf("nothing composes for a gone row; the wakes map should be absent, got %v", page.Wakes)
	}
}

// TestWakeBudget — the budget end-to-end: a pack whose recent-events
// window overruns the session-start budget sheds on the delivery — the
// row and the reason survive, the delivered payload is under the
// bound, and the shed order is honored (the events section, the first
// sheddable one present, goes).
func TestWakeBudget(t *testing.T) {
	e := newEnv(t, model.W1Default)
	key := e.add(t, "the big wake", nil).Key
	e.move(t, key, "ready", "", "a1")
	e.claim(t, "b1")
	seedOperator(t, e, "ops")
	// Four move notes of ~9 KiB each: the pack's recent-events window
	// (the last 20) carries ~36 KiB of notes — over the 32 KiB budget.
	note := strings.Repeat("w", 9*1024)
	for _, to := range []string{"blocked", "in_progress", "blocked", "in_progress"} {
		e.move(t, key, to, note, "ops")
	}

	page := wakePage(t, e, 0)
	seq := lastSeqOf(t, page, model.EventTaskMoved, key, "to", "in_progress")
	pack := assertWake(t, page, seq, "b1", key)
	// The delivered payload is under the budget.
	if sz := briefing.PackSize(pack); sz > briefing.WakeBudget {
		t.Fatalf("the delivered wake payload is over the budget: %d > %d", sz, briefing.WakeBudget)
	}
	// The shed order: the events section is the first sheddable one
	// present (no related work on this board), so it is gone.
	if pack.Events != nil {
		t.Fatalf("the over-budget pack must shed the recent events first: %d events", len(pack.Events))
	}
	// The floor (row, reason) is never shed.
	if pack.Task == nil || pack.Task.Key != key {
		t.Fatal("the row was shed; the row is never shed")
	}
	if pack.Reason == nil || pack.Reason.Seq != seq {
		t.Fatal("the reason was shed; the reason is never shed")
	}
}

// TestWakeReasonIsData — the reason is the triggering event carried as
// data: it marshals (the pack is a flat JSON document — no recursion,
// no second fetch), and it is the event's own wire shape.
func TestWakeReasonIsData(t *testing.T) {
	e := newEnv(t, model.W1Default)
	key := e.add(t, "the reason data", nil).Key
	if _, err := e.core.AddComment(e.ctx(), e.board, key, "the story", "c1", "a1"); err != nil {
		t.Fatalf("comment: %v", err)
	}
	page := wakePage(t, e, 0)
	seq := seqOf(t, page, model.EventMentioned, key, "", "")
	pack := assertWake(t, page, seq, "c1", key)
	if pack.Reason.Kind != model.EventMentioned || pack.Reason.Actor != "a1" || pack.Reason.Seq != seq {
		t.Fatalf("the reason is not the triggering event: %+v", pack.Reason)
	}
	if m, _ := pack.Reason.Data.(map[string]any); m["at"] != "c1" {
		t.Fatalf("the reason lost its data: %+v", pack.Reason.Data)
	}
	// The mention enrichment rides the reason's data: author + body
	// alongside the raw at / comment_id.
	if m, _ := pack.Reason.Data.(map[string]any); m["author"] != "a1" || m["body"] != "the story" {
		t.Fatalf("the reason lost the mention enrichment: %+v", pack.Reason.Data)
	}
	if _, err := json.Marshal(pack); err != nil {
		t.Fatalf("the pack must marshal flat: %v", err)
	}
}

// TestWakeMentionGoneComment — the fault injection (degrade, never
// silence): a mentioned event whose comment_id resolves to nothing.
// The engine's own flow cannot produce one (the comment and the event
// land in the same transaction), but the read must degrade anyway — a
// hand-rolled raw event pins it. The payload composes with the RAW
// reason: no body is fabricated, and the delivery is never suppressed.
func TestWakeMentionGoneComment(t *testing.T) {
	e := newEnv(t, model.W1Default)
	key := e.add(t, "the gone-comment mention", nil).Key
	row, err := e.core.loadTaskRow(e.ctx(), e.board, key)
	if err != nil {
		t.Fatalf("load the row: %v", err)
	}
	if err := store.WriteTx(e.ctx(), e.core.db, func(tx *sql.Tx) error {
		_, err := store.AppendEvent(e.ctx(), tx, e.board, &row.ID,
			string(model.EventMentioned), "a1",
			`{"at":"c1","comment_id":999999}`, e.clock.now)
		return err
	}); err != nil {
		t.Fatalf("append the raw mentioned event: %v", err)
	}

	page := wakePage(t, e, 0)
	pack := assertWake(t, page, seqOf(t, page, model.EventMentioned, key, "", ""), "c1", key)
	m, _ := pack.Reason.Data.(map[string]any)
	if m["at"] != "c1" {
		t.Fatalf("the raw reason's data is lost: %+v", m)
	}
	if _, has := m["body"]; has {
		t.Fatalf("a gone comment must not fabricate a body: %+v", m)
	}
}
