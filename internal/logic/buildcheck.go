// SPDX-License-Identifier: AGPL-3.0-only

// buildcheck.go — the post-merge build check (LIA-1213): the engine
// half of the tree's build-state law. The instance (2026-12-19,
// LIA-1212): PR #118 and PR #130 were each individually green and
// git-level MERGEABLE; #118 merged cleanly on top of #130's changes and
// MAIN STOPPED COMPILING — found only by luck (an agent happened to run
// cargo check while prepping an unrelated rebase). The merge gate checks
// mergeability + the file bound + authorship; it did not check that the
// merge RESULT builds. Nothing caught a clean merge that breaks the tree.
//
// The law this file serves:
//
//   - after each auto-merge, the board build-checks the merge result
//     (the check itself lives board-side, ghpoll/buildcheck.go — a local
//     checkout plus the operator's build command);
//   - a FAILED check writes the build-broken event (the audit trail) and
//     the build-broken attention mark on the merged row — the mark is
//     the owner-visible signal (the owner push channel delivers it as an
//     attention-mark wake), the event is the durable state the sweep's
//     mark class derives from;
//   - a CLEAN check writes the build-clean event and clears a standing
//     build-broken mark — the episode ends the tick the tree is green;
//   - the mark is DETECTION, never gating: the merge act is over before
//     the check runs, and no merge is ever blocked by it (the checker
//     runs after the audit, acceptance 3 of LIA-1213).
//
// Both paths are board-side like RecordAutoMerge and ReportPollerPRFact:
// the caller is a trusted in-process component (the build checker), not a
// face — no roster gate, no liveness touch. RecordBuildBroken's mark
// write is the sweep's own shape (store.SetAttention — no version bump,
// no updated_at: the mark's own write never invalidates the mark's own
// clock) plus the sweep's task-patched event, so the owner push channel
// delivers it without a new wake class.
//
// The state is event-derived (the AutoMergeFailedRecently precedent):
// LastBuildCheck reads the LATEST build event of either kind per board
// from the durable log — no new table, restart-safe, and a replay never
// diverges. The bounded tail-of-kind scans carry the same documented
// ceiling as the rate-limit scan: a board that out-paces 200 OTHER build
// events of either kind inside the scan window could miss one.
package logic

import (
	"context"
	"database/sql"
	"fmt"
	"strings"
	"time"

	"github.com/Greg-GB/liaisely/internal/model"
	"github.com/Greg-GB/liaisely/internal/store"
)

const (
	// buildDetailCap bounds the build output detail carried in the
	// event payload (the checker sends the capped tail; the cap is the
	// law here so a hand-fed record cannot bloat the log).
	buildDetailCap = 2000
	// markDetailCap bounds the detail inside the attention mark text
	// (the mark rides the owner push envelope — compact by law, the
	// messageSnippet 200-char precedent): the tail of the detail, the
	// diagnostic end of a build log.
	markDetailCap = 160
	// buildEventTail is the per-kind scan bound of LastBuildCheck (the
	// AutoMergeFailedRecently precedent).
	buildEventTail = 200
)

// BuildState is a board's latest build check: the result the sweep's
// build-broken mark class derives from (and the answer to "is the tree
// red?"). Broken reports the latest check of either kind FAILED; the
// Task/PR/Commit/Detail name the merge it checked. At is the event's
// wall time.
type BuildState struct {
	Task   string
	PR     string
	Commit string
	Broken bool
	Detail string
	At     time.Time
}

// buildBrokenMark builds the attention mark text — the ONE construction
// both writers share (the direct write at record time and the sweep's
// per-tick recomputation): byte-identical, so "marked exactly once"
// holds and the mark never churns while the episode stands.
func buildBrokenMark(commit, detail string) string {
	d := detail
	if r := []rune(d); len(r) > markDetailCap {
		d = "…" + string(r[len(r)-markDetailCap:])
	}
	return fmt.Sprintf("%s: %s: %s", MarkBuildBroken, commit, d)
}

// RecordBuildBroken records a post-merge build check's FAILURE
// (LIA-1213): the build-broken event (the audit trail, actor the
// poller — the board's own observation, like RecordAutoMergeFailed) and
// the build-broken attention mark on the merged row (the sweep's mark
// shape: store.SetAttention + the task-patched event, so the owner push
// channel delivers the mark as an attention-mark wake). The row is never
// MOVED: the check is detection, not gating — the merge already landed
// and the row keeps its status.
//
// The mark's text is the build-broken mark builder's (the sweep
// recomputes the same text from this event every tick — marked exactly
// once). A row that is already terminal still gets the event; its mark
// clears on the sweep's next tick (terminal rows carry no mark) — the
// owner push delivery at write time is the signal in that shape.
func (c *Core) RecordBuildBroken(ctx context.Context, board, key string, rec model.BuildBrokenRecord) error {
	if rec.PR == "" {
		return model.BadRequest("build-broken record: pr ref required")
	}
	if rec.MergeCommit == "" {
		return model.BadRequest("build-broken record: merge commit required (the sha the check built)")
	}
	detail := capBuildDetail(rec.Detail)
	mark := buildBrokenMark(rec.MergeCommit, detail)
	var seqs []int64
	err := store.WriteTx(ctx, c.db, func(tx *sql.Tx) error {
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
		// The artifact join (the PR-fact identity law, mirrored — the
		// RecordAutoMerge precedent): the record's ref must match a
		// kind="pr" artifact on the transaction-fresh row.
		if !hasPRArtifact(t, rec.PR) {
			return model.BadRequest(fmt.Sprintf(
				"pr %s is not a kind=\"pr\" artifact on task %s — the artifact field is the PR's identity (set it with task patch)", rec.PR, key))
		}
		now := c.clock.Now()
		// The audit event: the observation of the failed check.
		seq, err := c.appendEventTx(ctx, tx, b, t.ID, string(model.EventBuildBroken), model.PollerActor,
			map[string]any{
				"pr":           rec.PR,
				"merge_commit": rec.MergeCommit,
				"detail":       detail,
			}, now)
		if err != nil {
			return err
		}
		seqs = append(seqs, seq)
		// The mark: the sweep's own write shape (SetAttention — no
		// version bump, no updated_at — plus the task-patched event the
		// owner push channel delivers on).
		if err := store.SetAttention(ctx, tx, t.ID, &mark, ptrStr(now.Format(time.RFC3339Nano))); err != nil {
			return model.Internalf("build-broken mark %s: %v", key, err)
		}
		seq, err = c.appendEventTx(ctx, tx, b, t.ID, string(model.EventTaskPatched), boardActor,
			map[string]any{"fields": map[string]any{"attention_reason": mark}}, now)
		if err != nil {
			return err
		}
		seqs = append(seqs, seq)
		return nil
	})
	if err != nil {
		return err
	}
	c.publishAfterCommit(ctx, seqs)
	return nil
}

// RecordBuildClean records a post-merge build check's SUCCESS
// (LIA-1213): the build-clean event (the audit trail — the tree was
// verified green at the merge commit) and the clearing of a standing
// build-broken mark on the row (no-churn: an unmarked row writes no
// mark and no clearing event — only the episode's end writes). The
// sweep's mark class would clear the mark on its next tick anyway; the
// direct clear ends the episode the instant the tree is green again.
func (c *Core) RecordBuildClean(ctx context.Context, board, key string, rec model.BuildCleanRecord) error {
	if rec.PR == "" {
		return model.BadRequest("build-clean record: pr ref required")
	}
	if rec.MergeCommit == "" {
		return model.BadRequest("build-clean record: merge commit required (the sha the check built)")
	}
	var seqs []int64
	err := store.WriteTx(ctx, c.db, func(tx *sql.Tx) error {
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
		// The artifact join (the PR-fact identity law, mirrored).
		if !hasPRArtifact(t, rec.PR) {
			return model.BadRequest(fmt.Sprintf(
				"pr %s is not a kind=\"pr\" artifact on task %s — the artifact field is the PR's identity (set it with task patch)", rec.PR, key))
		}
		now := c.clock.Now()
		seq, err := c.appendEventTx(ctx, tx, b, t.ID, string(model.EventBuildClean), model.PollerActor,
			map[string]any{
				"pr":           rec.PR,
				"merge_commit": rec.MergeCommit,
			}, now)
		if err != nil {
			return err
		}
		seqs = append(seqs, seq)
		// The standing episode's end: clear the build-broken mark, but
		// only when one stands (no-churn — a clean check on an unmarked
		// row writes the event and nothing else).
		if t.AttentionReason != nil && strings.HasPrefix(*t.AttentionReason, MarkBuildBroken) {
			var nilReason, nilSince *string
			if err := store.SetAttention(ctx, tx, t.ID, nilReason, nilSince); err != nil {
				return model.Internalf("build-clean clear %s: %v", key, err)
			}
			seq, err = c.appendEventTx(ctx, tx, b, t.ID, string(model.EventTaskPatched), boardActor,
				map[string]any{"fields": map[string]any{"attention_reason": nil}}, now)
			if err != nil {
				return err
			}
			seqs = append(seqs, seq)
		}
		return nil
	})
	if err != nil {
		return err
	}
	c.publishAfterCommit(ctx, seqs)
	return nil
}

// LastBuildCheck returns the board's latest build check (the LATEST
// build event of either kind, by seq): nil when the board has no build
// check yet (the mark class is off — acceptance 2: a clean board carries
// no mark). The scan is bounded per kind (buildEventTail) — the
// AutoMergeFailedRecently precedent, same documented ceiling.
func (c *Core) LastBuildCheck(ctx context.Context, q store.Queryer, board string) (*BuildState, error) {
	var latest *store.Event
	var latestKind string
	for _, kind := range []model.EventKind{model.EventBuildBroken, model.EventBuildClean} {
		evs, err := store.ListEventsFiltered(ctx, q, model.EventFilter{
			Board: board,
			Kind:  string(kind),
			Tail:  buildEventTail,
		})
		if err != nil {
			return nil, model.Internalf("scan %s events: %v", kind, err)
		}
		for _, ev := range evs {
			if latest == nil || ev.Seq > latest.Seq {
				latest = ev
				latestKind = string(kind)
			}
		}
	}
	if latest == nil {
		return nil, nil
	}
	d, err := latest.Data()
	if err != nil {
		return nil, model.Internalf("decode build event: %v", err)
	}
	m, _ := d.(map[string]any)
	str := func(k string) string {
		s, _ := m[k].(string)
		return s
	}
	st := &BuildState{
		PR:     str("pr"),
		Commit: str("merge_commit"),
		Detail: str("detail"),
		At:     latest.At,
	}
	if latest.TaskKey != nil {
		st.Task = *latest.TaskKey
	}
	st.Broken = latestKind == string(model.EventBuildBroken)
	return st, nil
}

// capBuildDetail bounds a build output detail at buildDetailCap, keeping
// the TAIL (the diagnostic end of a build log: the error summary lands
// last).
func capBuildDetail(s string) string {
	r := []rune(s)
	if len(r) <= buildDetailCap {
		return s
	}
	return string(r[len(r)-buildDetailCap:])
}

func ptrStr(s string) *string { return &s }
