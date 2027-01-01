// SPDX-License-Identifier: AGPL-3.0-only

// attention.go — the attention sweep tick (M11, LIA-120,
// docs/llm-surfaces.md §4b): the reaper-sibling that turns a silent
// wait into a board-visible mark.
//
// The reaper returns EXPIRED CLAIMS to the ready pool on schedule — but a
// row can sit without ever expiring: blocked on a human action, in review
// past anyone's notice, active-but-silent (a long claim window, a
// heartbeating agent that stopped working), simply not closed after its
// PRs all merged, or past its own due date while still in play. The sweep
// marks exactly those rows — a needs-attention
// mark on the row itself (engine-written, never agent-set), so every read
// surface (task JSON, board stats, the board page, /metrics) carries the
// signal. NO AUTO-MOVES: the mark is the data-driven halt signal a human
// or agent acts on; it never changes a row's status.
//
// Server mode only (the api layer drives it on the reaper's tick): local
// mode has no clock-driven tick, and marks are a serve concern.
//
// Mark classes (highest priority first; a row carries at most one mark):
//
//	build-broken non-terminal row that is the task of the board's latest
//	               FAILED build check (LIA-1213): the merge it carried
//	               left main unbuildable — the mark names the merge commit
//	               and the build output's tail. The tree's red state
//	               outranks every row-state class; the mark stands while
//	               the latest check of either kind is broken and clears
//	               the tick a clean check lands (or the row ends).
//	merged-pr      non-terminal row, every kind="pr" artifact has a merged
//	               fact (the merged-PR-not-closed drift, the LIA-14/LIA-108/
//	               LIA-118 class)
//	terminal-prs   non-terminal row, every kind="pr" artifact has a
//	               terminal fact (merged or closed) but not all are merged
//	               (the closed-unmerged twin of the merged-pr class, M12
//	               LIA-206: the merged ones already landed, the closed
//	               ones will never merge)
//	pr-stalled     active-role row (a merge wait) whose PR observation is
//	               unhealthy — the observation-stall class (M13, LIA-516):
//	               per ref, no fact row ("unobserved" — the poller never
//	               saw it), a fact carrying an error class ("observing as
//	               <class>" — the last read failed: the rate-limit case),
//	               or a fact whose last observation is past the fixed
//	               window ("no observation since <ts>" — the poller is
//	               down). The window is one engine constant
//	               (PRStalledWindow — one rate-limit backoff), not
//	               per-board workflow data
//	premise-pr     non-terminal row whose title or description names a PR
//	               ref the board holds a TERMINAL fact for (merged or
//	               closed — observed on ANY row, the poller matches
//	               artifacts board-wide) that the row itself never
//	               recorded as a kind-"pr" artifact (the fossil
//	               class: the premise the text names is gone — record the
//	               artifact or disposition the premise). Refs the row's
//	               own artifacts cover belong to the merged-pr/
//	               terminal-prs family (the classes checked above) and
//	               are skipped; a ref with no terminal observation marks
//	               nothing (undeterminable)
//	reviewer-dead  review row whose reviewer is not alive ON THIS BOARD
//	              (per-board liveness: last_touch past LivenessWindow, or no
//	              touch at all — the WhoBoard law, docs/architecture.md;
//	              the LIA-145 class)
//	reviewer-stale OPT-IN (board field, days): review row with a reviewer
//	              and no row activity past the window (M13, LIA-340): the
//	              parked-review stall — the reviewer is here but has not
//	              acted. Any row activity (a comment counts) clears it; the
//	              mark carries the last-activity timestamp and the window
//	overdue        active-role row past its due date (LIA-248): the
//	              task-owned schedule violation — marked one minute past
//	              due even with recent events, and recency never resolves
//	              it (checked after the PR classes and before the stale
//	              classes)
//	due-overdue    OPT-IN (board bool, M13, LIA-350): any NON-END-ROLE
//	              row past its due date — the general case of the
//	              active-role overdue class, for the rows the schedule
//	              family otherwise never marks (the ready role has no
//	              stale class at all; a review or blocked row past due
//	              is invisible). Checked right after overdue (an active
//	              row past due keeps the more specific active-role mark)
//	              and before the reviewer/stale families: a past-due
//	              schedule outranks a silence diagnosis. The mark is
//	              absolute (the due instant) — "marked exactly once" —
//	              and clears the tick the due is moved past now or the
//	              row ends
//	review-stale   review row whose row state has not changed past the
//	              threshold (the same updated_at clock the review-age
//	              gauge uses)
//	review-escalated R3: a review row past TWICE the review-stale
//	              threshold — the engine has acted (the agent class
//	              re-picked or re-pinged; the human class escalates to
//	              the owner's queue: the mark is the one-click signal).
//	              An agent-class re-pick resets the row state clock,
//	              so the mark renders only for the re-ping / no-candidate
//	              shapes and the human class
//	container-ready blocked container row whose children all went terminal — the re-entry signal
//	blocked-stale blocked row with no row-scoped events past the threshold
//	active-stale  active-role row with no row-scoped events past the
//	              threshold (the silent held row)
//	review-unclaimed a [review] row unclaimed in ready with no row-
//	              scoped events past the threshold (LIA-594): the
//	              AGENTS.md review-row-stall convention's engine twin —
//	              the author is engine-refused on its own review row,
//	              a parked claimer never picks it up, and the row waits
//	              with no event, no mark, and no attention reason. The
//	              mark makes the stall board-visible (the stats/attention
//	              read + the board page feed the owner's queue). Checked
//	              after the blocked/active-stale family and before
//	              cost-bound
//	not-reached  a non-end row whose latest delivery outcome is a
//	              not-reached event that is also the row's LATEST event
//	              (docs/dispatcher-engagement.md §2/§4, LIA-755): the wake
//	              the board routed for this row (a named target, or the
//	              fallback's pick) never landed on a held channel — the
//	              fallback chain's owner-queue rung, board-visible within
//	              one sweep (a dead watcher is visible, §9's honest limit
//	              made visible). The condition is the latest outcome AND
//	              the latest event: a delivered ack, a re-pick, a comment,
//	              or a move supersedes it (the mark clears the tick), and
//	              the row ending clears it. Checked after review-unclaimed
//	              and before cost-bound
//	(z) RETIRED (LIA-713): mention-unresolved — a comment's mention
//	              that resolved to no agent (and no account) in the
//	              board's scope (the failing wake, M13, LIA-348). The
//	              mark lit while any name stayed unresolvable — forever
//	              for a departed agent (the LIA-676 instance) and in
//	              error for a name never seen on the board (a decorative
//	              @ in prose — the LIA-697 instance). An unresolved name
//	              is unresolvable history, not a pending decision, so the
//	              class no longer computes: the durable mention-
//	              unresolved event is the audit trail, and a row carrying
//	              a legacy mark has it cleared by the next tick
//
// Each mark string is deterministic (absolute timestamps, no relative
// ages): while a condition persists the computed mark is byte-identical
// tick after tick, so the sweep writes exactly once per condition
// instance ("marked exactly once") and clears the mark the tick the
// condition resolves.

package logic

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/Greg-GB/liaisely/internal/model"
	"github.com/Greg-GB/liaisely/internal/store"
)

// Engine-default attention thresholds (minutes); a per-board workflow
// attention field overrides any of them (zero = this default).
const (
	DefaultActiveStaleMin  = 240 // 4h: a silently held row surfaces well inside a long claim window
	DefaultBlockedStaleMin = 720 // 12h: a blocked [ops] row is a human wait; surface it after a day-ish
	DefaultReviewStaleMin  = 720 // 12h: a review row older than this is likely unreviewed
	// 2h: the AGENTS.md review-row-stall convention — a cross-review row
	// unclaimed in ready this long with no available claimer is a stall.
	DefaultReviewUnclaimedMin = 120
)

// Mark class tags — the first token of a mark's reason string.
// PRStalledWindow is the observation window of the pr-stalled class
// (M13, LIA-516): how long an active merge-wait row's PR fact may go
// unrefreshed before the sweep marks it. A fixed engine constant, not
// per-board workflow data: the attention config's schema is the wire
// contract, and the class needs no knob — the window is one rate-limit
// backoff, the longest legitimate gap between a running poller's
// observations (a healthy poller refreshes on the 60 s sweep, at 5 m
// when the core quota is stretched, and even a backing-off poller
// refreshes its error observation on the 15 m backoff).
const PRStalledWindow = 15 * time.Minute

const (
	MarkBuildBroken     = "build-broken"
	MarkMergedPR        = "merged-pr"
	MarkTerminalPRs     = "terminal-prs"
	MarkPRStalled       = "pr-stalled"
	MarkPremisePR       = "premise-pr"
	MarkOverdue         = "overdue"
	MarkDueOverdue      = "due-overdue"
	MarkReviewerDead    = "reviewer-dead"
	MarkReviewerStale   = "reviewer-stale"
	MarkReviewStale     = "review-stale"
	MarkReviewEscalated = "review-escalated"
	MarkBlockedStale    = "blocked-stale"
	MarkContainerReady  = "container-ready"
	MarkActiveStale     = "active-stale"
	MarkReviewUnclaimed = "review-unclaimed"
	MarkNotReached      = "not-reached"
	MarkUnackedWake     = "wake-unacked"
)

// AttentionInterval is the sweep's tick period: it rides the reaper's
// cadence (plan §19: 60 s), run as a sibling loop in serve.
const AttentionInterval = ReapInterval

// thresholds resolves a board's attention thresholds against the engine
// defaults (zero = default, the claim.max_held pattern) — with two
// exceptions: the reviewer-stale window is OPT-IN (zero = off, M13
// LIA-340), so its zero value is not a default, and the due-overdue
// mark is an opt-in BOOL (absent/false = off, M13 LIA-350). The cost
// bound (LIA-445) is the third opt-in: 0/absent = OFF.
func thresholds(a model.AttentionConf) (active, blocked, review, reviewerStale time.Duration, dueOverdue bool, costBound float64, reviewUnclaimed time.Duration) {
	active = time.Duration(DefaultActiveStaleMin) * time.Minute
	blocked = time.Duration(DefaultBlockedStaleMin) * time.Minute
	review = time.Duration(DefaultReviewStaleMin) * time.Minute
	reviewerStale = 0 // off until the board opts in
	dueOverdue = a.DueOverdue
	costBound = a.CostBound
	reviewUnclaimed = time.Duration(DefaultReviewUnclaimedMin) * time.Minute
	if a.ActiveStaleMin > 0 {
		active = time.Duration(a.ActiveStaleMin) * time.Minute
	}
	if a.BlockedStaleMin > 0 {
		blocked = time.Duration(a.BlockedStaleMin) * time.Minute
	}
	if a.ReviewStaleMin > 0 {
		review = time.Duration(a.ReviewStaleMin) * time.Minute
	}
	if a.ReviewerStaleDays > 0 {
		reviewerStale = time.Duration(a.ReviewerStaleDays) * 24 * time.Hour
	}
	if a.ReviewUnclaimedMin > 0 {
		reviewUnclaimed = time.Duration(a.ReviewUnclaimedMin) * time.Minute
	}
	return
}

// AttentionAll sweeps every board for rows in a silent wait and writes the
// mark when the row's computed mark differs from its stored one. Returns
// the total number of mark changes (sets + clears). It is safe to call on
// a tight cadence: a board with nothing to do costs one task-list read and
// per-candidate event reads, and no write.
func (c *Core) AttentionAll(ctx context.Context) (int, error) {
	boards, err := store.ListBoards(ctx, c.db)
	if err != nil {
		return 0, model.Internalf("list boards: %v", err)
	}
	changed := 0
	for _, b := range boards {
		n, err := c.attentionBoard(ctx, b.Key)
		if err != nil {
			// Board context on the error (G5, LIA-263): the job's log
			// line carries the error, so every per-board failure names
			// its board.
			return changed, model.Internalf("board %s: %v", b.Key, err)
		}
		changed += n
	}
	return changed, nil
}

// attentionBoard runs the sweep over one board inside a single write
// transaction (the reaper's shape) and publishes the mark events after
// commit.
func (c *Core) attentionBoard(ctx context.Context, boardKey string) (int, error) {
	var (
		n    int
		seqs []int64
	)
	err := store.WriteTx(ctx, c.db, func(tx *sql.Tx) error {
		b, wf, err := c.boardAndWorkflow(ctx, tx, boardKey)
		if err != nil {
			return err
		}
		now := c.clock.Now()
		tasks, err := store.AllTasks(ctx, tx, b.Key)
		if err != nil {
			return model.Internalf("attention: list tasks: %v", err)
		}
		// The review-stale threshold (the R3 2x escalation's base):
		// resolved once per board, the reflexes and the mark share it.
		_, _, reviewThresh, _, _, _, _ := thresholds(wf.Attention)
		// The board's cost total (LIA-445): the sum of the rows'
		// REPORTED costs (unreported rows contribute nothing) — one
		// pass over the list the loop already owns; 0 while the board
		// has no reports (the class is OFF until the bound is set).
		var costTotal float64
		for _, r := range tasks {
			if r.Cost != nil {
				costTotal += *r.Cost
			}
		}
		// The board's latest build check (LIA-1213): the build-broken
		// mark class derives from it — read ONCE per board per tick (the
		// costTotal shape), nil while the board has no build check (the
		// class is OFF until the checker runs).
		build, err := c.LastBuildCheck(ctx, tx, b.Key)
		if err != nil {
			return err
		}
		for _, t := range tasks {
			have := ""
			if t.AttentionReason != nil {
				have = *t.AttentionReason
			}
			// R3: the review reflexes act before the mark is computed — a
			// re-pick resets the row state clock, so the mark sees the
			// post-action state (a re-picked row clears its dead/stale
			// marks in-tick; the episode is the events, not the mark). The
			// reflexes refuse every non-review row (a terminal row is
			// never touched).
			if rseqs, err := c.sweepReviewReflexes(ctx, tx, b, wf, t, now, reviewThresh, have); err != nil {
				return err
			} else {
				seqs = append(seqs, rseqs...)
			}
			want := c.desiredMark(ctx, tx, b, wf, t, now, costTotal, build)
			if want == have {
				continue // marked exactly once: no rewrite while the mark stands
			}
			// The dead-reviewer wake: the reviewer-dead mark is a
			// diagnosis with no action behind it — the review exits are
			// reviewer-only and a dead reviewer cannot act, so the row
			// cannot close as named. The one non-operator who can re-name
			// the reviewer is the ASSIGNEE (the reviewer patch is
			// assignee-gated), so the first write of a mark episode
			// carries ONE board-actor comment mentioning the assignee with
			// the fix named — the wake, not the decision: the assignee
			// chooses who reviews. Episode, not rewrite: a mark that
			// changes text while standing (facts drift) is not a new
			// episode — the comment posts on the transition INTO the
			// class only, and the clear is silent. A row without an
			// assignee (unreachable: review enters from the active role)
			// carries no comment — the mark alone feeds the owner's queue.
			if strings.HasPrefix(want, MarkReviewerDead) &&
				!strings.HasPrefix(have, MarkReviewerDead) && t.Assignee != "" {
				body := want + " — the review exits are reviewer-only, so this " +
					"row cannot close as named. Re-name a live reviewer (task " +
					"patch " + t.Key + " --reviewer <agent>; must differ from " +
					"the assignee) or, for a decision row, leave it for the " +
					"owner."
				id, err := store.AddComment(ctx, tx, t.ID, boardActor, body, t.Assignee, now)
				if err != nil {
					return model.Internalf("attention: dead-reviewer wake %s: add comment: %v", t.Key, err)
				}
				seq, err := c.appendEventTx(ctx, tx, b, t.ID, string(model.EventCommented),
					boardActor, map[string]any{"comment_id": id}, now)
				if err != nil {
					return err
				}
				seqs = append(seqs, seq)
				seq, err = c.appendEventTx(ctx, tx, b, t.ID, string(model.EventMentioned),
					boardActor, map[string]any{"at": t.Assignee, "comment_id": id}, now)
				if err != nil {
					return err
				}
				seqs = append(seqs, seq)
				if c.obs != nil {
					c.obs.OnMention(t.Assignee)
				}
			}
			var reason, since *string
			if want != "" {
				r := want
				s := now.Format(time.RFC3339Nano)
				reason, since = &r, &s
			}
			if err := store.SetAttention(ctx, tx, t.ID, reason, since); err != nil {
				return model.Internalf("attention: set %s: %v", t.Key, err)
			}
			var fieldVal any = nil // nil (JSON null) clears the mark on replay
			if want != "" {
				fieldVal = want
			}
			seq, err := c.appendEventTx(ctx, tx, b, t.ID, string(model.EventTaskPatched),
				boardActor, map[string]any{"fields": map[string]any{"attention_reason": fieldVal}}, now)
			if err != nil {
				return err
			}
			seqs = append(seqs, seq)
			n++
		}
		return nil
	})
	if err != nil {
		return 0, err
	}
	c.publishAfterCommit(ctx, seqs)
	return n, nil
}

// desiredMark computes the row's mark for this tick ("" = no mark). The
// classes are checked highest-priority first; the first hit wins.
// costTotal is the board's cost total (LIA-445) — 0 while the board has
// no reports. build is the board's latest build check (LIA-1213) — nil
// while the board has none (the build-broken class is OFF).
func (c *Core) desiredMark(ctx context.Context, tx *sql.Tx, b *store.BoardRow,
	wf *model.Workflow, t *store.TaskRow, now time.Time, costTotal float64, build *BuildState) string {
	st, ok := wf.Status(t.Status)
	if !ok {
		return ""
	}
	active, blocked, review, reviewerStale, dueOverdue, costBound, reviewUnclaimed := thresholds(wf.Attention)
	unackedWake := time.Duration(DefaultUnackedWakeMin) * time.Minute
	if wf.Attention.UnackedWakeMin > 0 {
		unackedWake = time.Duration(wf.Attention.UnackedWakeMin) * time.Minute
	}

	// The PR-fact suffix is shared by the stale classes; it is computed
	// once here (only rows carrying kind="pr" artifacts pay the query).
	facts, hasPrArtifacts := c.prFactSuffix(ctx, tx, b.Key, t)

	// (0) build-broken: the row is the task of the board's latest FAILED
	// build check and is not terminal (LIA-1213) — the merge it carried
	// left main unbuildable. The tree's red state outranks every
	// row-state class (the owner cannot close out a row whose merge
	// broke the tree — the tree comes first). The mark text is the
	// shared builder's (byte-identical to the direct write at record
	// time — marked exactly once); it stands while the latest check of
	// either kind is broken and clears the tick a clean check lands (the
	// class falls through) or the row ends (the terminal law).
	if build != nil && build.Broken && build.Task == t.Key && st.Role != model.RoleEnd {
		return buildBrokenMark(build.Commit, build.Detail)
	}
	// (d) merged-pr: non-terminal row, every referenced PR merged.
	if st.Role != model.RoleEnd && hasPrArtifacts {
		if m := c.mergedPRMark(ctx, tx, b.Key, t, st.Key); m != "" {
			return m
		}
	}
	// (d') terminal-prs: non-terminal row, every referenced PR has a
	// terminal fact (merged or closed) but not all are merged (the
	// all-merged case is the merged-pr class): the merged ones already
	// landed, the closed ones will never merge (M12, LIA-206).
	if st.Role != model.RoleEnd && hasPrArtifacts {
		if m := c.terminalPRsMark(ctx, tx, b.Key, t, st.Key); m != "" {
			return m
		}
	}
	// (d''') pr-stalled: an active-role row (a merge wait) whose PR
	// observation is unhealthy — the observation-stall class (M13,
	// LIA-516): the wait sits on a merge the board cannot see. Checked
	// after the terminal-PR classes (a PR the board HAS seen tells the
	// row's story better) and before the schedule classes (an invisible
	// wait outranks a schedule violation: the owner cannot act on a PR
	// the board has not seen).
	if st.Role == model.RoleActive && hasPrArtifacts {
		if m := c.prStalledMark(ctx, tx, b.Key, t, st.Key, now); m != "" {
			return m
		}
	}
	// (d'''') premise-pr (the fossil class): a non-terminal
	// row whose title or description names a PR ref the board holds a
	// terminal fact for (merged or closed — observed on ANY row) but
	// never recorded as its own kind-"pr" artifact. The premise the
	// text names is gone: the review rows that outlived their gates
	// because the PR reference was never recorded as the artifact the
	// poller matches on. MARK-ONLY: the sweep never moves the row —
	// recording the artifact or dispositioning the premise stays the
	// agent's/owner's act. Refs the row's own artifacts cover belong
	// to the merged-pr/terminal-prs family (checked above) and are
	// skipped; a ref with no terminal observation marks nothing (the
	// undeterminable law).
	if st.Role != model.RoleEnd {
		if m := c.premisePRMark(ctx, tx, b.Key, t, st.Key); m != "" {
			return m
		}
	}
	// (d'') overdue: an active-role row past its due date (LIA-248):
	// the task's own schedule violation. The threshold is task-owned (the
	// due field), not board-wide: a row one minute past due is marked
	// even with recent events, and recency never resolves it — the
	// schedule stands until the row leaves the active role or its due is
	// moved past now. Checked after the PR classes (a merged PR is done
	// work regardless of the schedule) and before the stale classes (an
	// overdue row is a schedule violation even when it is active and
	// chatty). Byte-identical tick after tick ("marked exactly once").
	if st.Role == model.RoleActive && t.Due != nil && now.After(*t.Due) {
		return withFacts(fmt.Sprintf("%s: due %s, row still in %s",
			MarkOverdue, t.Due.UTC().Format(time.RFC3339), t.Status), facts)
	}
	// (d''') due-overdue: OPT-IN (board bool attention.due_overdue,
	// M13 LIA-350): any NON-END-ROLE row past its due date — the
	// general case of the active-role overdue class, for the rows the
	// schedule family otherwise never marks: the ready role has no
	// stale class at all, and a review or blocked row past due is
	// otherwise invisible to every class. Checked right after overdue
	// (an active row past due keeps the more specific active-role mark)
	// and before the reviewer/stale families: a past-due schedule
	// outranks a silence diagnosis. The mark is absolute (the due
	// instant), so it is byte-identical tick after tick — "marked
	// exactly once" — and clears the tick the due is moved past now
	// (the due is patchable today, LIA-248) or the row ends.
	if st.Role != model.RoleEnd && dueOverdue && t.Due != nil && now.After(*t.Due) {
		return withFacts(fmt.Sprintf("%s: due %s, row still in %s",
			MarkDueOverdue, t.Due.UTC().Format(time.RFC3339), t.Status), facts)
	}
	// (c') reviewer-dead: a review row whose reviewer is not alive on
	// THIS board — per-board liveness (the WhoBoard law): a reviewer
	// alive on another board that has not touched this board within the
	// window cannot review this row, and the row stalls invisibly
	// (the LIA-145 class).
	if st.Role == model.RoleReview && t.Reviewer != "" {
		if m := c.reviewerDeadMark(ctx, tx, b.Key, t.Reviewer, now); m != "" {
			return withFacts(m, facts)
		}
	}
	// (c'') reviewer-stale: the opt-in day-scale window (board field
	// attention.reviewer_stale_days, M13 LIA-340): a review row with a
	// reviewer that has had NO ROW ACTIVITY past the window — the
	// parked-review stall (a reviewer who is here but has not acted).
	// The clock is the row-events clock (a comment counts as activity —
	// the stale-family law; the sweep's own mark events are excluded),
	// not the row-state clock: a discussed row is not silent, and a
	// touch within the window clears the mark the next tick. Checked
	// after reviewer-dead (a dead reviewer is the named cause) and
	// before review-stale: the opt-in day-scale window outranks the
	// 12h row-state default, or the day-scale class could never show.
	if st.Role == model.RoleReview && t.Reviewer != "" && reviewerStale > 0 {
		if m := c.reviewerStaleMark(ctx, tx, t, reviewerStale, now); m != "" {
			return withFacts(m, facts)
		}
	}
	// (c) review-stale and its 2x escalation (R3): the row state clock
	// (the review-age gauge's). Past the threshold the mark stands as
	// today; past TWICE the threshold the row carries the
	// review-escalated mark — the record of the reflex's action (the
	// sweep runs the reflexes before this computation: an agent-class
	// re-pick resets the row state clock and clears the condition
	// in-tick, so the escalated mark renders only for the re-ping and
	// no-candidate shapes, and for the human class, whose escalation is
	// the mark + the owner's queue, not a mutation). The none class
	// never escalates (no review is required: the row's stall is not a
	// review stall) and keeps the plain review-stale mark.
	if st.Role == model.RoleReview {
		if now.Sub(t.UpdatedAt) > 2*review && taskDecisionClass(t) != model.ReviewClassNone {
			if m := c.reviewEscalatedMark(ctx, tx, b, wf, t, now, review, facts); m != "" {
				return m
			}
		}
		if now.Sub(t.UpdatedAt) > review {
			return withFacts(fmt.Sprintf("%s: row state unchanged since %s (%s)",
				MarkReviewStale, t.UpdatedAt.UTC().Format(time.RFC3339), staleSpan(review)), facts)
		}
	}
	// (b') container-ready (M13, LIA-524): a blocked container row whose
	// children ALL went terminal — the re-entry signal, the other half of
	// the LIA-342 block-with-reason convention: the park names the
	// re-entry condition, and this mark says the condition has come. The
	// mark is the signal — re-entry stays the agent's/owner's act (no
	// auto-move). Computed each tick: it clears the tick the row leaves
	// blocked. Checked before blocked-stale: a row that can re-enter is
	// not a stale wait.
	if st.Role == model.RoleBlocked {
		if m := c.containerReadyMark(ctx, tx, b.Key, t, wf, facts); m != "" {
			return m
		}
	}
	// (b) blocked-stale and (a) active-stale: silence = no row-scoped
	// event (a comment counts as activity — a discussed row is not silent).
	if st.Role == model.RoleBlocked || st.Role == model.RoleActive {
		since, err := store.LastEventAtForTask(ctx, tx, t.ID)
		if err != nil {
			return "" // undeterminable: never mark on an error
		}
		if since == nil {
			s := t.CreatedAt
			since = &s // event log compacted away: the row is at least as old as itself
		}
		if st.Role == model.RoleBlocked && now.Sub(*since) > blocked {
			return withFacts(fmt.Sprintf("%s: no row events since %s (%s)",
				MarkBlockedStale, since.UTC().Format(time.RFC3339), staleSpan(blocked)), facts)
		}
		if st.Role == model.RoleActive && now.Sub(*since) > active {
			return withFacts(fmt.Sprintf("%s: no row events since %s (%s)",
				MarkActiveStale, since.UTC().Format(time.RFC3339), staleSpan(active)), facts)
		}
	}
	// (b'') review-unclaimed (LIA-594): a [review] row unclaimed in
	// ready with no row-scoped events past the threshold — the
	// AGENTS.md review-row-stall convention's engine twin. The stall is
	// structural: the author is engine-refused on its own review row
	// (the creator-based self-review refusal), a parked agent does not
	// claim ready rows, and with no available non-author claimer the
	// row waits with no event, no mark, and no attention reason. The
	// mark is the board-visible stall signal — the stats/attention read
	// and the board page feed the owner's queue. MARK-ONLY: the sweep
	// never moves the row (autonomy §4b); claiming or disposing stays
	// the agent's/owner's act. The clock is the row-events clock (the
	// stale-family law): any row activity (a comment counts) restarts
	// the wait, and the mark clears the tick the row is claimed or
	// leaves ready.
	if st.Role == model.RoleReady && t.Assignee == "" && hasLabel(t, "review") {
		if m := c.reviewUnclaimedMark(ctx, tx, t, reviewUnclaimed, now); m != "" {
			return withFacts(m, facts)
		}
	}
	// (b''') not-reached (docs/dispatcher-engagement.md §2/§4, LIA-755):
	// the row's latest delivery outcome is a not-reached event that is
	// ALSO the row's latest event — the wake the board routed for this
	// row never landed on a held channel, and nothing has since moved
	// the row on. The fallback chain's owner-queue rung: a dead watcher
	// is board-visible within one sweep. The condition is the latest
	// outcome AND the latest event — a delivered ack, a re-pick, a
	// comment, or a move supersedes it (the mark clears the tick), and
	// an end role clears it (the sweep contract: a terminal row is never
	// marked). MARK-ONLY, like every mark: the sweep never moves the
	// row; re-arming (the watcher re-holding its channel) and disposal
	// stay the agents'/owner's acts.
	if st.Role != model.RoleEnd {
		if m := c.notReachedMark(ctx, tx, t); m != "" {
			return withFacts(m, facts)
		}
	}
	// (y) unacked-wake: the row's latest mention was DELIVERED to a live
	// registered target that has neither acknowledged nor read it past the
	// window — the sender-blind class. Checked after not-reached (a failed
	// delivery is the not-reached mark's story, not an unanswered one), so
	// the two never double-report: a delivered wake with no ack and no read
	// from the target marks, a later ack or a read clears it, and the
	// terminal law + the registered-agent law + the liveness law stand.
	// MARK-ONLY.
	if st.Role != model.RoleEnd {
		if m := c.unackedWakeMark(ctx, tx, t, now, unackedWake); m != "" {
			return withFacts(m, facts)
		}
	}
	// (z) the failing-wake class (mention-unresolved, M13, LIA-348) is
	// RETIRED here (LIA-713): it sat at the bottom of the priority list
	// and lit while a name stayed unresolvable — forever for a departed
	// agent (the LIA-676 instance), in error for a name never seen on
	// the board (the LIA-697 decorative-@ instance). An unresolved name
	// is unresolvable history, not a pending decision, so no class
	// computes from it any more: the durable mention-unresolved event is
	// the audit trail, and a row carrying a legacy mark is cleared by
	// the sweep (want "" no longer matches the stored mark).
	// (aa) cost-bound (LIA-445): OPT-IN (board attention.cost_bound,
	// 0/absent = OFF — the class never runs, byte-for-byte). Two
	// strings: the row's own REPORTED cost past the bound (the row
	// string), else the board total (the sum of the rows' reported
	// costs) past the bound (the board string — the waiting rows carry
	// the board's overage). End-role rows are never marked (the sweep
	// contract: marks ride rows in a wait — a done row's cost counts
	// into the total, not into a mark). The mark clears the tick the
	// condition resolves (a re-report under bound, or the row's
	// leaving); the sweep never moves a row.
	if costBound > 0 && st.Role != model.RoleEnd {
		if t.Cost != nil && *t.Cost > costBound {
			return costRowMark(*t.Cost, costBound)
		}
		if costTotal > costBound {
			return costBoardMark(costTotal, costBound)
		}
	}
	return ""
}

// mergedPRMark returns the merged-pr mark when the row is non-terminal and
// EVERY kind="pr" artifact has a merged fact (a PR without a reported fact
// keeps the mark off: "all merged" is undeterminable). Each part carries
// the artifact's write provenance (LIA-522) — how the ref got on the row:
// the poller's auto-link (PR-body citation) or the assignee's own patch —
// so one read of the mark says which triage path applies (clear the link
// vs fix the done-before-merge drift). The provenance is the write event
// in the audit log, never a guess: a ref with no write event keeps the
// bare text.
func (c *Core) mergedPRMark(ctx context.Context, tx *sql.Tx, board string,
	t *store.TaskRow, status string) string {
	prRefs := make([]string, 0, len(t.Artifacts))
	for _, a := range t.Artifacts {
		if a.Kind == "pr" {
			prRefs = append(prRefs, a.Ref)
		}
	}
	if len(prRefs) == 0 {
		return ""
	}
	facts, err := store.ListPRFacts(ctx, tx, board, t.Key)
	if err != nil {
		return ""
	}
	if len(facts) != len(prRefs) {
		return ""
	}
	byRef := make(map[string]*store.PRFactRow, len(facts))
	for _, f := range facts {
		byRef[f.PRRef] = f
	}
	sort.Strings(prRefs)
	writers := prArtifactWriters(ctx, tx, board, t.Key)
	parts := make([]string, 0, len(prRefs))
	for _, ref := range prRefs {
		f := byRef[ref]
		if f == nil || f.State != model.PRStateMerged {
			return ""
		}
		p := fmt.Sprintf("PR %s merged", ref)
		if f.MergedAt != nil {
			p += " " + f.MergedAt.UTC().Format(time.RFC3339)
		}
		if w := writers[ref]; w != "" {
			if w == model.PollerActor {
				p += " (artifact auto-linked (PR-body citation))"
			} else {
				p += " (artifact set by assignee)"
			}
		}
		parts = append(parts, p)
	}
	return fmt.Sprintf("%s: %s, row still in %s", MarkMergedPR, joinComma(parts), status)
}

// prArtifactWriters maps each kind="pr" artifact ref of the row to the
// actor of the most recent task-patched event whose fields.artifacts
// carries the ref — the write event of the artifact as it stands (the
// audit log is the provenance, LIA-522). The read is a Tail window over
// the row's task-patched events (the newest 100: a row's patch churn
// stays far under that, and the newest write is what stands). A ref with
// no write event in the window — or none at all (retention archived it
// out of the hot set) — maps to nothing: the mark keeps the bare text.
func prArtifactWriters(ctx context.Context, tx *sql.Tx, board, key string) map[string]string {
	writers := map[string]string{}
	evs, err := store.ListEventsFiltered(ctx, tx, model.EventFilter{
		Board: board, Task: key, Kind: string(model.EventTaskPatched), Tail: 100,
	})
	if err != nil {
		return writers
	}
	// Returned chronological: a later write overwrites an earlier one.
	for _, ev := range evs {
		data, err := ev.Data()
		if err != nil {
			continue
		}
		m, ok := data.(map[string]any)
		if !ok {
			continue
		}
		fields, ok := m["fields"].(map[string]any)
		if !ok {
			continue
		}
		arts, ok := fields["artifacts"].([]any)
		if !ok {
			continue
		}
		for _, a := range arts {
			am, ok := a.(map[string]any)
			if !ok {
				continue
			}
			if am["kind"] == "pr" {
				if ref, ok := am["ref"].(string); ok {
					writers[ref] = ev.Actor
				}
			}
		}
	}
	return writers
}

// containerReadyMark returns the container-ready mark when the blocked
// row is a container (children_total > 0) and every child is in an end role
// (children_closed == children_total — the container read, M13 LIA-342:
// a cancelled child closes the container). "" for a non-container, a
// row with an open child, or on an error (never mark on an error).
func (c *Core) containerReadyMark(ctx context.Context, tx *sql.Tx, board string,
	t *store.TaskRow, wf *model.Workflow, facts string) string {
	total, closed, err := store.CountChildren(ctx, tx, board, t.ID, endKeys(wf))
	if err != nil {
		return ""
	}
	if total == 0 || closed != total {
		return ""
	}
	return withFacts(fmt.Sprintf("%s: all %d children terminal — re-entry: ready, claim, close citing child states",
		MarkContainerReady, total), facts)
}

// terminalPRsMark returns the terminal-prs mark: the closed-unmerged twin
// of the merged-PR drift (M12, LIA-206). It fires for a non-terminal row
// when EVERY kind="pr" artifact has a terminal fact (merged or closed)
// but NOT all of them are merged — the all-merged case is the merged-pr
// class, and here the closed ones will never merge while the merged ones
// already landed (the #129/#123 duplicate shape). A PR without a
// reported fact keeps the mark off: "all terminal" is undeterminable
// (the merged-pr law, mirrored).
func (c *Core) terminalPRsMark(ctx context.Context, tx *sql.Tx, board string,
	t *store.TaskRow, status string) string {
	prRefs := make([]string, 0, len(t.Artifacts))
	for _, a := range t.Artifacts {
		if a.Kind == "pr" {
			prRefs = append(prRefs, a.Ref)
		}
	}
	if len(prRefs) == 0 {
		return ""
	}
	facts, err := store.ListPRFacts(ctx, tx, board, t.Key)
	if err != nil {
		return ""
	}
	if len(facts) != len(prRefs) {
		return ""
	}
	byRef := make(map[string]*store.PRFactRow, len(facts))
	for _, f := range facts {
		byRef[f.PRRef] = f
	}
	sort.Strings(prRefs)
	parts := make([]string, 0, len(prRefs))
	merged := 0
	for _, ref := range prRefs {
		f := byRef[ref]
		if f == nil || (f.State != model.PRStateMerged && f.State != model.PRStateClosed) {
			return ""
		}
		p := fmt.Sprintf("PR %s %s", ref, f.State)
		if f.State == model.PRStateMerged {
			merged++
			if f.MergedAt != nil {
				p += " " + f.MergedAt.UTC().Format(time.RFC3339)
			}
		}
		parts = append(parts, p)
	}
	if merged == len(prRefs) {
		return "" // the all-merged case is the merged-pr class
	}
	return fmt.Sprintf("%s: %s, row still in %s", MarkTerminalPRs, joinComma(parts), status)
}

// prStalledMark returns the pr-stalled mark (M13, LIA-516) for an
// active-role row (a merge wait) whose PR observation is unhealthy: the
// wait sits on a merge the board cannot see. The 2026-11-24 instance:
// the owner account's GitHub core budget was exhausted, the poller
// reported error observations (no state, no event, no mark) and backed
// off 15 minutes, and the merge wait sat through the whole exhaustion
// — and a dozen more minutes after the budget reset — with no
// board-visible signal at all. Per ref, the most specific unhealthy
// condition wins:
//
//   - no fact row: "PR <ref> unobserved" — the poller has never
//     observed the ref (off, dead, or the ref is newer than its first
//     sweep). No window: on a healthy poller the first observation
//     lands within one sweep, so absence IS the signal;
//   - a fact carrying an error class (stateful or stateless):
//     "PR <ref> observing as <class>" — the last read failed (the
//     rate-limit case: the stored state is the last GOOD observation
//     and every fresh read since then 403s — the board is blind to
//     what the PR has become, including the merge this row waits on);
//   - a fact whose last observation (state OR error) is past
//     PRStalledWindow: "PR <ref> no observation since <ts>" — the
//     poller is down (nothing refreshes last_reported: neither a state
//     nor an error observation lands).
//
// A healthy ref contributes nothing: a state observed within the
// window, or a TERMINAL state at all (merged or closed — a terminal
// observation is complete: there is nothing left to watch, and the
// drift of a row not closing on its merged PR is the merged-pr /
// terminal-prs classes' job, checked above). The mark lists only the
// unhealthy refs, sorted. The mark is
// byte-identical tick after tick (the class is stored data; the
// staleness arm carries the absolute last_reported stamp), so it is
// marked exactly once, and it clears the tick a healthy observation
// lands or the row leaves the active role.
func (c *Core) prStalledMark(ctx context.Context, tx *sql.Tx, board string,
	t *store.TaskRow, status string, now time.Time) string {
	prRefs := make([]string, 0, len(t.Artifacts))
	for _, a := range t.Artifacts {
		if a.Kind == "pr" {
			prRefs = append(prRefs, a.Ref)
		}
	}
	if len(prRefs) == 0 {
		return ""
	}
	facts, err := store.ListPRFacts(ctx, tx, board, t.Key)
	if err != nil {
		return "" // undeterminable: never mark on an error
	}
	byRef := make(map[string]*store.PRFactRow, len(facts))
	for _, f := range facts {
		byRef[f.PRRef] = f
	}
	sort.Strings(prRefs)
	var parts []string
	for _, ref := range prRefs {
		f := byRef[ref]
		switch {
		case f == nil:
			parts = append(parts, "PR "+ref+" unobserved")
		case f.ErrorClass != "":
			parts = append(parts, "PR "+ref+" observing as "+f.ErrorClass)
		case f.State != model.PRStateMerged && f.State != model.PRStateClosed &&
			now.Sub(f.LastReported) > PRStalledWindow:
			parts = append(parts, "PR "+ref+" no observation since "+
				f.LastReported.UTC().Format(time.RFC3339))
		}
	}
	if len(parts) == 0 {
		return ""
	}
	return fmt.Sprintf("%s: %s, row still in %s", MarkPRStalled, joinComma(parts), status)
}

// prCitationRe extracts the PR refs a row's text names — the two citation
// idioms: "PR #<n>" (the prose citation, case-insensitive) and
// "pull/<n>" (the URL idiom — the cross-review rows' PR: line and the
// PR links in descriptions). A ref is a bare number: the fact table
// stores refs the same way (the artifact refs and the poller's
// observations), so the extraction matches on the number alone.
var prCitationRe = regexp.MustCompile(`(?i)PR #(\d+)|pull/(\d+)`)

// prRefsInText extracts the PR refs a text names, deduped and sorted
// numerically (the mark is a pure function of the stored data: the same
// text yields the same ref order, tick after tick). "PR #7" and
// "pull/7" name the same ref once. A non-numeric overflow yields 0 —
// an unmatched number, harmless (no fact carries it).
func prRefsInText(text string) []string {
	seen := map[string]bool{}
	var refs []string
	for _, m := range prCitationRe.FindAllStringSubmatch(text, -1) {
		ref := m[1]
		if ref == "" {
			ref = m[2]
		}
		if !seen[ref] {
			seen[ref] = true
			refs = append(refs, ref)
		}
	}
	sort.Slice(refs, func(i, j int) bool {
		a, _ := strconv.Atoi(refs[i])
		b, _ := strconv.Atoi(refs[j])
		if a != b {
			return a < b
		}
		return refs[i] < refs[j]
	})
	return refs
}

// premisePRMark returns the premise-pr mark (the fossil class)
// for a non-terminal row whose text names a PR ref with a terminal fact
// on the board that the row never recorded as its own artifact: the
// premise the text names is gone, and the row outlived its gate because
// the reference was never recorded as the artifact the poller matches
// on. The fact lookup is board-wide (ListPRFactsForBoard — the fact may
// live on ANY row: the author row's artifact, the review row's); the
// ref the row's OWN artifacts cover belongs to the merged-pr/
// terminal-prs family and is skipped here. A ref with no terminal
// observation (no fact, an open fact, an error-class fact) marks
// nothing: the premise may still be alive, and the sweep never marks on
// the undeterminable. Among several terminal facts for one ref (two
// rows holding the same artifact — the author row and its review row)
// the most recently reported wins, the task key the tie-break: stored
// data, so the mark is byte-identical tick after tick — "marked exactly
// once" — and clears the tick the row records the artifact (the
// merged-pr family takes over), the fact stops being terminal, the text
// stops naming the ref, or the row ends.
func (c *Core) premisePRMark(ctx context.Context, tx *sql.Tx, board string,
	t *store.TaskRow, status string) string {
	refs := prRefsInText(t.Title + "\n" + t.Description)
	if len(refs) == 0 {
		return "" // no citation in the text: the class does not compute (no query)
	}
	own := make(map[string]bool, len(t.Artifacts))
	for _, a := range t.Artifacts {
		if a.Kind == "pr" {
			own[a.Ref] = true
		}
	}
	var want []string
	for _, ref := range refs {
		if !own[ref] {
			want = append(want, ref)
		}
	}
	if len(want) == 0 {
		return "" // every ref is the row's own artifact: the PR family above owns it
	}
	facts, err := store.ListPRFactsForBoard(ctx, tx, board)
	if err != nil {
		return "" // undeterminable: never mark on an error
	}
	byRef := map[string]*store.PRFactRow{}
	for _, f := range facts {
		if f.State != model.PRStateMerged && f.State != model.PRStateClosed {
			continue // an open or stateless fact: the premise may be alive
		}
		cur := byRef[f.PRRef]
		if cur == nil || f.LastReported.After(cur.LastReported) ||
			(f.LastReported.Equal(cur.LastReported) && f.TaskKey < cur.TaskKey) {
			byRef[f.PRRef] = f
		}
	}
	parts := make([]string, 0, len(want))
	for _, ref := range want { // want keeps the refs' numeric order
		f := byRef[ref]
		if f == nil {
			continue // no terminal observation of this ref: undeterminable
		}
		p := fmt.Sprintf("PR %s %s", ref, f.State)
		if f.State == model.PRStateMerged && f.MergedAt != nil {
			p += " " + f.MergedAt.UTC().Format(time.RFC3339)
		}
		p += fmt.Sprintf(" (fact on row %s)", f.TaskKey)
		parts = append(parts, p)
	}
	if len(parts) == 0 {
		return ""
	}
	return fmt.Sprintf("%s: %s, row still in %s — text names it, no kind-pr artifact recorded: record the artifact or disposition the premise",
		MarkPremisePR, joinComma(parts), status)
}

// reviewerDeadMark returns the reviewer-dead mark for a review row whose
// reviewer is not alive on THIS board. Liveness is per-board, not global
// (the WhoBoard law, stats.go): the reviewer's last_touch on this board
// must be within LivenessWindow, and a reviewer with no per-board touch
// row has never been here — dead for this row. Both anchors (the touch
// time, "never") are stored data, so while the reviewer stays away the
// computed mark is byte-identical tick after tick: the "marked exactly
// once" law holds, and the first touch back (or the row leaving review)
// clears it the next tick. The mark is the diagnosis; the reflex's
// reaction (R3) is the sweep's dead-named-reviewer re-pick, which runs
// on the same predicate before the mark is computed.
func (c *Core) reviewerDeadMark(ctx context.Context, tx *sql.Tx, board, reviewer string, now time.Time) string {
	alive, ever, err := boardLiveness(ctx, tx, board, reviewer, now)
	if err != nil || alive {
		return "" // undeterminable (never mark on an error) / alive on this board
	}
	var touch time.Time
	if ever {
		agents, _ := store.ListBoardAgents(ctx, tx, board)
		for _, a := range agents {
			if a.Name == reviewer {
				touch = a.LastTouch
				break
			}
		}
	}
	if ever {
		return fmt.Sprintf("%s: reviewer %s last touched this board %s (window %s)",
			MarkReviewerDead, reviewer, touch.UTC().Format(time.RFC3339), windowSpan(LivenessWindow))
	}
	return fmt.Sprintf("%s: reviewer %s has never touched this board (window %s)",
		MarkReviewerDead, reviewer, windowSpan(LivenessWindow))
}

// reviewerStaleMark returns the reviewer-stale mark (M13, LIA-340) for a
// review row with a reviewer and no row activity past the opt-in window:
// the parked-review stall. Silence is the row-events clock (the stale-
// family law): a comment counts as activity, the sweep's own mark events
// are excluded, and a nil event log (compacted away) falls back to the
// row's own age. The mark is absolute (last activity + window), so it is
// byte-identical tick after tick while the row stays silent — "marked
// exactly once" — and clears the tick any activity lands or the row
// leaves review (or the reviewer acts: an approve/reject is a row
// event, so it resets the clock the same way).
func (c *Core) reviewerStaleMark(ctx context.Context, tx *sql.Tx,
	t *store.TaskRow, window time.Duration, now time.Time) string {
	since, err := store.LastEventAtForTask(ctx, tx, t.ID)
	if err != nil {
		return "" // undeterminable: never mark on an error
	}
	if since == nil {
		s := t.CreatedAt
		since = &s // event log compacted away: the row is at least as old as itself
	}
	if now.Sub(*since) <= window {
		return ""
	}
	return fmt.Sprintf("%s: no row activity since %s (window %s), reviewer %s",
		MarkReviewerStale, since.UTC().Format(time.RFC3339), staleDaysSpan(window), t.Reviewer)
}

// reviewEscalatedMark renders the 2x-stale escalation mark (R3): the
// class decides the shape. The human class escalates to the owner's
// queue (the one-click signal: the attention window carries the same
// reason). The agent class (and the uncomputed row, whose gate law is
// the agent's) records what the reflex did — a re-ping at the named
// reviewer (the only qualified pick), or the no-candidate refusal (the
// re-pick shape never renders: it resets the row state clock and
// clears the condition in-tick, so the mark below never sees a
// 2x-stale row that just re-picked). The body is a pure function of
// the row + roster (the pick is deterministic), so while the state
// stands the mark is byte-identical tick after tick — "marked exactly
// once" — and a roster change that moves the pick changes the mark,
// which re-fires the reflex's re-evaluation (the mark transition is
// the episode law's trigger).
func (c *Core) reviewEscalatedMark(ctx context.Context, tx *sql.Tx, b *store.BoardRow,
	wf *model.Workflow, t *store.TaskRow, now time.Time, review time.Duration, facts string) string {
	ts := t.UpdatedAt.UTC().Format(time.RFC3339)
	if taskDecisionClass(t) == model.ReviewClassHuman {
		return withFacts(fmt.Sprintf("%s: human-class row unchanged for 2x the review-stale threshold since %s — owner decision required (one click: approve or reject)",
			MarkReviewEscalated, ts), facts)
	}
	if activeSt, hasActive := wf.ByRole(model.RoleActive); hasActive {
		if pick, err := c.pickReviewReflex(ctx, tx, b.Key, activeSt.Key, t.Assignee, t.CreatedBy, now); err == nil && pick != "" && pick != t.Reviewer {
			// Unreachable in practice (the reflex re-picked and reset
			// the row state clock); rendered for the completeness of
			// the law.
			return withFacts(fmt.Sprintf("%s: agent-class row unchanged for 2x the review-stale threshold since %s — re-picked %s (reflex:stale)",
				MarkReviewEscalated, ts, pick), facts)
		}
	}
	if t.Reviewer != "" {
		return withFacts(fmt.Sprintf("%s: agent-class row unchanged for 2x the review-stale threshold since %s — re-pinged %s (the named reviewer is the only qualified pick)",
			MarkReviewEscalated, ts, t.Reviewer), facts)
	}
	return withFacts(fmt.Sprintf("%s: agent-class row unchanged for 2x the review-stale threshold since %s — no qualified reviewer available",
		MarkReviewEscalated, ts), facts)
}

// reviewUnclaimedMark returns the review-unclaimed mark (LIA-594) for a
// [review] row unclaimed in ready with no row activity past the
// threshold — the AGENTS.md review-row-stall convention's engine twin.
// Silence is the row-events clock (the stale-family law): a comment
// counts as activity, the sweep's own mark events are excluded, and a
// nil event log (compacted away) falls back to the row's own age. The
// mark is absolute (last activity + window), so it is byte-identical
// tick after tick while the row stays silent — "marked exactly once" —
// and clears the tick any activity lands or the row is claimed or
// leaves ready.
func (c *Core) reviewUnclaimedMark(ctx context.Context, tx *sql.Tx,
	t *store.TaskRow, window time.Duration, now time.Time) string {
	since, err := store.LastEventAtForTask(ctx, tx, t.ID)
	if err != nil {
		return "" // undeterminable: never mark on an error
	}
	if since == nil {
		s := t.CreatedAt
		since = &s // event log compacted away: the row is at least as old as itself
	}
	if now.Sub(*since) <= window {
		return ""
	}
	return fmt.Sprintf("%s: no row events since %s (%s), unclaimed in ready",
		MarkReviewUnclaimed, since.UTC().Format(time.RFC3339), staleSpan(window))
}

// notReachedMark returns the not-reached mark (docs/dispatcher-engagement.md
// §2/§4, LIA-755) for a row: its latest engagement record (the delivery
// outcomes — delivered | not-reached) is a not-reached, that
// not-reached is the row's LATEST event, AND its target is a registered
// agent — the wake the board routed for this row never landed on a held
// channel, nothing has since moved the row on, and the target is a real
// watcher (not an unresolvable name). The record's data carries the
// outcome's facts (target, the trigger's seq); the mark is absolute (the
// record's instant), so it is byte-identical tick after tick — "marked
// exactly once".
//
// The latest-event condition makes the mark a STALL signal, not a history
// dump: any subsequent row activity (a re-pick, a comment, a delivered
// ack, a move — the sweep's own mark events excluded) supersedes the
// not-reached and clears the mark the next tick, and a row that ends
// clears it by role (the sweep contract: a terminal row is never marked).
// The registered-agent condition keeps LIA-713's retirement intact: a
// name that never resolved to an agent (a decorative @, a typo) is
// unresolvable history, not a pending decision — the mark is for a real
// dead watcher only. No record, a superseded record, an unresolvable
// target, or an undeterminable one marks nothing: the sweep never marks
// on an error.
func (c *Core) notReachedMark(ctx context.Context, tx *sql.Tx, t *store.TaskRow) string {
	e, err := store.LatestEngagementEvent(ctx, tx, t.ID)
	if err != nil || e == nil {
		return ""
	}
	if e.Kind != string(model.EventNotReached) {
		return "" // the latest outcome is a delivered ack: the row is reached
	}
	// Superseded: the not-reached must be the row's latest (non-mark)
	// event to stand. A later event clears it — the row is no longer
	// stuck on an undelivered wake.
	maxSeq, err := store.MaxEventSeqForTask(ctx, tx, t.ID)
	if err != nil {
		return ""
	}
	if maxSeq > e.Seq {
		return ""
	}
	var d struct {
		Target string `json:"target"`
		Source int64  `json:"source"`
	}
	if err := json.Unmarshal([]byte(e.DataJSON), &d); err != nil {
		return ""
	}
	// LIA-713 stands: the not-reached mark is for a REAL dead watcher —
	// a registered agent the board actively tried to wake. A name that
	// never resolved to an agent (a decorative @, a typo, a departed
	// name) is unresolvable history, not a pending decision: no mark.
	agent, err := store.GetAgent(ctx, tx, d.Target)
	if err != nil || agent == nil {
		return ""
	}
	// A user @-mention is not a board wake: the mention-unresolved class
	// is retired (LIA-713), and a decorative @ that fails to reach is
	// unresolvable history, not a dead watcher. Only a BOARD-authored
	// mention (a reflex ping, the R1 wake) is a wake the board owns. The
	// source event's actor is the tell (boardActor for board pings).
	if src, err := store.GetEventBySeq(ctx, tx, d.Source); err == nil && src != nil &&
		src.Kind == string(model.EventMentioned) && src.Actor != boardActor {
		return ""
	}
	return fmt.Sprintf("%s: wake to %s undelivered since %s (source %d)",
		MarkNotReached, d.Target, e.At.UTC().Format(time.RFC3339), d.Source)
}

// DefaultUnackedWakeMin is the engine-default delivered-but-unanswered
// window (minutes): a mention to a live target with no ack and no read
// past this long marks the row wake-unacked. A per-board workflow
// attention field (unacked_wake_min) overrides it (zero = this default),
// the same pattern as the stale windows.
const DefaultUnackedWakeMin = 15

// unackedWakeMark marks a row whose wake was DELIVERED to a live registered
// target that has neither acknowledged nor read it past the window — the
// sender-blind gap: a mention that landed but was never answered is
// invisible to its sender until the target happens to reply. This is the
// delivered-but-unanswered class; the not-reached mark (notReachedMark)
// owns the failed-delivery class and is checked first, so a failed wake is
// never double-reported as unanswered. The window is board-configurable
// (unacked_wake_min, zero = DefaultUnackedWakeMin). A mention older than
// the window to a registered agent ALIVE on this board with no ack comment
// and no read watermark from that agent since marks; a later ack comment,
// a read that saw the mention, a dead target, a failed delivery, an
// unresolvable target, an in-flight (fresh) mention, or a terminal row
// marks nothing. The sweep never marks on an error.
func (c *Core) unackedWakeMark(ctx context.Context, tx *sql.Tx, t *store.TaskRow, now time.Time, window time.Duration) string {
	e, err := store.LatestMentionEvent(ctx, tx, t.ID)
	if err != nil || e == nil {
		return ""
	}
	// Board-authored wakes are owned by the board's own classes — the
	// reviewer ping (review-stale / reviewer-dead / not-reached), the
	// dead-reviewer wake, the scheduled wake. The unacked-wake mark is the
	// AGENT sender's blind spot: a wake one agent posted to another that
	// the target has not answered. A board wake never marks here — the
	// mirror of notReachedMark, which marks only board-authored wakes.
	if e.Actor == boardActor {
		return ""
	}
	// A fresh mention is in flight, not unanswered: the window must have
	// elapsed before the silence is a signal.
	if now.Sub(e.At) < window {
		return ""
	}
	var d struct {
		At        string `json:"at"`
		CommentID int64  `json:"comment_id"`
	}
	if err := json.Unmarshal([]byte(e.DataJSON), &d); err != nil || d.At == "" {
		return ""
	}
	// A wake aimed at the row's OWN current reviewer is a review wake —
	// the review classes (review-stale, reviewer-dead, not-reached) own
	// it, and the unacked-wake mark must not duplicate or outlive them.
	if t.Reviewer != "" && d.At == t.Reviewer {
		return ""
	}
	// A failed delivery is the not-reached class's story, never relabeled
	// as unanswered: if this mention's delivery outcome is a not-reached,
	// the sender is not blind — the board owns the failed wake. Pair the
	// mention with its outcome by seq (mirroring notReachedMark's
	// LatestEngagementEvent read); a later delivered ack or a non-paired
	// outcome does not suppress the mark.
	if eng, gerr := store.LatestEngagementEvent(ctx, tx, t.ID); gerr == nil && eng != nil &&
		eng.Kind == string(model.EventNotReached) {
		var od struct {
			Source int64 `json:"source"`
		}
		if json.Unmarshal([]byte(eng.DataJSON), &od) == nil && od.Source == e.Seq {
			return ""
		}
	}
	// The target must be a REAL registered agent — a decorative @ or a
	// departed name is unresolvable history, not a pending ack. The
	// not-reached / dead-reviewer classes own the dead or undelivered case;
	// this mark is for a delivered wake to a real agent that has not
	// answered.
	agent, err := store.GetAgent(ctx, tx, d.At)
	if err != nil || agent == nil {
		return ""
	}
	// A dead target is never nagged: liveness is per-board (the
	// reviewer-dead class's clock), and a registered-but-dead agent never
	// acks. The dead-reviewer reflex / the not-reached class own the dead
	// case; this mark is for a wake to a target ALIVE on this board.
	if alive, _, lerr := boardLiveness(ctx, tx, t.Board, d.At, now); lerr != nil || !alive {
		return ""
	}
	// The target's read watermark clears it: a named read that saw the
	// mention's comment is the acknowledgment (the thread-read law) — a
	// read is a look, not a reply, and the sender is no longer blind once
	// the target has seen the wake.
	if d.CommentID > 0 {
		if reads, rerr := store.ThreadReadsForActor(ctx, tx, []int64{t.ID}, d.At); rerr == nil {
			if wm, ok := reads[t.ID]; ok && wm >= d.CommentID {
				return ""
			}
		}
	}
	// An ack comment from the target since the mention clears it: the
	// target has responded, the sender is no longer blind. Comments are
	// newest first; any author==target with CreatedAt after the mention is
	// the ack.
	comments, _, err := store.ListComments(ctx, tx, t.ID, 200, 0)
	if err != nil {
		return ""
	}
	for _, cm := range comments {
		if cm.Author == d.At && cm.CreatedAt.After(e.At) {
			return ""
		}
	}
	return fmt.Sprintf("%s: @%s since %s (mention %d)",
		MarkUnackedWake, d.At, e.At.UTC().Format(time.RFC3339), e.Seq)
}

// prFactSuffix renders the "; PR <ref> <state>…" suffix for a row carrying
// kind="pr" artifacts: the observed state beside the wait ("merged 10h
// ago" next to the review row). A PR without a fact yet is omitted (no
// state to carry). A fact with no observed state carries its error class
// instead ("PR 119 not-found" — the blind-poller drift, M12 LIA-206: the
// poller's token lost access to the repo and every PR 404s). Returns
// ("", false) when the row has no PR artifacts.
func (c *Core) prFactSuffix(ctx context.Context, tx *sql.Tx, board string,
	t *store.TaskRow) (string, bool) {
	var prRefs []string
	for _, a := range t.Artifacts {
		if a.Kind == "pr" {
			prRefs = append(prRefs, a.Ref)
		}
	}
	if len(prRefs) == 0 {
		return "", false
	}
	facts, err := store.ListPRFacts(ctx, tx, board, t.Key)
	if err != nil {
		return "", true
	}
	byRef := make(map[string]*store.PRFactRow, len(facts))
	for _, f := range facts {
		byRef[f.PRRef] = f
	}
	sort.Strings(prRefs)
	var parts []string
	for _, ref := range prRefs {
		f := byRef[ref]
		if f == nil {
			continue // no fact yet: nothing to carry
		}
		if f.State == "" {
			if f.ErrorClass != "" {
				// No observed state: the error class IS the
				// observation (e.g. not-found — the poller's token
				// lost access to the repo; the blind-poller drift).
				parts = append(parts, fmt.Sprintf("PR %s %s", ref, f.ErrorClass))
			}
			continue
		}
		p := fmt.Sprintf("PR %s %s", ref, f.State)
		if f.State == model.PRStateMerged && f.MergedAt != nil {
			p += " " + f.MergedAt.UTC().Format(time.RFC3339)
		}
		parts = append(parts, p)
	}
	if len(parts) == 0 {
		return "", true
	}
	return "; " + joinComma(parts), true
}

// withFacts appends the PR-fact suffix (which carries its own leading
// "; ") to a mark when the row carries one: rows without PR artifacts end
// at the threshold clause.
func withFacts(mark string, facts string) string {
	if facts == "" {
		return mark
	}
	return mark + facts
}

// windowSpan renders the liveness window as a bare span token ("5m"):
// whole hours as "Nh", otherwise minutes as "Nm".
func windowSpan(d time.Duration) string {
	m := int(d.Minutes())
	if m%60 == 0 {
		return fmt.Sprintf("%dh", m/60)
	}
	return fmt.Sprintf("%dm", m)
}

// staleSpan renders a threshold as the "(>=4h)" style span token: whole
// hours as "Nh", otherwise minutes as "Nm".
func staleSpan(d time.Duration) string {
	m := int(d.Minutes())
	if m%60 == 0 {
		return fmt.Sprintf(">=%dh", m/60)
	}
	return fmt.Sprintf(">=%dm", m)
}

// staleDaysSpan renders the day-scale reviewer-stale window: whole days
// as ">=Nd", falling back to the hour/minute token for a window that is
// not a whole number of days (the validator allows whole days only, but
// the renderer must total).
func staleDaysSpan(d time.Duration) string {
	h := int(d.Hours())
	if h > 0 && h%24 == 0 {
		return fmt.Sprintf(">=%dd", h/24)
	}
	return staleSpan(d)
}

func joinComma(parts []string) string {
	out := ""
	for i, p := range parts {
		if i > 0 {
			out += ", "
		}
		out += p
	}
	return out
}
