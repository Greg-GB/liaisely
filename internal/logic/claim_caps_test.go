// SPDX-License-Identifier: AGPL-3.0-only

// claim_caps_test.go — the capability filter on the idempotent claim
// (LIA-442): the dispatcher's R4 set-intersection law ported into the
// pull path. Rows whose labels intersect the filter set are the only
// candidates; the rest are invisible (not examined, not mutated).
package logic

import (
	"testing"
	"time"

	"github.com/Greg-GB/liaisely/internal/model"
)

// The filter selects: the pool has a go row, a review row, and an
// unlabelled row. The unlabelled row is created FIRST, so it is best in
// the unfiltered ordering — a caps-filtered claim must pass over it and
// take the go row.
func TestClaimCapsFilterSelectsIntersection(t *testing.T) {
	e := newEnv(t, model.W1Default)
	unlabeled := e.add(t, "unlabeled", nil).Key
	reviewRow := e.add(t, "review", func(s *model.TaskSpec) { s.Labels = []string{"review"} }).Key
	goRow := e.add(t, "go", func(s *model.TaskSpec) { s.Labels = []string{"go"} }).Key
	e.move(t, unlabeled, "ready", "", "s")
	e.move(t, reviewRow, "ready", "", "s")
	e.move(t, goRow, "ready", "", "s")

	res, err := e.core.Claim(e.ctx(), e.board, "a1", "", []string{"go"})
	if err != nil {
		t.Fatalf("caps claim: %v", err)
	}
	if res.Held || res.Task == nil || res.Task.Key != goRow {
		t.Fatalf("caps claim must take the go row: %+v", res)
	}
	// The claim law rides the filtered path: a fresh TTL is set.
	if res.Task.ClaimExpiresAt == nil || !res.Task.ClaimExpiresAt.Equal(e.clock.now.Add(30*time.Minute)) {
		t.Fatalf("caps claim must set the claim TTL: %+v", res.Task)
	}
	// Rows outside the intersection are untouched: still ready,
	// unassigned.
	for _, k := range []string{unlabeled, reviewRow} {
		if got := e.task(t, k); got.Status != "ready" || got.Assignee != "" {
			t.Fatalf("row outside the intersection must be untouched: %+v", got)
		}
	}
	// The unfiltered claim is unchanged: it takes the best ready row,
	// whatever its labels.
	if r2 := e.claim(t, "a2"); r2.Held || r2.Task == nil || r2.Task.Key != unlabeled {
		t.Fatalf("unfiltered claim must take the unlabelled best row: %+v", r2)
	}
}

// The matching side is normalized (trim/lowercase/dedupe — the R4 law):
// the filter " GO , go " matches the label "go".
func TestClaimCapsFilterNormalized(t *testing.T) {
	e := newEnv(t, model.W1Default)
	goRow := e.add(t, "go", func(s *model.TaskSpec) { s.Labels = []string{"go"} }).Key
	e.move(t, goRow, "ready", "", "s")

	res, err := e.core.Claim(e.ctx(), e.board, "a1", "", []string{" GO ", "go"})
	if err != nil {
		t.Fatalf("normalized caps claim: %v", err)
	}
	if res.Held || res.Task == nil || res.Task.Key != goRow {
		t.Fatalf("normalized filter must match: %+v", res)
	}
	// An empty token is a typo, refused at the write boundary (what a
	// bare comma in a comma list parses to).
	if _, err := e.core.Claim(e.ctx(), e.board, "a2", "", []string{"go", ""}); err == nil {
		t.Fatal("an empty capability token must be refused")
	}
}

// No match: the filtered claim returns the same empty result as an
// empty pool (task=null, no error) and touches nothing.
func TestClaimCapsFilterNoMatch(t *testing.T) {
	e := newEnv(t, model.W1Default)
	key := e.add(t, "review", func(s *model.TaskSpec) { s.Labels = []string{"review"} }).Key
	e.move(t, key, "ready", "", "s")

	res, err := e.core.Claim(e.ctx(), e.board, "a1", "", []string{"go"})
	if err != nil {
		t.Fatalf("no-match claim must not error: %v", err)
	}
	if res.Held || res.Task != nil {
		t.Fatalf("no intersecting ready row: want task=null, got %+v", res)
	}
	if got := e.task(t, key); got.Status != "ready" || got.Assignee != "" {
		t.Fatalf("the row must be untouched: %+v", got)
	}
}

// Within the intersecting set, the ordering law is today's: priority
// desc, then oldest.
func TestClaimCapsFilterOrdering(t *testing.T) {
	e := newEnv(t, model.W1Default)
	oldest := e.add(t, "oldest go", func(s *model.TaskSpec) { s.Labels = []string{"go"} }).Key
	e.move(t, oldest, "ready", "", "s")
	newer := e.add(t, "newer go", func(s *model.TaskSpec) {
		s.Labels = []string{"go"}
		s.Priority = 4
	}).Key
	e.move(t, newer, "ready", "", "s")

	res, err := e.core.Claim(e.ctx(), e.board, "a1", "", []string{"go"})
	if err != nil {
		t.Fatalf("caps claim: %v", err)
	}
	if res.Held || res.Task == nil || res.Task.Key != newer {
		t.Fatalf("ordering within the intersection is priority desc: %+v", res)
	}
	// The remaining go row is still claimable through the filter.
	if r2 := e.claim(t, "a2"); r2.Held || r2.Task == nil || r2.Task.Key != oldest {
		t.Fatalf("the second go row must be claimable: %+v", r2)
	}
}

// The idempotent held path is unaffected by the filter: an agent that
// holds a row gets it back (heartbeat) regardless of the caps argument.
func TestClaimCapsFilterHeldPathUnaffected(t *testing.T) {
	e := newEnv(t, model.W1Default)
	key := e.add(t, "no go label", nil).Key
	e.move(t, key, "ready", "", "s")
	if r := e.claim(t, "a1"); r.Held || r.Task == nil || r.Task.Key != key {
		t.Fatalf("setup claim: %+v", r)
	}
	// The held claim returns the held row — even though its labels
	// intersect nothing in the filter.
	res, err := e.core.Claim(e.ctx(), e.board, "a1", "", []string{"go"})
	if err != nil {
		t.Fatalf("held caps claim: %v", err)
	}
	if !res.Held || res.Task == nil || res.Task.Key != key {
		t.Fatalf("held path must return the held row, filter ignored: %+v", res)
	}
}

// Invisibility is real: a row outside the intersection is not examined,
// so the attempt ceiling's force-block never fires on it from this
// claim. The matching claim proceeds instead.
func TestClaimCapsFilterDoesNotForceBlockNonMatching(t *testing.T) {
	e := newEnv(t, ceilingWorkflow(1))
	flapper := e.add(t, "the flapper", func(s *model.TaskSpec) { s.Labels = []string{"ops"} }).Key
	match := e.add(t, "the match", func(s *model.TaskSpec) { s.Labels = []string{"go"} }).Key
	e.move(t, flapper, "ready", "", "setup")
	e.move(t, match, "ready", "", "setup")

	// Push the flapper to its ceiling (unrelated to the go filter).
	if task := e.mustClaim(t, flapper, "a1"); task.Status != "in_progress" {
		t.Fatalf("flapper claim: status = %s, want in_progress", task.Status)
	}
	e.lapse(t)

	// A go-filtered claim must take the match and leave the flapper
	// alone — no force-block, because the flapper is invisible to it.
	res, err := e.core.Claim(e.ctx(), e.board, "a2", "", []string{"go"})
	if err != nil {
		t.Fatalf("go-filtered claim: %v", err)
	}
	if res.Held || res.Task == nil || res.Task.Key != match {
		t.Fatalf("the go-filtered claim must take the match: %+v", res)
	}
	if got := e.task(t, flapper); got.Status != "ready" {
		t.Fatalf("the flapper must stay ready (invisible to the go filter): %+v", got)
	}
}
