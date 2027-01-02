// SPDX-License-Identifier: AGPL-3.0-only

// prfacts_reviewers_test.go — the forge-side review-request wake
// (LIA-1475): the poller's open-state observation carries the PR's
// requested reviewers; the engine wakes each NEWLY added registered
// board agent once (the EventMentioned shape of the board review
// gate's reviewer ping), dedupes on the stored set (a re-poll without
// a change wakes nothing; a removal followed by a re-request re-arms),
// and suppresses terminal rows and unregistered names. The stored set
// is the transition-dedupe anchor (pr_facts.requested_reviewers_json,
// schema v45) — it moves only when the forge's reviewer list is
// re-observed on an OPEN PR (the orthogonality law).
package logic

import (
	"testing"

	"github.com/Greg-GB/liaisely/internal/model"
)

// mentionsSince returns the EventMentioned events with seq > since,
// each as its data map (the wake payload's face).
func mentionsSince(t *testing.T, e *env, since int64) []map[string]any {
	t.Helper()
	var out []map[string]any
	for _, ev := range e.events(t, since) {
		if ev.Kind != model.EventMentioned {
			continue
		}
		d, ok := ev.Data.(map[string]any)
		if !ok {
			t.Fatalf("mention event data: %T", ev.Data)
		}
		out = append(out, d)
	}
	return out
}

// reviewerSet returns the fact's stored reviewer anchor (the JSON
// string; "" = never observed).
func reviewerSet(t *testing.T, e *env, key string) string {
	t.Helper()
	rows := e.prFacts(t, key)
	if len(rows) != 1 {
		t.Fatalf("facts: %+v", rows)
	}
	return rows[0].RequestedReviewersJSON
}

// U68 — the review-request wake: wake once per addition, dedupe on
// re-poll, re-arm after removal, suppress terminal rows and unregistered
// names, and keep the anchor orthogonal to every other observation.
func TestU66ReviewRequestWakes(t *testing.T) {
	e := newEnv(t, model.W1Default)
	ctx := e.ctx()
	key := lateHoldSeed(t, e, "a1") // claimed row (active) + kind="pr" artifact "7"
	qualifyReviewer(t, e, "opencode")
	qualifyReviewer(t, e, "hermes")

	// --- the face path is refused (the set is the poller's) --------
	if _, err := e.core.ReportPRFact(ctx, e.board, key,
		model.PRFactReport{PR: "7", State: model.PRStateOpen, RequestedReviewers: []string{"opencode"}}, "a1"); e.code(t, err) != model.CodeBadRequest {
		t.Fatalf("agent face report must be refused: %v", err)
	}
	// The set also refuses to ride a non-open state observation.
	if _, err := e.core.ReportPollerPRFact(ctx, e.board, key,
		model.PRFactReport{PR: "7", State: model.PRStateMerged, MergedAt: &e.clock.now, MergeCommit: "c1", RequestedReviewers: []string{"opencode"}}); e.code(t, err) != model.CodeBadRequest {
		t.Fatalf("merged report carrying reviewers must be refused: %v", err)
	}

	// --- (a) the first observation wakes the requested agent -------
	// exactly once, in the board review gate's ping shape.
	before := e.lastSeq(t)
	if _, err := e.core.ReportPollerPRFact(ctx, e.board, key,
		model.PRFactReport{PR: "7", State: model.PRStateOpen, RequestedReviewers: []string{"opencode"}}); err != nil {
		t.Fatalf("open report: %v", err)
	}
	mentions := mentionsSince(t, e, before)
	if len(mentions) != 1 {
		t.Fatalf("first observation must wake exactly once, got %d: %+v", len(mentions), mentions)
	}
	if mentions[0]["at"] != "opencode" || mentions[0]["comment_id"] != float64(0) || mentions[0]["pr"] != "7" {
		t.Fatalf("wake payload: %+v (want at=opencode, comment_id=0, pr=7)", mentions[0])
	}
	if got := reviewerSet(t, e, key); got != `["opencode"]` {
		t.Fatalf("stored anchor: %s", got)
	}

	// --- (b) a re-poll without a change wakes nothing --------------
	before = e.lastSeq(t)
	if _, err := e.core.ReportPollerPRFact(ctx, e.board, key,
		model.PRFactReport{PR: "7", State: model.PRStateOpen, RequestedReviewers: []string{"opencode"}}); err != nil {
		t.Fatalf("re-poll: %v", err)
	}
	if ms := mentionsSince(t, e, before); len(ms) != 0 {
		t.Fatalf("re-poll must not re-wake: %+v", ms)
	}

	// --- (c) a removal shrinks the anchor, a re-request re-arms ----
	before = e.lastSeq(t)
	if _, err := e.core.ReportPollerPRFact(ctx, e.board, key,
		model.PRFactReport{PR: "7", State: model.PRStateOpen, RequestedReviewers: []string{}}); err != nil {
		t.Fatalf("removal report: %v", err)
	}
	if ms := mentionsSince(t, e, before); len(ms) != 0 {
		t.Fatalf("a removal must not wake: %+v", ms)
	}
	if got := reviewerSet(t, e, key); got != `[]` {
		t.Fatalf("anchor after removal: %s (want an observed empty set)", got)
	}
	before = e.lastSeq(t)
	if _, err := e.core.ReportPollerPRFact(ctx, e.board, key,
		model.PRFactReport{PR: "7", State: model.PRStateOpen, RequestedReviewers: []string{"opencode"}}); err != nil {
		t.Fatalf("re-request: %v", err)
	}
	mentions = mentionsSince(t, e, before)
	if len(mentions) != 1 || mentions[0]["at"] != "opencode" {
		t.Fatalf("re-request must re-arm exactly once: %+v", mentions)
	}

	// --- the addition wakes only the NEW name (the diff, not the set)
	before = e.lastSeq(t)
	if _, err := e.core.ReportPollerPRFact(ctx, e.board, key,
		model.PRFactReport{PR: "7", State: model.PRStateOpen, RequestedReviewers: []string{"opencode", "hermes"}}); err != nil {
		t.Fatalf("addition report: %v", err)
	}
	mentions = mentionsSince(t, e, before)
	if len(mentions) != 1 || mentions[0]["at"] != "hermes" {
		t.Fatalf("only the newly added name wakes: %+v", mentions)
	}

	// --- duplicates and order do not churn the anchor --------------
	if _, err := e.core.ReportPollerPRFact(ctx, e.board, key,
		model.PRFactReport{PR: "7", State: model.PRStateOpen, RequestedReviewers: []string{"hermes", "hermes", "opencode"}}); err != nil {
		t.Fatalf("dup report: %v", err)
	}
	if got := reviewerSet(t, e, key); got != `["hermes","opencode"]` {
		t.Fatalf("anchor must be deduped + sorted: %s", got)
	}

	// --- (d1) an unregistered name is skipped silently --------------
	before = e.lastSeq(t)
	if _, err := e.core.ReportPollerPRFact(ctx, e.board, key,
		model.PRFactReport{PR: "7", State: model.PRStateOpen, RequestedReviewers: []string{"hermes", "opencode", "ghost"}}); err != nil {
		t.Fatalf("ghost report: %v", err)
	}
	if ms := mentionsSince(t, e, before); len(ms) != 0 {
		t.Fatalf("an unregistered reviewer must not wake: %+v", ms)
	}
	// The anchor moves to the observed set either way (the forge's
	// list is the observation; registration gates the wake, not the
	// record).
	if got := reviewerSet(t, e, key); got != `["ghost","hermes","opencode"]` {
		t.Fatalf("anchor with the unregistered name: %s", got)
	}

	// --- (d2) a terminal row emits nothing --------------------------
	// (cancelled: the end role that never rides the premature-done
	// gate — the row's terminality is what the wake suppresses.)
	key2 := lateHoldSeed(t, e, "a2")
	e.move(t, key2, "cancelled", "superseded by the restructure", "a2")
	before = e.lastSeq(t)
	if _, err := e.core.ReportPollerPRFact(ctx, e.board, key2,
		model.PRFactReport{PR: "7", State: model.PRStateOpen, RequestedReviewers: []string{"opencode"}}); err != nil {
		t.Fatalf("terminal open report: %v", err)
	}
	if ms := mentionsSince(t, e, before); len(ms) != 0 {
		t.Fatalf("a terminal row must not wake: %+v", ms)
	}
	// The anchor still moves (the observation is recorded; the wake is
	// what the terminal row suppresses).
	if got := reviewerSet(t, e, key2); got != `["opencode"]` {
		t.Fatalf("terminal anchor: %s", got)
	}

	// --- the anchor is orthogonal: a nil report preserves it --------
	// (the GitHub-path-style observation that carries no reviewer set
	// leaves the stored anchor untouched — no diff, no wake).
	before = e.lastSeq(t)
	if _, err := e.core.ReportPollerPRFact(ctx, e.board, key,
		model.PRFactReport{PR: "7", State: model.PRStateOpen}); err != nil {
		t.Fatalf("nil-set open report: %v", err)
	}
	if ms := mentionsSince(t, e, before); len(ms) != 0 {
		t.Fatalf("a report without the set must not wake: %+v", ms)
	}
	if got := reviewerSet(t, e, key); got != `["ghost","hermes","opencode"]` {
		t.Fatalf("nil-set report must preserve the anchor: %s", got)
	}
	// The verdict/check/diff reports preserve it too (the
	// orthogonality law).
	if _, err := e.core.ReportPRFact(ctx, e.board, key,
		model.PRFactReport{PR: "7", ReviewVerdict: model.PRVerdictPass, ReviewNote: "see the findings"}, "a1"); err != nil {
		t.Fatalf("verdict report: %v", err)
	}
	if got := reviewerSet(t, e, key); got != `["ghost","hermes","opencode"]` {
		t.Fatalf("verdict report must preserve the anchor: %s", got)
	}
	// The terminal PR's state observation preserves it (a merged PR's
	// request list is settled history).
	now := e.clock.now
	if _, err := e.core.ReportPollerPRFact(ctx, e.board, key,
		model.PRFactReport{PR: "7", State: model.PRStateMerged, MergedAt: &now, MergeCommit: "c1"}); err != nil {
		t.Fatalf("merged report: %v", err)
	}
	if got := reviewerSet(t, e, key); got != `["ghost","hermes","opencode"]` {
		t.Fatalf("merged report must preserve the anchor: %s", got)
	}
}
