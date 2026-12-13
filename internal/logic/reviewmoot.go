// SPDX-License-Identifier: AGPL-3.0-only

// reviewmoot.go — the terminal-PR review surfacing (M12, LIA-184,
// docs/github-integration.md §3): when a PR fact goes terminal,
// the cross-review task that exists to review that PR becomes moot (or
// post-merge) — the engine says so.
//
// The R8/R9 wakes (internal/dispatcher) tell the PR's OWN row that the
// PR is gone; the review-task side of the same transition was the gap
// (the LIA-170/173/174 instance, 2026-11-11: three stale review rows,
// for PRs #110/#111/#113, hand-surfaced by comment). This law is the
// engine's answer, in the pr-fact write path:
//
//   - the match is machine-readable: a cross-review task records the
//     reviewed PR as a kind="pr" artifact at claim (the AGENTS.md
//     cross-review convention, added with this law — the patch surface
//     is assignee-gated, so the record lands at claim, not create) —
//     the label "review" plus the artifact are the match. A review row
//     without the artifact is not matched: a convention gap, not an error
//   - the surfacing is a board comment on the review row ("the PR fact
//     is <merged|closed> — this review is moot or post-merge: close
//     with a verdict note") plus a wake to the row's assignee (the
//     mention — the sanctioned wake). An unclaimed row degrades to the
//     visible comment + the event log (the R8 "owner if unassigned"
//     shape)
//   - once per terminal transition: the surfacing rides the transition
//     event the pr-fact law already writes — a same-state re-report
//     writes no event and re-surfaces nothing, and a merged PR closing
//     is not a new "closed unmerged" (the R9 shape)
//   - terminal review rows are left alone: a done or cancelled review
//     has nothing left to attend to (the R8 suppression shape)
package logic

import (
	"context"
	"database/sql"
	"time"

	"github.com/Greg-GB/liaisely/internal/model"
	"github.com/Greg-GB/liaisely/internal/store"
)

// mootCommentBody is the surfacing comment, one shape per terminal state
// (the task's pinned text, the state filled in).
func mootCommentBody(state string) string {
	return "the PR fact is " + state + " — this review is moot or post-merge: close with a verdict note"
}

// hasLabel reports whether the row carries the label.
func hasLabel(t *store.TaskRow, label string) bool {
	for _, l := range t.Labels {
		if l == label {
			return true
		}
	}
	return false
}

// hasPRArtifact reports whether the row references ref as a kind="pr"
// artifact (the machine-readable review↔PR link, AGENTS.md).
func hasPRArtifact(t *store.TaskRow, ref string) bool {
	for _, a := range t.Artifacts {
		if a.Kind == "pr" && a.Ref == ref {
			return true
		}
	}
	return false
}

// surfaceMootReviewsTx comments every non-terminal review task that
// references prRef with the moot-review surfacing, waking the row's
// assignee when there is one (the mention event — the sanctioned wake:
// durable in the event log, visible on the assignee's next tick, the
// same shape as an @-mention comment). It runs inside the pr-fact write
// transaction, so the comment, its events, and the fact itself commit or
// roll back together. Returns the seqs of the events it wrote.
func (c *Core) surfaceMootReviewsTx(ctx context.Context, tx *sql.Tx, b *store.BoardRow,
	wf *model.Workflow, prRef, state string, now time.Time) ([]int64, error) {
	tasks, err := store.AllTasks(ctx, tx, b.Key)
	if err != nil {
		return nil, model.Internalf("moot-review surface: list tasks: %v", err)
	}
	var seqs []int64
	for _, t := range tasks {
		if !hasLabel(t, "review") || !hasPRArtifact(t, prRef) {
			continue // the convention gap is not an error
		}
		st, ok := wf.Status(t.Status)
		if !ok || st.Role == model.RoleEnd {
			continue // nothing left to attend to
		}
		at := t.Assignee // "" for an unclaimed row: the comment stays, no wake channel
		id, err := store.AddComment(ctx, tx, t.ID, boardActor, mootCommentBody(state), at, now)
		if err != nil {
			return nil, model.Internalf("moot-review surface %s: add comment: %v", t.Key, err)
		}
		seq, err := c.appendEventTx(ctx, tx, b, t.ID, string(model.EventCommented), boardActor,
			map[string]any{"comment_id": id}, now)
		if err != nil {
			return nil, err
		}
		seqs = append(seqs, seq)
		if at != "" {
			seq, err = c.appendEventTx(ctx, tx, b, t.ID, string(model.EventMentioned), boardActor,
				map[string]any{"at": at, "comment_id": id}, now)
			if err != nil {
				return nil, err
			}
			seqs = append(seqs, seq)
			if c.obs != nil {
				c.obs.OnMention(at)
			}
		}
	}
	return seqs, nil
}
