// SPDX-License-Identifier: AGPL-3.0-only

// review_reflex.go — the deterministic review-routing reflex (LIA-441,
// the LIA-8 design spike §3). A row entering or sitting in the review
// role with an empty reviewer is, pre-reflex, a stall: the R1 ping is
// suppressed (reasonNoReviewer) and only a human naming a reviewer
// unblocks it — unambiguous at N=2, a guess at N>=3.
//
// The law (the spike, verbatim in intent):
//
//	candidates = [ a in roster |
//	               a alive on THIS board        (per-board touch in window)
//	               AND "reviewer" in a.roles
//	               AND a.name != task.assignee  (the LIA-7 law, structural)
//	               AND a.name != task.created_by (the LIA-807 law, structural —
//	               the creator is never their own row's reviewer)
//	               AND a.held_task == nil ]     (idle — R4's definition)
//	pick = head(sort(candidates by name))      (stable, stateless)
//
// The pick is written to task.reviewer by the engine as a REFLEX (actor
// "board", the blocker-release/ceiling precedent): one task-patched
// event, then the existing R1 ping fires at the named reviewer.
// R1/R2 are unchanged — they already do the right thing once the field
// is non-empty. The pick is a pure function of roster + task state, so a
// restart or a replayed event converges on the same agent (the review
// idempotency guard prevents a double ping). NO candidates -> the caller
// keeps today's behavior byte-for-byte: the entry refusal stands (or
// the row sits with the ping suppressed).
//
// "Alive on this board AND idle" reduces to "touched this board within
// the window": liveness via a held claim implies holding a task, and a
// candidate must hold none — so the held-claim arm of the liveness law
// can never admit a candidate (the WhoBoard predicate, minus the arm
// the idle law forbids).
package logic

import (
	"context"
	"database/sql"
	"encoding/json"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/Greg-GB/liaisely/internal/model"
	"github.com/Greg-GB/liaisely/internal/store"
)

// pickReviewReflex returns the deterministic pick for the row's review
// routing, or "" when no candidate exists (today's behavior stands).
// See the file comment for the law. The creator exclusion (LIA-807):
// the row's creator is never a candidate for their own row — the
// LIA-806 incident (reflex re-picked the only live agent, the creator,
// into an unresolvable self-review loop) is the shape this prevents;
// with the creator excluded the no-candidate shape stands instead.
func (c *Core) pickReviewReflex(ctx context.Context, tx *sql.Tx, board, activeStatus, assignee, creator string, now time.Time) (string, error) {
	touches, err := store.ListBoardAgents(ctx, tx, board)
	if err != nil {
		return "", model.Internalf("list board agents: %v", err)
	}
	candidates := make([]string, 0, len(touches))
	for _, r := range touches {
		if r.Name == assignee {
			continue // the identity law, made structural
		}
		if r.Name == creator {
			continue // the self-review law, made structural (LIA-807)
		}
		g, err := store.GetAgent(ctx, tx, r.Name)
		if err != nil {
			return "", model.Internalf("load agent %s: %v", r.Name, err)
		}
		if g == nil {
			continue // ghost: the global row was deleted since the touch
		}
		if g.Kind == string(model.AgentKindOperator) {
			continue // authority is not a worker reviewer
		}
		if !slices.Contains(g.Roles, model.RoleReviewer) {
			continue // the qualification law
		}
		if now.Sub(r.LastTouch) > LivenessWindow {
			continue // dead on this board (the touched arm of liveness)
		}
		held, err := store.HeldTaskOf(ctx, tx, board, r.Name, activeStatus, now)
		if err != nil {
			return "", model.Internalf("held task lookup: %v", err)
		}
		if held != "" {
			continue // not idle (R4's definition)
		}
		candidates = append(candidates, r.Name)
	}
	sort.Strings(candidates)
	if len(candidates) == 0 {
		return "", nil
	}
	return candidates[0], nil
}

// applyReviewReflex runs the reflex for a row in (or entering) the
// review role with an empty reviewer: it names the pick on the row as
// the board actor — the reviewer field write plus ONE task-patched
// event (the engine state write, not a wake: "push is attention" is
// preserved for what it governs). It returns the named reviewer and the
// reflex event's seq (0 when none — the caller publishes it with its
// own seqs), or "" when no candidate exists (the caller keeps today's
// behavior).
func (c *Core) applyReviewReflex(ctx context.Context, tx *sql.Tx, b *store.BoardRow, t *store.TaskRow, wf *model.Workflow, now time.Time) (string, int64, error) {
	activeStatus, hasActive := wf.ByRole(model.RoleActive)
	if !hasActive {
		return "", 0, nil // no active role: nothing to be idle about; the refusal stands
	}
	pick, err := c.pickReviewReflex(ctx, tx, b.Key, activeStatus.Key, t.Assignee, t.CreatedBy, now)
	if err != nil || pick == "" {
		return pick, 0, err
	}
	r := pick
	if err := store.UpdateTaskFields(ctx, tx, t.ID, store.TaskFieldsPatch{Reviewer: &r}); err != nil {
		return "", 0, model.Internalf("review reflex: set reviewer: %v", err)
	}
	seq, err := c.appendEventTx(ctx, tx, b, t.ID, string(model.EventTaskPatched),
		boardActor, map[string]any{"reviewer": pick, "reflex": boardActor}, now)
	if err != nil {
		return "", 0, err
	}
	return pick, seq, nil
}

// --- R3: the sweep's review reflexes (the review-rules rollout,
// docs/review-rules.md §3; LIA-727). The reviewer pool as a
// reflex, not a convention: no row sits in review on a dead end
// silently. Two reflexes, both board actors (the blocker-release
// precedent), both running inside the attention sweep's transaction so
// state, events, and reflex effects commit or roll back together:
//
//  1. dead-named-reviewer re-pick — a row in the review role whose
//     NAMED reviewer is dead on this board (the same per-board
//     liveness predicate as the reviewer-dead mark) is re-picked: the
//     deterministic pick (the LIA-441 candidate law) is written to the
//     row, recorded through the R1 decision path (rule
//     reflex:dead-reviewer), and pinged (the R1 wake). The class must
//     admit an agent: a human-class row needs a human (a dead owner is
//     the owner's problem, not a re-pick), a none-class row needs no
//     reviewer at all. No candidate: today's behavior stands
//     byte-for-byte (the mark and the assignee wake are the whole
//     reaction).
//
//  2. the 2x-stale escalation — past twice the board's review-stale
//     threshold the engine acts: the agent class (and the uncomputed
//     row, whose gate law is the agent's) re-runs the pick — a
//     different live qualified agent re-picks (the row state clock
//     resets: the condition clears in-tick), the same agent (or none)
//     gets a re-ping (one per episode); the human class escalates to
//     the owner's queue (the mark and the attention window's reason —
//     the one-click signal, no mutation).
//
// The pick is a pure function of roster + task state, so a restart or a
// replayed event converges on the same agent; the no-churn law and the
// mark transition keep the reflex idempotent (one ping per episode).
// No reflex fires on a terminal row (the review role is non-terminal by
// construction; the dispatcher refuses every other role).

// boardLiveness is the per-board liveness predicate (the WhoBoard law,
// stats.go): the agent's last touch on THIS board must be within
// LivenessWindow; an agent with no touch row has never been here —
// dead for this board. ever distinguishes the two dead shapes (the
// mark's prose).
func boardLiveness(ctx context.Context, tx *sql.Tx, board, name string, now time.Time) (alive, ever bool, err error) {
	touches, err := store.ListBoardAgents(ctx, tx, board)
	if err != nil {
		return false, false, model.Internalf("list board agents: %v", err)
	}
	for _, tb := range touches {
		if tb.Name == name {
			return now.Sub(tb.LastTouch) <= LivenessWindow, true, nil
		}
	}
	return false, false, nil
}

// taskDecisionClass returns the row's recorded review decision's class
// (R1) — "" when no decision is recorded (the uncomputed row, whose
// gate law the agent class stands for).
func taskDecisionClass(t *store.TaskRow) string {
	if t.ReviewDecisionJSON == nil {
		return ""
	}
	var d model.ReviewDecision
	if json.Unmarshal([]byte(*t.ReviewDecisionJSON), &d) != nil {
		return "" // undecodable: treat as uncomputed (never act on a guess)
	}
	return d.Class
}

// pingReviewerTx is the R1 ping (the LIA-697 wake shape): the
// @-mention event that carries the review assignment to the named
// reviewer's loop (comment_id 0: the event is the carrier, no
// comment). The reflex's re-pick rides it: the new reviewer's loop
// wakes exactly as on a review entry.
func (c *Core) pingReviewerTx(ctx context.Context, tx *sql.Tx, b *store.BoardRow,
	t *store.TaskRow, reviewer string, now time.Time) (int64, error) {
	if reviewer == "" {
		return 0, nil
	}
	seq, err := c.appendEventTx(ctx, tx, b, t.ID, string(model.EventMentioned), boardActor,
		map[string]any{"at": reviewer, "comment_id": 0}, now)
	if err != nil {
		return 0, err
	}
	if c.obs != nil {
		c.obs.OnMention(reviewer)
	}
	return seq, nil
}

// rePickReviewerTx is the re-pick's write: clear + rewrite the
// reviewer field (a real mutation — the version bumps, the row state
// clock resets), the task-patched event (the reflex names itself), the
// R1 decision record (the rule names the reflex; the no-churn law stands:
// a replay with the identical record writes nothing), and the R1 ping at
// the newly named reviewer. The in-memory row is kept in sync so the
// sweep's mark computation sees the post-action state.
func (c *Core) rePickReviewerTx(ctx context.Context, tx *sql.Tx, b *store.BoardRow,
	t *store.TaskRow, pick, rule, reason string, now time.Time) ([]int64, error) {
	r := pick
	if err := store.UpdateTaskFields(ctx, tx, t.ID, store.TaskFieldsPatch{
		Reviewer: &r, Actor: boardActor, Now: now,
	}); err != nil {
		return nil, model.Internalf("review reflex: set reviewer: %v", err)
	}
	seqs := make([]int64, 0, 3)
	seq, err := c.appendEventTx(ctx, tx, b, t.ID, string(model.EventTaskPatched),
		boardActor, map[string]any{"reviewer": pick, "reflex": rule}, now)
	if err != nil {
		return nil, err
	}
	seqs = append(seqs, seq)
	d := model.ReviewDecision{
		Class: model.ReviewClassAgent, Reviewer: pick,
		Reason: reason, Rule: rule, DecidedAt: now, DecidedBy: boardActor,
	}
	if s, err := c.writeDecisionTx(ctx, tx, b, t, &d, now); err != nil {
		return nil, err
	} else if s > 0 {
		seqs = append(seqs, s)
	}
	if s, err := c.pingReviewerTx(ctx, tx, b, t, pick, now); err != nil {
		return nil, err
	} else if s > 0 {
		seqs = append(seqs, s)
	}
	// The in-memory row: the field, the row state clock (the 2x
	// condition clears in-tick), and the version (the caller's
	// ifVersion parity).
	t.Reviewer = pick
	t.UpdatedAt = now
	t.Version++
	return seqs, nil
}

// deadReviewerReflexTx re-picks a review row whose NAMED reviewer is
// dead on this board (the caller checked the liveness predicate and the
// class gate). It returns the reflex's event seqs (nil when no
// candidate exists: today's behavior stands — the mark and the
// assignee wake are the whole reaction, byte-for-byte).
func (c *Core) deadReviewerReflexTx(ctx context.Context, tx *sql.Tx, b *store.BoardRow,
	wf *model.Workflow, t *store.TaskRow, now time.Time) ([]int64, error) {
	activeStatus, hasActive := wf.ByRole(model.RoleActive)
	if !hasActive {
		return nil, nil // no active role: nothing to be idle about; the refusal stands
	}
	pick, err := c.pickReviewReflex(ctx, tx, b.Key, activeStatus.Key, t.Assignee, t.CreatedBy, now)
	if err != nil {
		return nil, err
	}
	if pick == "" {
		return nil, nil // no candidate: the mark stands (the no-candidate shape)
	}
	return c.rePickReviewerTx(ctx, tx, b, t, pick, "reflex:dead-reviewer",
		"the named reviewer is dead on this board; the board re-picked a live qualified agent", now)
}

// staleEscalationReflexTx is the 2x-stale escalation (the caller
// checked the row is past twice the review-stale threshold). It returns
// the action taken ("repick", "reping", "mark", "none") and the event
// seqs. The human class takes no mutation (the escalation is the mark
// and the attention window's reason — the owner's one-click signal); the
// none class takes no action at all (no review is required: the row's
// stall is not a review stall); the agent class (and the uncomputed
// row) re-runs the pick — a different live qualified agent re-picks,
// the same agent (or no candidate) gets a re-ping, once per episode
// (the mark transition: a tick where the escalated mark already stands
// writes nothing).
func (c *Core) staleEscalationReflexTx(ctx context.Context, tx *sql.Tx, b *store.BoardRow,
	wf *model.Workflow, t *store.TaskRow, have string, now time.Time) (string, []int64, error) {
	class := taskDecisionClass(t)
	if class == model.ReviewClassHuman {
		return "mark", nil, nil // the owner's queue is the escalation
	}
	if class == model.ReviewClassNone {
		return "none", nil, nil // no review is required: no escalation
	}
	activeStatus, hasActive := wf.ByRole(model.RoleActive)
	if !hasActive {
		return "none", nil, nil
	}
	pick, err := c.pickReviewReflex(ctx, tx, b.Key, activeStatus.Key, t.Assignee, t.CreatedBy, now)
	if err != nil {
		return "none", nil, err
	}
	if pick != "" && pick != t.Reviewer {
		seqs, err := c.rePickReviewerTx(ctx, tx, b, t, pick, "reflex:stale",
			"the review sat 2x the review-stale threshold; the board re-picked a live qualified agent", now)
		return "repick", seqs, err
	}
	// The pick is the named reviewer (or there is none): the re-ping —
	// one board-actor wake comment at the named reviewer, once per
	// episode. The episode is the mark transition: it fires when the
	// row's standing mark is not the escalated one yet and is one of
	// the review-stall family (a higher-priority mark — merged-pr,
	// the schedule classes — tells the row's own story; when it
	// clears, the next tick transitions and re-pings). A row with no
	// reviewer at all (the unclaimable edge) gets the mark alone.
	if have != MarkReviewEscalated && t.Reviewer != "" &&
		(have == "" || strings.HasPrefix(have, MarkReviewStale) ||
			strings.HasPrefix(have, MarkReviewerDead) ||
			strings.HasPrefix(have, MarkReviewerStale)) {
		body := "2x review-stale escalation: this row has sat in review past twice the board's review-stale threshold with no action — review it (the board re-pinged you; a re-pick to a live qualified agent stands if you are unreachable)"
		id, err := store.AddComment(ctx, tx, t.ID, boardActor, body, t.Reviewer, now)
		if err != nil {
			return "none", nil, model.Internalf("stale escalation: re-ping comment: %v", err)
		}
		seqs := make([]int64, 0, 2)
		seq, err := c.appendEventTx(ctx, tx, b, t.ID, string(model.EventCommented),
			boardActor, map[string]any{"comment_id": id}, now)
		if err != nil {
			return "none", nil, err
		}
		seqs = append(seqs, seq)
		seq, err = c.appendEventTx(ctx, tx, b, t.ID, string(model.EventMentioned),
			boardActor, map[string]any{"at": t.Reviewer, "comment_id": id}, now)
		if err != nil {
			return "none", nil, err
		}
		seqs = append(seqs, seq)
		if c.obs != nil {
			c.obs.OnMention(t.Reviewer)
		}
		return "reping", seqs, nil
	}
	return "none", nil, nil
}

// reviewSettled reports whether the row's review is already settled by
// a recorded verdict (LIA-857): a PR fact carrying the reviewer's
// judgment (ReviewVerdict pass|fail — the face path's report, M11,
// LIA-128) or a terminal PR state (merged|closed — the review is moot
// or post-merge, the reviewmoot law's shape: close with a verdict
// note). A settled review needs a CLOSER (the creator's cancel law /
// the assignee's exit), not a reviewer — the reflexes must not spend a
// review assignment against a verdict already on the record (the
// LIA-847 instance: the named reviewer's PASS was on the record, the
// PR merged, the reviewer died before closing; the re-pick bought a
// redundant full review). The check is machine-readable only — a
// free-form comment is not a verdict signal (engagement is not a
// verdict; the reviewer-died-before-reviewing re-pick stands, which is
// the shape the reflex exists for).
func reviewSettled(ctx context.Context, tx *sql.Tx, b *store.BoardRow, t *store.TaskRow) (bool, error) {
	facts, err := store.ListPRFacts(ctx, tx, b.Key, t.Key)
	if err != nil {
		return false, model.Internalf("pr facts: %v", err)
	}
	for _, f := range facts {
		if f.ReviewVerdict != "" || f.State == model.PRStateMerged || f.State == model.PRStateClosed {
			return true, nil
		}
	}
	return false, nil
}

// sweepReviewReflexes runs R3's review reflexes for one row inside the
// attention sweep's transaction: the dead-named-reviewer re-pick, then
// the 2x-stale escalation. It acts only on rows in the review role
// (every other role — including terminal — is refused: no reflex fires
// on a terminal row). It returns the reflexes' event seqs (the caller
// appends them to the sweep's seqs) and keeps the in-memory row in
// sync: a re-pick resets the row state clock, so the mark computed
// after the reflexes sees the post-action state (a re-picked row clears
// its dead/stale marks in-tick; the episode is the events, not the
// mark). have is the row's stored attention mark (the re-ping's
// episode test).
func (c *Core) sweepReviewReflexes(ctx context.Context, tx *sql.Tx, b *store.BoardRow,
	wf *model.Workflow, t *store.TaskRow, now time.Time, review time.Duration, have string) ([]int64, error) {
	st, ok := wf.Status(t.Status)
	if !ok || st.Role != model.RoleReview {
		return nil, nil
	}
	var seqs []int64
	class := taskDecisionClass(t)
	// A recorded verdict settles the review (LIA-857): the row needs a
	// CLOSER, not a reviewer — neither reflex may spend a review
	// assignment against it. The stale branch is gated too: a skipped
	// re-pick leaves the row state clock standing, so the same tick's
	// stale escalation would otherwise re-pick the very row the verdict
	// check just protected.
	settled, err := reviewSettled(ctx, tx, b, t)
	if err != nil {
		return nil, err
	}
	// (1) The dead-named-reviewer re-pick: the gate is a rendezvous
	// with a live reviewer; a dead one is a dead end. The class must
	// admit an agent (a human-class row needs a human, a none-class row
	// needs no reviewer at all).
	if !settled && t.Reviewer != "" && (class == model.ReviewClassAgent || class == "") {
		alive, _, err := boardLiveness(ctx, tx, b.Key, t.Reviewer, now)
		if err != nil {
			return nil, err
		}
		if !alive {
			rseqs, err := c.deadReviewerReflexTx(ctx, tx, b, wf, t, now)
			if err != nil {
				return nil, err
			}
			seqs = append(seqs, rseqs...)
		}
	}
	// (2) The 2x-stale escalation: past twice the threshold the board
	// acts. A re-pick resets the row state clock (the in-memory row is
	// in sync), so the condition clears in-tick and this branch only
	// runs when the dead branch left the clock standing.
	if !settled && now.Sub(t.UpdatedAt) > 2*review {
		_, rseqs, err := c.staleEscalationReflexTx(ctx, tx, b, wf, t, have, now)
		if err != nil {
			return nil, err
		}
		seqs = append(seqs, rseqs...)
	}
	return seqs, nil
}
