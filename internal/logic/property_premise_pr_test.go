// SPDX-License-Identifier: AGPL-3.0-only

// property_premise_pr_test.go — property pin for the premise-pr
// attention mark (the fossil class, verification convention 6,
// AGENTS.md): a seeded random walk over legal operations fails on any
// sequence that breaks the invariants
//
//	a non-terminal row carries the premise-pr mark if and only if the
//	text it names (refs planted by the walk's own setup — the check
//	never reuses the engine's extraction) carries a terminal fact on
//	the board that is NOT one of the row's own artifacts, and the mark
//	text is byte-exact; no sweep ever moves a row; a second sweep with
//	no state change writes nothing (marked exactly once).
//
// The walk's rows are plain — no due, no cost, no mentions, no review
// labels, no children — and the clock advances at most 5 minutes a step
// (the whole walk stays under the active-stale 4h threshold), so
// premise-pr is the only class that can fire on the premise row and the
// iff is exact on the mark string, byte for byte. The source row and
// the own-artifact row carry the PR-family classes (merged-pr/
// terminal-prs/pr-stalled) — the check asserts the premise-pr class
// NEVER marks them (the own-artifact law) rather than pinning their
// family texts.
//
// Seeded (a fixed seed: a failure reproduces) and bounded (a few dozen
// operations over a temp-dir store: the suite stays inside the bar's
// budget).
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

// TestPropertyPremisePR pins the premise-pr mark law (attention.go) on
// the whole reachable state the generator explores: a seeded walk of
// named claims (refusals legal), releases, comments, fact reports (the
// terminal states churning), blocked/ready churn and bounded clock
// advances; after EVERY step the invariants hold on every row, and no
// sweep ever moves one. Both sides are forced to be observed (a mark
// appears, and a mark clears again), whatever the seed does.
func TestPropertyPremisePR(t *testing.T) {
	const seed int64 = 1414001
	e := newEnv(t, model.W1Default)
	rng := rand.New(rand.NewSource(seed))

	// The cast: every agent that acts in the walk holds a channel, so
	// every delivery is a delivered ack, never a not-reached (this walk
	// pins the premise-pr mark, not the delivery outcome).
	for _, a := range []string{"setup", "src-actor", "p3-actor", "w1"} {
		e.holdChannel(t, a)
	}

	// The source row (T-1): claimed, carrying the two artifacts the
	// fact reports churn. Its facts are the premise row's premise.
	src := e.add(t, "source row", nil).Key
	e.move(t, src, "ready", "", "setup")
	if _, err := e.core.ClaimTask(e.ctx(), e.board, src, "src-actor"); err != nil {
		t.Fatalf("claim source: %v", err)
	}
	arts := []model.Artifact{{Kind: "pr", Ref: "7"}, {Kind: "pr", Ref: "8"}}
	v := e.task(t, src).Version
	if _, err := e.core.PatchTask(e.ctx(), e.board, src, TaskPatch{Artifacts: &arts}, &v, "src-actor"); err != nil {
		t.Fatalf("patch artifacts: %v", err)
	}

	// The premise row (T-2): the fossil shape — the text names both
	// refs (both citation idioms), no artifact of its own, ready.
	p1 := e.addAs(t, "Cross-review PR #7 and PR #8", "setup", func(s *model.TaskSpec) {
		s.Description = "PR: https://github.com/Greg-GB/liaisely/pull/7 and pull/8 — the gate outlived them."
	}).Key
	e.move(t, p1, "ready", "", "setup")

	// The plain row (T-3): no ref, no artifact — it never marks.
	p2 := e.addAs(t, "plain row", "setup", nil).Key
	e.move(t, p2, "ready", "", "setup")

	// The own-artifact row (T-4): the text names ref 7 but the row's
	// OWN artifact covers it — premise-pr must never mark it (the
	// merged-pr/terminal-prs family owns the ref; pr-stalled is its
	// resident mark while the row's own artifact stays unobserved).
	// NOTE: p3 is CLAIMED, so the PR family masks the own-skip here
	// (pr-stalled checks before premise-pr) — the unmasked shape is
	// p4's.
	p3 := e.addAs(t, "own row PR #7", "setup", func(s *model.TaskSpec) {
		s.Description = "see PR #7"
	}).Key
	e.move(t, p3, "ready", "", "setup")
	if _, err := e.core.ClaimTask(e.ctx(), e.board, p3, "p3-actor"); err != nil {
		t.Fatalf("claim p3: %v", err)
	}
	arts7 := []model.Artifact{{Kind: "pr", Ref: "7"}}
	v = e.task(t, p3).Version
	if _, err := e.core.PatchTask(e.ctx(), e.board, p3, TaskPatch{Artifacts: &arts7}, &v, "p3-actor"); err != nil {
		t.Fatalf("patch p3 artifact: %v", err)
	}

	// The own-artifact row, UNMASKED (T-5): the cross-review shape —
	// created WITH its own artifact (artifact at creation), text names
	// ref 7, and the terminal facts live on the source row alone. While
	// p4 sits READY the PR family is silent (no own fact; pr-stalled is
	// active-only) — premise-pr is the first class to compute and the
	// own-skip is the only guard, so invariant C on p4 is the pin that
	// sees the skip break. (The walk's claim/release churn moves p4
	// through in_progress too — pr-stalled masks there, C still holds;
	// the ready phase is where the drill bites.)
	p4 := e.addAs(t, "cross-review row PR #7", "setup", func(s *model.TaskSpec) {
		s.Description = "PR: https://github.com/Greg-GB/liaisely/pull/7"
		s.Artifacts = []model.Artifact{{Kind: "pr", Ref: "7"}}
	}).Key
	e.move(t, p4, "ready", "", "setup")

	keys := []string{src, p1, p2, p3, p4}
	markTicks := 0
	clearObserved := 0
	ownSkipObserved := 0
	prevMarked := false
	for step := 0; step < 40; step++ {
		switch rng.Intn(6) {
		case 0: // a named claim (refusals — NOT_READY, the cap, the
			// held row — are legal outcomes, not walk failures)
			agent := "w1"
			if rng.Intn(4) == 0 {
				agent = "src-actor"
			}
			_, _ = e.core.ClaimTask(e.ctx(), e.board, keys[rng.Intn(len(keys))], agent)
		case 1: // release the agent's held row (a no-op when it holds none)
			agent := "w1"
			if hk, err := store.HeldTaskOf(e.ctx(), e.core.db, e.board, agent, "in_progress", e.clock.now); err == nil && hk != "" {
				vv := e.task(t, hk).Version
				_, _ = e.core.Release(e.ctx(), e.board, hk, "walk release", &vv, agent)
			}
		case 2: // row activity: a comment (the stale-family clock)
			key := keys[rng.Intn(len(keys))]
			if _, err := e.core.AddComment(e.ctx(), e.board, key, fmt.Sprintf("walk step %d", step), "", "w1"); err != nil {
				t.Fatalf("comment on %s: %v", key, err)
			}
		case 3: // the fact churn: one ref, one random state (the
			// terminal faces come and go — the premise lives and dies)
			ref := "7"
			if rng.Intn(2) == 0 {
				ref = "8"
			}
			rep := model.PRFactReport{PR: ref}
			switch rng.Intn(3) {
			case 0:
				rep.State = model.PRStateOpen
			case 1:
				rep.State = model.PRStateMerged
				ts := e.clock.now.Add(time.Duration(rng.Intn(60)) * time.Minute)
				rep.MergedAt = &ts
				rep.MergeCommit = "deadbeef"
			case 2:
				rep.State = model.PRStateClosed
			}
			if _, err := e.core.ReportPollerPRFact(e.ctx(), e.board, src, rep); err != nil {
				t.Fatalf("report fact %s: %v", ref, err)
			}
		case 4: // park and pull back a row (blocked/ready churn; legal
			// only from the right status, refusals included)
			key := keys[rng.Intn(len(keys))]
			tk := e.task(t, key)
			switch tk.Status {
			case "ready":
				_, _ = e.core.MoveTask(e.ctx(), e.board, key, "blocked", fmt.Sprintf("walk park %d", step), nil, "setup")
			case "blocked":
				_, _ = e.core.MoveTask(e.ctx(), e.board, key, "ready", fmt.Sprintf("walk unpark %d", step), nil, "setup")
			}
		case 5: // the clock runs — bounded (5 min max a step: the whole
			// walk stays under the active-stale 4h threshold, so the
			// stale family never fires and the iff stays exact)
			e.clock.advance(time.Duration(1+rng.Intn(5)) * time.Minute)
		}
		// The tick, then the invariants on the whole board.
		before := make(map[string][2]string, len(keys))
		for _, k := range keys {
			tk := e.task(t, k)
			before[k] = [2]string{tk.Status, tk.Assignee}
		}
		e.sweep(t)
		e.checkPremisePRWalk(t, keys, before)
		// Marked exactly once: a second sweep with no state change
		// writes nothing, and the marks are byte-identical.
		beforeMarks := make(map[string]string, len(keys))
		for _, k := range keys {
			beforeMarks[k] = markText(t, e, k)
		}
		if n := e.sweep(t); n != 0 {
			t.Fatalf("step %d: the second sweep wrote %d changes (the marks are not marked-exactly-once)", step, n)
		}
		for _, k := range keys {
			if markText(t, e, k) != beforeMarks[k] {
				t.Fatalf("step %d: row %s changed mark across a no-change sweep", step, k)
			}
		}
		// The own-skip side observed (the both-sides convention on the
		// own-artifact law): p4 sits READY with a terminal fact on its
		// cited ref — premise-pr computed on the row and the own-skip
		// suppressed it (invariant C already asserted the mark is
		// absent; this counter proves the state was REACHED, so the
		// pin is live and not vacuous on this seed).
		if e.task(t, p4).Status == "ready" {
			fs, ferr := store.ListPRFactsForBoard(e.ctx(), e.core.db, e.board)
			if ferr != nil {
				t.Fatalf("pr facts: %v", ferr)
			}
			for _, f := range fs {
				if f.PRRef == "7" && (f.State == model.PRStateMerged || f.State == model.PRStateClosed) {
					ownSkipObserved++
					break
				}
			}
		}
		// Both sides of the law, observed on the premise row.
		marked := strings.HasPrefix(markText(t, e, p1), MarkPremisePR)
		if marked {
			markTicks++
		}
		if prevMarked && !marked {
			clearObserved++
		}
		prevMarked = marked
	}
	if markTicks == 0 {
		t.Fatalf("the walk never produced a mark: the mark side of the invariant is unpinned (change the seed)")
	}
	if clearObserved == 0 {
		t.Fatalf("the walk never cleared a mark: the clear side of the invariant is unpinned (change the seed)")
	}
	if ownSkipObserved == 0 {
		t.Fatalf("the walk never observed the own-skip suppressing a mark on the ready own-artifact row: the own-skip side of the invariant is unpinned (change the seed)")
	}
}

// checkPremisePRWalk asserts the walk's invariants after a sweep:
//
//   - (A) the sweep wrote no move: every row keeps its status and
//     assignee (the mark is the only field the sweep writes);
//   - (B) the premise row (p1) carries the premise-pr mark if and only
//     if a planted ref carries a terminal fact — the expected text is
//     re-derived from the FACTS (an independent store read; the walk
//     knows its planted refs, so the check never reuses the engine's
//     text extraction);
//   - (C) the plain row (p2) never marks; the source and own-artifact
//     rows (src, p3, p4) never carry the premise-pr class (the
//     own-artifact law: their refs are their own artifacts — p4 is the
//     UNMASKED shape: ready with its own artifact at creation, the PR
//     family silent, the own-skip the only guard).
func (e *env) checkPremisePRWalk(t *testing.T, keys []string, before map[string][2]string) {
	t.Helper()
	facts, err := store.ListPRFactsForBoard(e.ctx(), e.core.db, e.board)
	if err != nil {
		t.Fatalf("pr facts: %v", err)
	}
	// The terminal facts by ref (the walk's facts live on the source
	// row alone — one holder per ref; the latest report wins if the
	// walk ever adds a holder).
	terminal := map[string]*store.PRFactRow{}
	for _, f := range facts {
		if f.State != model.PRStateMerged && f.State != model.PRStateClosed {
			continue
		}
		if cur := terminal[f.PRRef]; cur == nil || f.LastReported.After(cur.LastReported) {
			terminal[f.PRRef] = f
		}
	}
	for _, key := range keys {
		tk := e.task(t, key)
		if before[key][0] != tk.Status || before[key][1] != tk.Assignee {
			t.Fatalf("invariant A broken: the attention sweep moved row %s (status %q->%q, assignee %q->%q)",
				key, before[key][0], tk.Status, before[key][1], tk.Assignee)
		}
		got := markText(t, e, key)
		if key != keys[1] && strings.HasPrefix(got, MarkPremisePR) {
			t.Fatalf("invariant C broken: row %s (not the premise row) carries the premise-pr mark: %q", key, got)
		}
		if key == keys[2] && got != "" {
			t.Fatalf("invariant C broken: the plain row %s marks: %q", key, got)
		}
		if key != keys[1] {
			continue
		}
		// (B) the premise row: re-derive the expected mark from the
		// planted refs (7 and 8) and the terminal facts.
		var parts []string
		for _, ref := range []string{"7", "8"} {
			f := terminal[ref]
			if f == nil {
				continue
			}
			p := "PR " + ref + " " + f.State
			if f.State == model.PRStateMerged && f.MergedAt != nil {
				p += " " + f.MergedAt.UTC().Format(time.RFC3339)
			}
			p += " (fact on row " + f.TaskKey + ")"
			parts = append(parts, p)
		}
		want := ""
		if len(parts) > 0 && tk.Status != "done" && tk.Status != "cancelled" {
			want = MarkPremisePR + ": " + strings.Join(parts, ", ") +
				", row still in " + tk.Status +
				" — text names it, no kind-pr artifact recorded: record the artifact or disposition the premise"
		}
		if got != want {
			t.Fatalf("invariant B broken: row %s (status %q) carries %q, want %q", key, tk.Status, got, want)
		}
	}
}
