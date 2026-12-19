// SPDX-License-Identifier: AGPL-3.0-only

// note_test.go — the note provenance law (LIA-748,
// docs/engine-features.md): a note is written by the board actor inside the
// done move's transaction (the note exists iff the move exists), is
// append-only, and is one per done task, ever. The pins:
//
//   - the golden render (the byte-stable rendering law): same state +
//     same anchor ⇒ identical bytes, hand-computed;
//   - every terminal path writes (the move, the approve, the rollup
//     reflex — the applyMoveTx choke point);
//   - no non-primary-end writes (a cancelled task has no note);
//   - a refused move writes no note (the transaction rolls back whole);
//   - the read enforces the sha pin (a drift is a named refusal);
//   - the property pin: a bounded random walk of legal moves never
//     produces a note without its done task (and every done task has
//     its note).
//
// Fake clock, store-level, like the rest of the suite.
package logic

import (
	"fmt"
	"math/rand"
	"strings"
	"testing"
	"time"

	"github.com/Greg-GB/liaisely/internal/model"
	"github.com/Greg-GB/liaisely/internal/store"
)

// doneNote reloads the note with the given NT key (failing the test when
// absent or refused).
func (e *env) doneNote(t *testing.T, key string) *model.Note {
	t.Helper()
	n, err := e.core.GetNote(e.ctx(), e.board, key)
	if err != nil {
		t.Fatalf("get note %s: %v", key, err)
	}
	return n
}

// noNote asserts the board carries no note for the task key.
func (e *env) noNote(t *testing.T, taskKey string) {
	t.Helper()
	n, err := store.GetNoteByTaskKey(e.ctx(), e.core.db, e.board, taskKey)
	if err != nil {
		t.Fatalf("note probe %s: %v", taskKey, err)
	}
	if n != nil {
		t.Fatalf("note %s exists for task %s, want none", n.Key, taskKey)
	}
}

// The golden render (the byte-stable rendering law): a W2 board, one
// task, the full lifecycle — created 12:00, released to ready 12:30,
// claimed 13:00, done 15:00 with the evidence note. The body is
// hand-computed from that exact state: the same inputs re-render to
// these exact bytes, and the stored sha is their sha256.
func TestNoteGoldenRender(t *testing.T) {
	e := newEnv(t, model.W2ReviewGated)
	key := e.add(t, "the golden task", nil).Key // 12:00:00
	e.clock.advance(30 * time.Minute)           // 12:30:00
	e.move(t, key, "ready", "", "setup")
	e.clock.advance(30 * time.Minute) // 13:00:00
	e.claim(t, "alice")
	e.clock.advance(2 * time.Hour) // 15:00:00
	e.done(t, key, "the evidence", "alice")

	want := `# T-1 — the golden task

- board: t
- status: done
- done by: alice
- done at: 2026-01-01T15:00:00Z

## Evidence

the evidence

## What landed

- PR: (none)
- scope: (default)
- labels: (none)

## Thread

- (no comments)

## Judgment

- decision: (none)
- verdict: (none)

## Timeline

- created: 2026-01-01T12:00:00Z
- first active: 2026-01-01T13:00:00Z
- done: 2026-01-01T15:00:00Z
- lead: 3h
- cycle: 2h
`
	n := e.doneNote(t, "NT-1")
	if n.Body != want {
		t.Fatalf("golden render drifted:\n--- got ---\n%s\n--- want ---\n%s", n.Body, want)
	}
	if n.Sha != store.Sha256Hex([]byte(want)) {
		t.Fatalf("sha = %s, want the sha256 of the golden body", n.Sha)
	}
	if n.TaskKey != key || n.CreatedBy != "board" {
		t.Fatalf("note identity: task=%s by=%s, want %s/board", n.TaskKey, n.CreatedBy, key)
	}
	if !n.CreatedAt.Equal(e.clock.Now()) {
		t.Fatalf("anchor = %v, want the done event's timestamp %v", n.CreatedAt, e.clock.Now())
	}
}

// The write at done: the note is one per task, keyed NT-<n> (the notes
// sequence — its own numbering), created by the board actor, and the
// sha matches the stored body (the pin the read re-verifies).
func TestNoteWriteAtDone(t *testing.T) {
	e := newEnv(t, model.W2ReviewGated)
	key := e.add(t, "w1", nil).Key
	e.move(t, key, "ready", "", "setup")
	e.claim(t, "alice")
	e.done(t, key, "done with evidence", "alice")

	n := e.doneNote(t, "NT-1")
	if n.Key != "NT-1" || n.Board != e.board || n.TaskKey != key {
		t.Fatalf("note = %+v, want NT-1 on board %s for task %s", n, e.board, key)
	}
	if n.Sha != store.Sha256Hex([]byte(n.Body)) {
		t.Fatal("stored sha does not match the stored body")
	}
	// The append-only half: a second done is impossible (terminal is
	// final) — the refused move writes nothing new.
	e.mustMove(t, key, "ready", "again", "alice")
	n2, err := e.core.ListNotes(e.ctx(), e.board, 0, 0)
	if err != nil || len(n2.Items) != 1 {
		t.Fatalf("after the refused re-done: %d notes, want 1 (%v)", len(n2.Items), err)
	}
}

// A cancelled task writes no note: only the PRIMARY end earns one.
func TestNoteNoWriteOnCancel(t *testing.T) {
	e := newEnv(t, model.W2ReviewGated)
	key := e.add(t, "doomed", nil).Key
	e.move(t, key, "ready", "", "setup")
	e.claim(t, "alice")
	e.done(t, key, "evidence", "alice") // NT-1, for `key`

	key2 := e.add(t, "cancelled one", nil).Key
	e.move(t, key2, "ready", "", "setup")
	e.claim(t, "bob")
	e.move(t, key2, "cancelled", "no longer needed", "bob")
	e.noNote(t, key2) // the cancellation wrote nothing

	// The board's single note belongs to the done task.
	n := e.doneNote(t, "NT-1")
	if n.TaskKey != key {
		t.Fatalf("note task = %s, want the done task %s", n.TaskKey, key)
	}
	page, err := e.core.ListNotes(e.ctx(), e.board, 0, 0)
	if err != nil || len(page.Items) != 1 {
		t.Fatalf("board notes = %d, want 1 (%v)", len(page.Items), err)
	}
}

// A refused move writes no note (the transaction rolls back whole): the
// W2 review gate refuses the direct active→done of a reviewer-set task,
// and the refusal leaves no note behind.
func TestNoteRefusedMoveWritesNoNote(t *testing.T) {
	e := newEnv(t, model.W2ReviewGated)
	key := e.add(t, "gated", func(s *model.TaskSpec) { s.Reviewer = "carol" }).Key
	e.move(t, key, "ready", "", "setup")
	e.claim(t, "dave")
	if code := e.mustMove(t, key, "done", "ready!", "dave"); code != model.CodeReviewGate {
		t.Fatalf("gate: got %s, want review-gate refusal", code)
	}
	e.noNote(t, key)
	page, err := e.core.ListNotes(e.ctx(), e.board, 0, 0)
	if err != nil || len(page.Items) != 0 {
		t.Fatalf("refused move left %d notes, want 0 (%v)", len(page.Items), err)
	}
}

// The approve path: on a review-gated board the done move IS the
// reviewer's approval — the note's evidence is the reviewer's note, and
// the judgment trail names the approval (the "the approving reviewer's
// note carries too" half of the law).
func TestNoteApprovePath(t *testing.T) {
	e := newEnv(t, model.W2ReviewGated)
	key := e.add(t, "reviewed", func(s *model.TaskSpec) { s.Reviewer = "carol" }).Key
	e.move(t, key, "ready", "", "setup")
	e.claim(t, "dave")
	e.move(t, key, "review", "tests pass", "dave")
	e.core.Approve(e.ctx(), e.board, key, "lgtm, the findings are clean", nil, "carol")

	n := e.doneNote(t, "NT-1")
	if !strings.Contains(n.Body, "lgtm, the findings are clean") {
		t.Fatalf("evidence missing the reviewer's note:\n%s", n.Body)
	}
	if !strings.Contains(n.Body, "- approved: carol (2026-01-01T12:00:00Z)") {
		t.Fatalf("judgment trail missing the approval line:\n%s", n.Body)
	}
	if !strings.Contains(n.Body, "## Judgment") {
		t.Fatalf("judgment section missing:\n%s", n.Body)
	}
}

// The rollup reflex path: a parent that sits in the pool (not active,
// not gated) completes itself when its last child is done (the board
// actor's move, inside the child's done transaction) — and it writes
// its OWN note (the choke point is per-move, so both notes land in one
// transaction: NT-1 for the child, NT-2 for the parent).
func TestNoteRollupPath(t *testing.T) {
	e := newEnv(t, model.W1Default)
	parent := e.add(t, "the parent", nil).Key
	child := e.add(t, "the child", func(s *model.TaskSpec) { s.Parent = parent }).Key
	// The parent STAYS in the pool (the rollup completes a parent that
	// is neither active nor gated — an active parent gets the
	// rollup-ready event instead); the child is claimed and done.
	e.move(t, parent, "ready", "", "setup")
	e.move(t, child, "ready", "", "setup")
	e.core.ClaimTask(e.ctx(), e.board, child, "bob")
	e.done(t, child, "child evidence", "bob")

	// The rollup completed the parent in the same transaction.
	pt := e.task(t, parent)
	if pt.Status != "done" {
		t.Fatalf("parent status = %s, want done (the rollup)", pt.Status)
	}
	childNote := e.doneNote(t, "NT-1")
	parentNote := e.doneNote(t, "NT-2")
	if childNote.TaskKey != child {
		t.Fatalf("NT-1 task = %s, want the child %s", childNote.TaskKey, child)
	}
	if parentNote.TaskKey != parent {
		t.Fatalf("NT-2 task = %s, want the parent %s", parentNote.TaskKey, parent)
	}
	if !strings.Contains(parentNote.Body, "all children done") {
		t.Fatalf("parent note missing the rollup evidence:\n%s", parentNote.Body)
	}
	if !strings.Contains(parentNote.Body, "- done by: board") {
		t.Fatalf("parent note missing the board actor:\n%s", parentNote.Body)
	}
}

// The un-gated board (W1): the note exists, the judgment trail is
// empty (no review gate, no decision, no verdict) — never a
// fabricated one.
func TestNoteUngatedBoard(t *testing.T) {
	e := newEnv(t, model.W1Default)
	key := e.add(t, "plain", nil).Key
	e.move(t, key, "ready", "", "setup")
	e.claim(t, "alice")
	e.done(t, key, "plain evidence", "alice")

	n := e.doneNote(t, "NT-1")
	if !strings.Contains(n.Body, "- decision: (none)\n- verdict: (none)") {
		t.Fatalf("ungated judgment trail must be (none) twice:\n%s", n.Body)
	}
	if strings.Contains(n.Body, "approved:") {
		t.Fatalf("ungated note must not carry an approval line:\n%s", n.Body)
	}
}

// The thread tail: the last 5 comments, in seq order — a task with 9
// comments carries comments 5..9 in the note, and an over-long comment
// is truncated at a word boundary (the render's size cap).
func TestNoteThreadTail(t *testing.T) {
	e := newEnv(t, model.W1Default)
	key := e.add(t, "chatty", nil).Key
	e.move(t, key, "ready", "", "setup")
	e.claim(t, "alice")
	for i := 1; i <= 7; i++ {
		e.core.AddComment(e.ctx(), e.board, key, fmt.Sprintf("comment number %d", i), "", "alice")
	}
	long := strings.Repeat("word ", 200) // 1000 chars, over the 500 cap
	e.core.AddComment(e.ctx(), e.board, key, long, "", "bob")
	e.core.AddComment(e.ctx(), e.board, key, "the last one", "", "bob")
	e.done(t, key, "done", "alice")

	n := e.doneNote(t, "NT-1")
	// The tail is the last 5 of 9: comments 5,6,7, the long one, the
	// last one — in seq order.
	for _, want := range []string{
		"comment number 5", "comment number 6", "comment number 7", "the last one",
	} {
		if !strings.Contains(n.Body, want) {
			t.Fatalf("thread tail missing %q:\n%s", want, n.Body)
		}
	}
	for _, absent := range []string{"comment number 1", "comment number 2", "comment number 3", "comment number 4"} {
		if strings.Contains(n.Body, absent) {
			t.Fatalf("thread tail leaked %q (only the last 5 ride the note):\n%s", absent, n.Body)
		}
	}
	// The long comment: truncated at a word boundary, ellipsis-marked.
	if !strings.Contains(n.Body, "…") {
		t.Fatalf("long comment not truncated:\n%s", n.Body)
	}
	for _, line := range strings.Split(n.Body, "\n") {
		if strings.HasPrefix(line, "- **bob**") && strings.Contains(line, "word") {
			if len(line) > 500+40 { // author prefix + cap + ellipsis headroom
				t.Fatalf("truncated line exceeds the cap: %d chars", len(line))
			}
			if !strings.HasSuffix(line, "…") {
				t.Fatalf("truncated line missing the ellipsis: %q", line)
			}
		}
	}
}

// The judgment trail: the verdict report (a pr-fact with the note key
// and no check key) rides the note — the value from the pr-fact row,
// the note as recorded, the reporter and the time.
func TestNoteVerdictTrail(t *testing.T) {
	e := newEnv(t, model.W2ReviewGated)
	qualifyReviewer(t, e, "carol") // the verdict report requires a registered agent
	key := e.add(t, "with a pr", func(s *model.TaskSpec) {
		s.Reviewer = "carol"
		s.Artifacts = []model.Artifact{{Kind: "pr", Ref: "42", URL: "https://github.com/example/repo/pull/42"}}
		s.Paths = []string{"internal/report/*"}
		s.Labels = []string{"observability"}
	}).Key
	e.move(t, key, "ready", "", "setup")
	e.claim(t, "dave")
	e.move(t, key, "review", "ready for review", "dave")
	// The premature-done law (LIA-1211): the merge is observed before the
	// done. The verdict rides beside the state (orthogonal halves) and is
	// reported last, so the judgment trail reads the verdict's reporter.
	if _, err := e.core.ReportPRFact(e.ctx(), e.board, key, mergedFact("42", "c0ffee"), "dave"); err != nil {
		t.Fatalf("report merge: %v", err)
	}
	e.core.ReportPRFact(e.ctx(), e.board, key, model.PRFactReport{
		PR: "42", ReviewVerdict: "pass", ReviewNote: "findings: clean, bar green",
	}, "carol")
	e.core.Approve(e.ctx(), e.board, key, "lgtm", nil, "carol")

	n := e.doneNote(t, "NT-1")
	if !strings.Contains(n.Body, "- verdict: pass (PR #42, carol") {
		t.Fatalf("judgment trail missing the verdict:\n%s", n.Body)
	}
	if !strings.Contains(n.Body, "findings: clean, bar green") {
		t.Fatalf("verdict note missing:\n%s", n.Body)
	}
	// What landed: the PR artifact, the declared scope, the labels.
	if !strings.Contains(n.Body, "- PR: #42 (https://github.com/example/repo/pull/42)") {
		t.Fatalf("what-landed missing the PR artifact:\n%s", n.Body)
	}
	if !strings.Contains(n.Body, "- scope: internal/report/*") {
		t.Fatalf("what-landed missing the declared scope:\n%s", n.Body)
	}
	if !strings.Contains(n.Body, "- labels: observability") {
		t.Fatalf("what-landed missing the labels:\n%s", n.Body)
	}
}

// The read enforces the sha pin: a body drifted from its stored sha is
// a named refusal (the pinned-document law, the note's version) — never
// a silent serve.
func TestNoteGetShaMismatch(t *testing.T) {
	e := newEnv(t, model.W1Default)
	key := e.add(t, "pinned", nil).Key
	e.move(t, key, "ready", "", "setup")
	e.claim(t, "alice")
	e.done(t, key, "evidence", "alice")

	// Corrupt the stored sha (the drift the read must catch).
	if _, err := e.core.db.ExecContext(e.ctx(),
		"UPDATE notes SET sha = 'deadbeef' WHERE board = ? AND key = 'NT-1'", e.board); err != nil {
		t.Fatalf("corrupt sha: %v", err)
	}
	_, err := e.core.GetNote(e.ctx(), e.board, "NT-1")
	if err == nil {
		t.Fatal("sha-mismatch: expected a refusal, got a serve")
	}
	ce, ok := model.As(err)
	if !ok || !strings.Contains(ce.Message, "sha-mismatch") {
		t.Fatalf("refusal = %v, want the named sha-mismatch", err)
	}
}

// The list: creation order (the notes sequence), newest last, paged
// with the list idiom's cursor law (a full page with rows past it
// carries a next cursor; the last partial page carries none).
func TestNoteListOrder(t *testing.T) {
	e := newEnv(t, model.W1Default)
	for i, title := range []string{"first", "second", "third"} {
		key := e.add(t, title, nil)
		e.move(t, key.Key, "ready", "", "setup")
		e.claim(t, "alice")
		e.done(t, key.Key, fmt.Sprintf("evidence %d", i+1), "alice")
	}
	page, err := e.core.ListNotes(e.ctx(), e.board, 0, 0)
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	if len(page.Items) != 3 {
		t.Fatalf("page = %d notes, want 3", len(page.Items))
	}
	want := []string{"NT-1", "NT-2", "NT-3"}
	for i, n := range page.Items {
		if n.Key != want[i] {
			t.Fatalf("order = %v, want %v", []string{page.Items[0].Key, page.Items[1].Key, page.Items[2].Key}, want)
		}
	}
	// The page law: limit 2 → two items + a next cursor.
	page2, err := e.core.ListNotes(e.ctx(), e.board, 2, 0)
	if err != nil || len(page2.Items) != 2 || page2.NextCursor == nil {
		t.Fatalf("limit 2: %d items, cursor %v (%v)", len(page2.Items), page2.NextCursor, err)
	}
	page3, err := e.core.ListNotes(e.ctx(), e.board, 2, 2)
	if err != nil || len(page3.Items) != 1 || page3.NextCursor != nil {
		t.Fatalf("cursor 2: %d items, cursor %v (%v)", len(page3.Items), page3.NextCursor, err)
	}
}

// The property pin (docs/engine-features.md): a bounded random walk of
// legal moves over a review-gated board never produces a note without
// its done task — and every done task carries exactly its note. The
// walk uses only the face's legal operations (a refused move is legal
// noise: it writes nothing, including no note); the invariant is
// asserted after EVERY step, whatever the mix. Seeded, stdlib-only,
// inside the bar's budget. The test comment cites the law it pins:
// "a note exists iff its task is in the primary end" (the provenance
// law, docs/engine-features.md §2).
func TestNotePropertyPin(t *testing.T) {
	e := newEnv(t, model.W2ReviewGated)
	rng := rand.New(rand.NewSource(7))
	agents := []string{"alice", "bob"}
	// The board: one plain task, one reviewer-gated, one that stays in
	// the pool, plus a parent/child pair for the rollup path.
	plain := e.add(t, "prop plain", nil).Key
	gated := e.add(t, "prop gated", func(s *model.TaskSpec) { s.Reviewer = "carol" }).Key
	qualifyReviewer(t, e, "carol") // the gated task's reviewer must exist
	idle := e.add(t, "prop idle", nil).Key
	parent := e.add(t, "prop parent", nil).Key
	child := e.add(t, "prop child", func(s *model.TaskSpec) { s.Parent = parent }).Key
	tasks := []string{plain, gated, idle, parent, child}

	checkInvariant := func() {
		for _, k := range tasks {
			row := e.task(t, k)
			n, err := store.GetNoteByTaskKey(e.ctx(), e.core.db, e.board, k)
			if err != nil {
				t.Fatalf("probe %s: %v", k, err)
			}
			if row.Status == "done" && n == nil {
				t.Fatalf("invariant broken: %s is done with NO note", k)
			}
			if row.Status != "done" && n != nil {
				t.Fatalf("invariant broken: %s is %s but carries note %s", k, row.Status, n.Key)
			}
			if n != nil && n.TaskKey != k {
				t.Fatalf("invariant broken: note %s points at %s, want %s", n.Key, n.TaskKey, k)
			}
		}
	}

	try := func(fn func() error) {
		if err := fn(); err != nil {
			// A refusal is legal noise: the move (and any note) rolled
			// back. The invariant still holds — that is the point.
		}
	}

	for step := 0; step < 300; step++ {
		k := tasks[rng.Intn(len(tasks))]
		row := e.task(t, k)
		switch rng.Intn(8) {
		case 0: // backlog → ready (the only entry into the pool)
			if row.Status == "backlog" {
				try(func() error {
					_, err := e.core.MoveTask(e.ctx(), e.board, k, "ready", "", nil, agents[rng.Intn(2)])
					return err
				})
			}
		case 1: // claim the best ready task (the open pool)
			try(func() error {
				_, err := e.core.Claim(e.ctx(), e.board, agents[rng.Intn(2)], "", nil)
				return err
			})
		case 2: // active → review
			if row.Status == "in_progress" && row.Assignee != "" {
				try(func() error {
					_, err := e.core.MoveTask(e.ctx(), e.board, k, "review", "for review", nil, row.Assignee)
					return err
				})
			}
		case 3: // review → approve (by the named reviewer)
			if row.Status == "review" && row.Reviewer != "" {
				try(func() error {
					_, err := e.core.Approve(e.ctx(), e.board, k, "lgtm", nil, row.Reviewer)
					return err
				})
			}
		case 4: // review → reject (back to active)
			if row.Status == "review" && row.Reviewer != "" {
				try(func() error {
					_, err := e.core.Reject(e.ctx(), e.board, k, "not yet", nil, row.Reviewer)
					return err
				})
			}
		case 5: // active → done (the gate allows it when it allows it)
			if row.Status == "in_progress" && row.Assignee != "" {
				try(func() error {
					_, err := e.core.Done(e.ctx(), e.board, k, "evidence", nil, row.Assignee)
					return err
				})
			}
		case 6: // → cancelled (legal from any non-terminal status)
			if row.Status != "done" && row.Status != "cancelled" {
				actor := agents[rng.Intn(2)]
				if row.Status == "in_progress" {
					actor = row.Assignee // the held row moves only by its holder
				}
				try(func() error {
					_, err := e.core.MoveTask(e.ctx(), e.board, k, "cancelled", "no longer needed", nil, actor)
					return err
				})
			}
		case 7: // a comment (the thread tail grows)
			try(func() error {
				_, err := e.core.AddComment(e.ctx(), e.board, k, fmt.Sprintf("step %d", step), "", agents[rng.Intn(2)])
				return err
			})
		}
		// Advance the clock a little: the TTLs lap, the reaper runs on
		// the next write — claims expiring is legal walk noise too.
		e.clock.advance(time.Duration(1+rng.Intn(50)) * time.Minute)
		checkInvariant()
	}
	// The walk's end state: every done task has its note, nothing else
	// does (asserted after the final step above; one final sweep for
	// the record).
	checkInvariant()
}
