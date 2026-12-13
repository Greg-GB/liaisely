// SPDX-License-Identifier: AGPL-3.0-only

// prcomments.go — the PR comment surfacing (LIA-469,
// docs/github-integration.md): new GitHub comments on a task's
// referenced PR land in the task thread as poller-authored comments.
//
// The law (on the issue-bridge model, design §1 of the doc):
//
//   - the caller is the board's poller (the ReportPollerPRFact
//     premise): no roster touch, no liveness, no claim refresh, no
//     version bump — the surfacing writes one task comment and one
//     task-commented event per new GitHub comment, both authored
//     board-poller, and nothing else
//   - the PR ref must match a kind="pr" artifact on the task (the
//     pr_facts identity law) — a mismatch is refused before any write
//   - the cursor is the position: per endpoint, the max GitHub comment
//     ID already surfaced (store pr_comment_cursors). An observation is
//     new iff its ID is above the cursor; a re-observation at or below
//     it (an edited comment re-fetched) writes nothing
//   - a re-sweep with no new comments writes NOTHING — no comment, no
//     event, no cursor row update
//   - the first observation of an endpoint (its cursor still 0) SEEDS
//     that endpoint at the max observed ID and surfaces nothing: the
//     endpoint's existing history is not the board's to replay. The
//     seed is per endpoint (0 = unseeded; GitHub comment IDs never
//     are): the poller reports the two endpoints in separate reports
//   - no mention carryover: the surfaced comment carries no "at" —
//     board mention semantics (the wake, the failing-wake mark) stay a
//     board act; an @name in the quoted GitHub text is inert
//   - a rendered comment over the board's free-text cap is head-capped
//     with the truncation marker (the gateExcerpt pattern): the cursor
//     advances past it either way — one oversized comment must not
//     stall the endpoint
package logic

import (
	"context"
	"database/sql"
	"fmt"
	"strings"

	"github.com/Greg-GB/liaisely/internal/model"
	"github.com/Greg-GB/liaisely/internal/store"
)

// prCommentCapMarker — the rendered comment's head-cap marker (the
// gateExcerpt pattern, the store's free-text cap as the bound).
const prCommentCapMarker = "…[truncated]"

// ReportPollerPRComments is the board-side comment surfacing's report
// path: the poller observed the two comment endpoints of one of a task's
// kind="pr" artifacts and carries the observations here. It returns the
// number of comments surfaced (0 = a no-op sweep). There is no face
// surface to this path, by design (the UpsertPRArtifact pattern): the
// caller is the board itself.
func (c *Core) ReportPollerPRComments(ctx context.Context, board, key, prRef string, obs []model.PRCommentObs) (int, error) {
	if !prRefRe.MatchString(prRef) {
		return 0, model.BadRequest(fmt.Sprintf(
			"pr ref must be a positive integer (e.g. \"29\"), got %q", prRef))
	}
	for _, o := range obs {
		if o.Endpoint != "issue" && o.Endpoint != "review" {
			return 0, model.BadRequest(fmt.Sprintf(
				"comment endpoint must be \"issue\" or \"review\", got %q", o.Endpoint))
		}
		if o.ID <= 0 {
			return 0, model.BadRequest("comment id must be a positive integer")
		}
	}
	if len(obs) == 0 {
		return 0, nil // nothing observed, nothing to do — no cursor write
	}
	capBytes, err := c.inputCapBytes(ctx, board)
	if err != nil {
		return 0, err
	}
	if capBytes <= 0 {
		capBytes = MaxInputLen // 0 = inherit the LIA-318 default (checkInputLen law)
	}
	var (
		surfaced int
		seqs     []int64
	)
	err = store.WriteTx(ctx, c.db, func(tx *sql.Tx) error {
		b, _, err := c.boardAndWorkflow(ctx, tx, board)
		if err != nil {
			return err
		}
		t, err := store.GetTaskByBoardKey(ctx, tx, board, key)
		if err != nil {
			return model.Internalf("load task: %v", err)
		}
		if t == nil {
			return taskNotFound(board, key)
		}
		// The identity law: the ref must match a kind="pr" artifact.
		found := false
		for _, a := range t.Artifacts {
			if a.Kind == "pr" && a.Ref == prRef {
				found = true
				break
			}
		}
		if !found {
			return model.BadRequest(fmt.Sprintf(
				"task %s carries no kind=\"pr\" artifact with ref %q", key, prRef))
		}
		cur, err := store.GetPRCommentCursor(ctx, tx, board, key, prRef)
		if err != nil {
			return model.Internalf("load cursor: %v", err)
		}
		// Per-endpoint cursors: 0 = that endpoint is unseeded (GitHub
		// comment IDs never are — a positive integer is the ID law).
		issueCur, reviewCur := int64(0), int64(0)
		if cur != nil {
			issueCur, reviewCur = cur.IssueCursor, cur.ReviewCursor
		}
		// The cursor law, per endpoint. The first observation of an
		// endpoint (its cursor still 0) SEEDS that endpoint at the max
		// observed ID and surfaces nothing: the endpoint's existing
		// history is not the board's to replay. The poller reports the
		// two endpoints in separate reports, so the seed is per
		// endpoint, not per row.
		newObs := make([]model.PRCommentObs, 0, len(obs))
		newIssueMax, newReviewMax := int64(0), int64(0)
		seeded := false
		for _, o := range obs {
			switch o.Endpoint {
			case "issue":
				if o.ID > newIssueMax {
					newIssueMax = o.ID
				}
				if issueCur == 0 {
					seeded = true // this report seeds the issue endpoint
				} else if o.ID > issueCur {
					newObs = append(newObs, o)
				}
			case "review":
				if o.ID > newReviewMax {
					newReviewMax = o.ID
				}
				if reviewCur == 0 {
					seeded = true // this report seeds the review endpoint
				} else if o.ID > reviewCur {
					newObs = append(newObs, o)
				}
			}
		}
		if len(newObs) == 0 && !seeded {
			// A re-sweep with nothing new on either endpoint writes
			// NOTHING — no comment, no event, no cursor row update.
			return nil
		}
		now := c.clock.Now()
		for _, o := range newObs {
			body := renderedPRComment(o, prRef, capBytes)
			id, err := store.AddComment(ctx, tx, t.ID, model.PollerActor, body, "", now)
			if err != nil {
				return model.Internalf("add comment: %v", err)
			}
			seq, err := c.appendEventTx(ctx, tx, b, t.ID, string(model.EventCommented),
				model.PollerActor, map[string]any{"comment_id": id}, now)
			if err != nil {
				return err
			}
			seqs = append(seqs, seq)
			surfaced++
		}
		// The upsert merges the two endpoints: an endpoint this report
		// did not carry keeps its cursor (the report is per endpoint).
		issueOut, reviewOut := issueCur, reviewCur
		if newIssueMax > issueOut {
			issueOut = newIssueMax
		}
		if newReviewMax > reviewOut {
			reviewOut = newReviewMax
		}
		if err := store.UpsertPRCommentCursorTx(ctx, tx, &store.PRCommentCursor{
			Board: board, TaskKey: key, PRRef: prRef,
			IssueCursor: issueOut, ReviewCursor: reviewOut,
			UpdatedAt: now,
		}); err != nil {
			return err
		}
		return nil
	})
	if err != nil {
		return 0, err
	}
	c.publishAfterCommit(ctx, seqs)
	return surfaced, nil
}

// renderedPRComment renders one observed GitHub comment as the
// surfacing's task comment (the doc §4 shape): the author line, the
// verbatim body as a blockquote, the Source: line (the issue-bridge
// convention). A body over the board's free-text cap is head-capped
// with the marker.
func renderedPRComment(o model.PRCommentObs, prRef string, capBytes int64) string {
	label := "issue comment"
	if o.Endpoint == "review" {
		label = "review comment"
	}
	var b strings.Builder
	fmt.Fprintf(&b, "GitHub PR comment by @%s (%s on PR #%s):\n\n", o.Author, label, prRef)
	for _, line := range strings.Split(o.Body, "\n") {
		b.WriteString("> ")
		b.WriteString(line)
		b.WriteByte('\n')
	}
	b.WriteString("\nSource: ")
	b.WriteString(o.URL)
	return capRenderedComment(b.String(), capBytes)
}

// capRenderedComment head-caps a rendered comment at the board's
// free-text cap (the store law): the head is kept (it carries the
// author and the opening of the text), the marker is appended.
// Rune-safe at the cut (the gateExcerpt pattern, minus the fixed
// bound).
func capRenderedComment(s string, capBytes int64) string {
	if int64(len(s)) <= capBytes {
		return s
	}
	b := []byte(s)
	for int64(len(b))+int64(len(prCommentCapMarker)) > capBytes {
		b = b[:len(b)-1]
	}
	return string(b) + prCommentCapMarker
}
