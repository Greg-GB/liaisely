// SPDX-License-Identifier: AGPL-3.0-only

// attention_view.go — the attention projection (M13, LIA-311): one window
// of pending decisions. The human's real question is "what needs my click
// right now?" — and every fact already exists on the board: reviewer
// gates, @mentions, [ops] blocks, open PRs awaiting the merge decision.
//
// A PURE PROJECTION: no new state, no new events — the activity log is untouched by
// a read. A row appears when ANY reason holds (per actor):
//
//	review-gate  the actor is the reviewer and the row sits in the review role
//	mention      the actor is @mentioned in a comment with no later comment
//	             by the actor in that thread (carries the comment sequence)
//	ops-block    the row is blocked with the [ops] label (a human wait)
//	merge-gate   a kind-"pr" artifact's PR is open: the merge decision
//	             is pending (observed through the poller's PR fact)
//	review-gate-empty  the row sits in the review role and no live agent
//	             carries the reviewer role: the gate cannot be closed from
//	             the roster (LIA-702; actor-independent, like ops-block)
//	review-escalated R3: the row sits in the review role, its recorded
//	             decision class is HUMAN, and it is past TWICE the board's
//	             review-stale threshold: the engine has done what it can
//	             (the marks, the pings) and the decision is the owner's —
//	             the one-click signal (actor-independent, like ops-block;
//	             the agent class never carries it — the board acts by
//	             re-picking, it does not escalate)
//
// A row matching several classes appears once, carrying every reason.
// Sorted priority desc, then created_at (the list verbs' order), paged
// like the other list verbs (default 50, offset cursor).
package logic

import (
	"context"
	"sort"
	"strconv"

	"github.com/Greg-GB/liaisely/internal/model"
	"github.com/Greg-GB/liaisely/internal/store"
)

// Attention is the per-actor projection: the pending decisions the
// actor's click could resolve (M13, LIA-311). An empty actor is legal:
// the actor-independent reasons (ops-block, merge-gate) stand alone, the
// actor-dependent ones (review-gate, mention) simply cannot hold. Empty
// board or no matching rows: an empty page, not an error.
func (c *Core) Attention(ctx context.Context, board, actor string, limit, cursor int) (*model.Page[model.AttentionEntry], error) {
	if limit <= 0 {
		limit = DefaultListLimit
	}
	if limit > MaxListLimit {
		limit = MaxListLimit
	}
	b, err := c.GetBoard(ctx, board)
	if err != nil {
		return nil, err
	}
	var reviewSt, blockedSt string
	if st, ok := b.Workflow.ByRole(model.RoleReview); ok {
		reviewSt = st.Key
	}
	if st, ok := b.Workflow.ByRole(model.RoleBlocked); ok {
		blockedSt = st.Key
	}

	// Every task on the board (the zero TaskFilter is unfiltered; the
	// projection is board-wide, so the pages are walked to exhaustion —
	// boards are small, the in-memory policy of the comment lists).
	var tasks []*store.TaskRow
	next := 0
	for {
		rows, n, err := store.ListTasks(ctx, c.db, board, model.TaskFilter{}, MaxListLimit, next)
		if err != nil {
			return nil, model.Internalf("list tasks: %v", err)
		}
		tasks = append(tasks, rows...)
		if n <= 0 {
			break
		}
		next = n
	}

	// Every board comment (id-ordered: the thread sequence) — the mention
	// facts. CommentsForExport is the board-scoped variant of ListComments.
	comments, err := store.CommentsForExport(ctx, c.db, board)
	if err != nil {
		return nil, model.Internalf("list comments: %v", err)
	}
	// The newest comment id by the actor per task: a mention is unresolved
	// when no later comment by the actor exists in its thread.
	actorMaxByTask := map[int64]int64{}
	for _, cm := range comments {
		if cm.Author == actor && cm.ID > actorMaxByTask[cm.TaskID] {
			actorMaxByTask[cm.TaskID] = cm.ID
		}
	}
	// The newest unresolved mention per task (the request to answer).
	mentionSeqByTask := map[int64]int64{}
	if actor != "" {
		for _, cm := range comments {
			if cm.At == nil || *cm.At != actor {
				continue
			}
			if cm.ID > actorMaxByTask[cm.TaskID] && cm.ID > mentionSeqByTask[cm.TaskID] {
				mentionSeqByTask[cm.TaskID] = cm.ID
			}
		}
	}

	// The actor's thread-read watermarks (LIA-681): taskID -> the highest
	// comment id the actor's read saw. A mention at or below the
	// watermark is seen — the read is the acknowledgment (a post-merge
	// cross-review verdict needs a look, not a reply).
	readWatermarks := map[int64]int64{}
	if actor != "" {
		ids := make([]int64, 0, len(tasks))
		for _, t := range tasks {
			ids = append(ids, t.ID)
		}
		readWatermarks, err = store.ThreadReadsForActor(ctx, c.db, ids, actor)
		if err != nil {
			return nil, model.Internalf("read watermarks: %v", err)
		}
	}

	// The terminal keys (the end role): a terminal row needs no click —
	// it leaves the window (the terminal-row law, LIA-534/LIA-530,
	// extended to this projection: a done row's mention is history, not
	// a pending decision).
	terminal := map[string]bool{}
	for _, k := range endKeys(b.Workflow) {
		terminal[k] = true
	}

	// The live-reviewer fact (LIA-702): a row in the review role is stuck
	// when no LIVE agent carries the reviewer role — the standing mark
	// (the board-level condition; it complements the LIA-680 transition
	// wake, which fires when a NAMED reviewer dies). The liveness law is
	// the roster's (WhoBoard): a board touch inside the window. The
	// agent kind filter is the law, not the touch discipline (operators
	// take no part in the roster).
	now := c.clock.Now()
	liveReviewer := false
	{
		touches, err := store.ListBoardAgents(ctx, c.db, board)
		if err != nil {
			return nil, model.Internalf("list board agents: %v", err)
		}
		for _, tb := range touches {
			g, err := store.GetAgent(ctx, c.db, tb.Name)
			if err != nil {
				return nil, model.Internalf("load agent %s: %v", tb.Name, err)
			}
			if g == nil || g.Kind == string(model.AgentKindOperator) {
				continue // deleted since its touch / no roster part
			}
			if now.Sub(tb.LastTouch) <= LivenessWindow {
				for _, r := range g.Roles {
					if r == model.RoleReviewer {
						liveReviewer = true
					}
				}
			}
		}
	}

	// The poller's PR facts, indexed by (task, pr) — the merge-gate facts.
	prOpen := map[string]bool{} // "task-key\x00pr-ref"
	// The late-hold facts (M14, LIA-613): the same index, restricted to
	// the facts with a stamped appearance and a still-open PR (a
	// terminal PR's window has passed — the mark clears with the state).
	lateHold := map[string]bool{}
	facts, err := store.ListPRFactsForBoard(ctx, c.db, board)
	if err != nil {
		return nil, model.Internalf("list pr facts: %v", err)
	}
	for _, f := range facts {
		if f.State == "open" {
			prOpen[f.TaskKey+"\x00"+f.PRRef] = true
		}
		if f.State == "open" && f.LateHoldAt != nil {
			lateHold[f.TaskKey+"\x00"+f.PRRef] = true
		}
	}
	// The board's active role: a late-hold mark shows only while the
	// row is in it (the mark clears when the row leaves the active
	// role — the window it names has moved on).
	var activeSt string
	if st, ok := b.Workflow.ByRole(model.RoleActive); ok {
		activeSt = st.Key
	}

	// The review-stale threshold (the R3 escalation's base): the board's
	// attention config against the engine default.
	_, _, reviewThresh, _, _, _, _ := thresholds(b.Workflow.Attention)

	// Classify: one entry per matching task, every reason it carries.
	entries := make([]model.AttentionEntry, 0, len(tasks))
	for _, t := range tasks {
		if terminal[t.Status] {
			continue // a terminal row needs no click (LIA-681)
		}
		reasons := []model.AttentionReason{}
		if actor != "" && t.Reviewer == actor && reviewSt != "" && t.Status == reviewSt {
			reasons = append(reasons, model.AttentionReason{Reason: model.AttentionReviewGate})
		}
		// The gate-empty standing mark (LIA-702): a row in the review role
		// whose gate no live agent can close. Actor-independent — it shows
		// for the actorless read as for any actor (like ops-block).
		if reviewSt != "" && t.Status == reviewSt && !liveReviewer {
			reasons = append(reasons, model.AttentionReason{Reason: model.AttentionGateEmpty})
		}
		// The review-escalation reason (R3): a HUMAN-class row past twice
		// the review-stale threshold — the engine has acted (the marks,
		// the pings) and the decision is the owner's: the one-click
		// signal. Actor-independent (like ops-block); the agent class
		// never carries it (the board acts by re-picking, it does not
		// escalate), and the none class never (no review is required).
		if reviewSt != "" && t.Status == reviewSt && taskDecisionClass(t) == model.ReviewClassHuman &&
			now.Sub(t.UpdatedAt) > 2*reviewThresh {
			reasons = append(reasons, model.AttentionReason{Reason: model.AttentionReviewEscalated})
		}
		if actor != "" {
			if seq, ok := mentionSeqByTask[t.ID]; ok {
				// The seen law (LIA-681): a mention at or below the
				// mentioned agent's read watermark is answered by the
				// read itself.
				if to, ok := readWatermarks[t.ID]; !ok || to < seq {
					reasons = append(reasons, model.AttentionReason{Reason: model.AttentionMention, CommentSeq: &seq})
				}
			}
		}
		if blockedSt != "" && t.Status == blockedSt && hasLabel(t, "ops") {
			reasons = append(reasons, model.AttentionReason{Reason: model.AttentionOpsBlock})
		}
		for _, a := range t.Artifacts {
			if a.Kind == "pr" && prOpen[t.Key+"\x00"+a.Ref] {
				reasons = append(reasons, model.AttentionReason{Reason: model.AttentionMergeGate})
				break
			}
		}
		if activeSt != "" && t.Status == activeSt {
			for _, a := range t.Artifacts {
				if a.Kind == "pr" && lateHold[t.Key+"\x00"+a.Ref] {
					reasons = append(reasons, model.AttentionReason{Reason: model.AttentionLateHold})
					break
				}
			}
		}
		if len(reasons) == 0 {
			continue
		}
		entries = append(entries, model.AttentionEntry{
			Key:     t.Key,
			Reasons: reasons,
			Task: model.AttentionTask{
				Title:       t.Title,
				Status:      t.Status,
				Priority:    t.Priority,
				Assignee:    t.Assignee,
				Reviewer:    t.Reviewer,
				CreatedAt:   t.CreatedAt,
				ReviewClass: recordedClass(t),
			},
		})
	}

	// The list verbs' order: priority desc, created_at asc, key asc
	// (the final tie-break keeps the page deterministic).
	sort.Slice(entries, func(i, j int) bool {
		if entries[i].Task.Priority != entries[j].Task.Priority {
			return entries[i].Task.Priority > entries[j].Task.Priority
		}
		if !entries[i].Task.CreatedAt.Equal(entries[j].Task.CreatedAt) {
			return entries[i].Task.CreatedAt.Before(entries[j].Task.CreatedAt)
		}
		return entries[i].Key < entries[j].Key
	})

	// Offset paging (the other list verbs' in-memory policy).
	if cursor > len(entries) {
		cursor = len(entries)
	}
	end := cursor + limit
	if end > len(entries) {
		end = len(entries)
	}
	page := &model.Page[model.AttentionEntry]{Items: entries[cursor:end]}
	if end < len(entries) {
		s := strconv.Itoa(end)
		page.NextCursor = &s
	}
	return page, nil
}
