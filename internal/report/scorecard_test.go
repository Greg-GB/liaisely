// SPDX-License-Identifier: AGPL-3.0-only

// scorecard_test.go — the LIA-747 acceptance pins: a fixture board
// with a hand-computed history (dones, kicks, fail verdicts, a
// handover mid-task) returns hand-verified scorecard numbers; the W1
// no-gate board renders the quality columns n/a; the property test —
// a task with any rework is never counted first-pass.
//
// The fixture (W2ReviewGated, all times UTC 2026-01, window all
// history → 01-05T00):
//
//	T1 alice: created 01-01T00 · claimed 01-01T02 · review 01-01T06 ·
//	    verdict pass 01-02T00 · approved 01-02T06 → first pass
//	T2 bob:   created 01-01T00 · claimed 01-01T02 · review 01-01T12 ·
//	    REJECTED 01-02T00 (kick) · review 01-02T06 · verdict fail
//	    01-03T00 · verdict pass 01-03T12 · approved 01-04T00 →
//	    judged, 1 kick, 1 fail — NOT first pass
//	T3 carol→alice: claimed 01-01T02 (carol) · HANDED OVER to alice
//	    01-02T00 · review 01-02T06 · verdict pass 01-03T00 · approved
//	    01-03T06 → the done credits ALICE (the holder at the done —
//	    the attribution law); carol gets no done
//	T4 bob:   created 01-02T00 · claimed 01-02T02 · review 01-03T00 ·
//	    approved 01-04T06, NO verdict → unreviewed at done
//	T5 carol: created 01-01T00 · claimed 01-01T02 · cancelled
//	    01-01T12 → excluded (the cancellation law)
//	T6 alice: created 01-03T00 · claimed 01-03T06 → open, held
//	T7 bob:   created 01-03T00 · claimed 01-03T06 · review 01-04T00
//	    → open, in review
//	T8 carol: created 01-02T00 · claimed 01-02T02 · review 01-03T00 ·
//	    REJECTED 01-03T06 (kick) · cancelled 01-04T00 → the kick
//	    counts in the window's rework, the done does not
//
// Hand-computed, gated:
//
//	alice: done 2 · kicks 0 · judged 2 · fails 0 · first-pass 2 (100%)
//	       · unreviewed 0 · low sample · cycle 28, 52 → p50 28 p90 52
//	       · held 1 · in-review 0 · oldest T6 (48h)
//	bob:   done 2 · kicks 1 · judged 1 · fails 1 · first-pass 0 (0%)
//	       · unreviewed 1 · low sample · cycle 70, 52 → p50 52 p90 70
//	       · held 0 · in-review 1
//	carol: done 0 · kicks 1 · judged 0 (rate n/a) · low sample
//	dave (the approver): credited by NO scorecard row — the scorecard
//	      credits the holder, not the actor who landed the row (the
//	      report's ByAgent credits the actor; the two answers coexist)
package report

import (
	"math/rand"
	"reflect"
	"testing"
	"time"

	"github.com/Greg-GB/liaisely/internal/model"
)

// fxMove is a task-moved/approved/rejected event with both from and to
// (the common event payload — the report's replay reads both).
func fxMove(seq int64, at time.Time, key, kind, actor, from, to string) model.Event {
	return model.Event{
		Seq:   seq,
		At:    at,
		Board: "fx",
		Task:  fxKey(key),
		Kind:  model.EventKind(kind),
		Actor: actor,
		Data:  map[string]any{"from": from, "to": to},
	}
}

// fxVerdict is a pr-fact VERDICT transition (the discriminator: the
// note key without the check key): from the previous verdict ("" while
// unreported), to the new one (pass|fail).
func fxVerdict(seq int64, at time.Time, key, actor, from, to string) model.Event {
	return model.Event{
		Seq:   seq,
		At:    at,
		Board: "fx",
		Task:  fxKey(key),
		Kind:  model.EventPRFact,
		Actor: actor,
		Data:  map[string]any{"pr": key + "-1", "from": from, "to": to, "note": key + "-findings"},
	}
}

// fxHandover is a task-handover event: from/to are AGENT names (the
// hold moves to the successor).
func fxHandover(seq int64, at time.Time, key, actor, from, to string) model.Event {
	return model.Event{
		Seq:   seq,
		At:    at,
		Board: "fx",
		Task:  fxKey(key),
		Kind:  model.EventTaskHandover,
		Actor: actor,
		Data:  map[string]any{"from": from, "to": to, "note": "handover"},
	}
}

// fxBBoard is the fixture above: the current task rows and the full
// event history (seq order).
func fxBBoard() ([]model.Task, []model.Event) {
	tasks := []model.Task{
		{Key: "T1", Board: "fx", Title: "t1", Status: "done", Assignee: "alice", CreatedAt: fxT(1, 0)},
		{Key: "T2", Board: "fx", Title: "t2", Status: "done", Assignee: "bob", CreatedAt: fxT(1, 0)},
		{Key: "T3", Board: "fx", Title: "t3", Status: "done", Assignee: "alice", CreatedAt: fxT(1, 0)},
		{Key: "T4", Board: "fx", Title: "t4", Status: "done", Assignee: "bob", CreatedAt: fxT(2, 0)},
		{Key: "T5", Board: "fx", Title: "t5", Status: "cancelled", CreatedAt: fxT(1, 0)},
		{Key: "T6", Board: "fx", Title: "t6", Status: "in_progress", Assignee: "alice", CreatedAt: fxT(3, 0)},
		{Key: "T7", Board: "fx", Title: "t7", Status: "review", Assignee: "bob", CreatedAt: fxT(3, 0)},
		{Key: "T8", Board: "fx", Title: "t8", Status: "cancelled", Assignee: "carol", CreatedAt: fxT(2, 0)},
	}
	events := []model.Event{
		// T1 — alice, the clean first pass.
		fxEvent(1, fxT(1, 0), "T1", string(model.EventTaskCreated), "a", ""),
		fxMove(2, fxT(1, 1), "T1", string(model.EventTaskMoved), "a", "backlog", "ready"),
		fxMove(3, fxT(1, 2), "T1", string(model.EventClaimed), "alice", "ready", "in_progress"),
		fxMove(4, fxT(1, 6), "T1", string(model.EventTaskMoved), "alice", "in_progress", "review"),
		fxVerdict(5, fxT(2, 0), "T1", "dave", "", "pass"),
		fxMove(6, fxT(2, 6), "T1", string(model.EventApproved), "dave", "review", "done"),
		// T2 — bob, one kick, fail then pass.
		fxEvent(7, fxT(1, 0), "T2", string(model.EventTaskCreated), "a", ""),
		fxMove(8, fxT(1, 1), "T2", string(model.EventTaskMoved), "a", "backlog", "ready"),
		fxMove(9, fxT(1, 2), "T2", string(model.EventClaimed), "bob", "ready", "in_progress"),
		fxMove(10, fxT(1, 12), "T2", string(model.EventTaskMoved), "bob", "in_progress", "review"),
		fxMove(11, fxT(2, 0), "T2", string(model.EventRejected), "dave", "review", "in_progress"),
		fxMove(12, fxT(2, 6), "T2", string(model.EventTaskMoved), "bob", "in_progress", "review"),
		fxVerdict(13, fxT(3, 0), "T2", "dave", "", "fail"),
		fxVerdict(14, fxT(3, 12), "T2", "dave", "fail", "pass"),
		fxMove(15, fxT(4, 0), "T2", string(model.EventApproved), "dave", "review", "done"),
		// T3 — carol claims, hands over to alice; alice's done.
		fxEvent(16, fxT(1, 0), "T3", string(model.EventTaskCreated), "a", ""),
		fxMove(17, fxT(1, 1), "T3", string(model.EventTaskMoved), "a", "backlog", "ready"),
		fxMove(18, fxT(1, 2), "T3", string(model.EventClaimed), "carol", "ready", "in_progress"),
		fxHandover(19, fxT(2, 0), "T3", "carol", "carol", "alice"),
		fxMove(20, fxT(2, 6), "T3", string(model.EventTaskMoved), "alice", "in_progress", "review"),
		fxVerdict(21, fxT(3, 0), "T3", "dave", "", "pass"),
		fxMove(22, fxT(3, 6), "T3", string(model.EventApproved), "dave", "review", "done"),
		// T4 — bob, approved with no verdict (unreviewed at done).
		fxEvent(23, fxT(2, 0), "T4", string(model.EventTaskCreated), "a", ""),
		fxMove(24, fxT(2, 1), "T4", string(model.EventTaskMoved), "a", "backlog", "ready"),
		fxMove(25, fxT(2, 2), "T4", string(model.EventClaimed), "bob", "ready", "in_progress"),
		fxMove(26, fxT(3, 0), "T4", string(model.EventTaskMoved), "bob", "in_progress", "review"),
		fxMove(27, fxT(4, 6), "T4", string(model.EventApproved), "dave", "review", "done"),
		// T5 — carol, cancelled (excluded).
		fxEvent(28, fxT(1, 0), "T5", string(model.EventTaskCreated), "a", ""),
		fxMove(29, fxT(1, 1), "T5", string(model.EventTaskMoved), "a", "backlog", "ready"),
		fxMove(30, fxT(1, 2), "T5", string(model.EventClaimed), "carol", "ready", "in_progress"),
		fxMove(31, fxT(1, 12), "T5", string(model.EventTaskMoved), "carol", "in_progress", "cancelled"),
		// T6 — alice, open and held.
		fxEvent(32, fxT(3, 0), "T6", string(model.EventTaskCreated), "a", ""),
		fxMove(33, fxT(3, 1), "T6", string(model.EventTaskMoved), "a", "backlog", "ready"),
		fxMove(34, fxT(3, 6), "T6", string(model.EventClaimed), "alice", "ready", "in_progress"),
		// T7 — bob, open and in review.
		fxEvent(35, fxT(3, 0), "T7", string(model.EventTaskCreated), "a", ""),
		fxMove(36, fxT(3, 1), "T7", string(model.EventTaskMoved), "a", "backlog", "ready"),
		fxMove(37, fxT(3, 6), "T7", string(model.EventClaimed), "bob", "ready", "in_progress"),
		fxMove(38, fxT(4, 0), "T7", string(model.EventTaskMoved), "bob", "in_progress", "review"),
		// T8 — carol, kicked then cancelled: the kick counts, the done
		// does not.
		fxEvent(39, fxT(2, 0), "T8", string(model.EventTaskCreated), "a", ""),
		fxMove(40, fxT(2, 1), "T8", string(model.EventTaskMoved), "a", "backlog", "ready"),
		fxMove(41, fxT(2, 2), "T8", string(model.EventClaimed), "carol", "ready", "in_progress"),
		fxMove(42, fxT(3, 0), "T8", string(model.EventTaskMoved), "carol", "in_progress", "review"),
		fxMove(43, fxT(3, 6), "T8", string(model.EventRejected), "dave", "review", "in_progress"),
		fxMove(44, fxT(4, 0), "T8", string(model.EventTaskMoved), "carol", "in_progress", "cancelled"),
	}
	return tasks, events
}

// The acceptance pin: the hand-computed history returns the
// hand-verified scorecard (the attribution law — T3's done credits
// alice, the holder at the done, not carol, the claimer).
func TestScorecardHandComputed(t *testing.T) {
	tasks, events := fxBBoard()
	w := Window{Until: fxT(5, 0)}
	r := Compose("fx", &model.W2ReviewGated, tasks, events, w)

	// The report's own half is untouched: 4 dones, 2 cancellations.
	if r.Done != 4 || r.Cancelled != 2 {
		t.Fatalf("done/cancelled = %d/%d, want 4/2", r.Done, r.Cancelled)
	}
	sc := r.Scorecard
	if sc == nil {
		t.Fatal("scorecard = nil, want the per-agent rollup")
	}
	if !sc.Gated {
		t.Fatal("gated = false, want true (W2ReviewGated)")
	}
	if len(sc.ByAgent) != 3 {
		t.Fatalf("by_agent = %v, want alice, bob, carol", sc.ByAgent)
	}

	al := sc.ByAgent["alice"]
	if al.Done != 2 || deref0(al.Kicks) != 0 || deref0(al.Judged) != 2 ||
		deref0(al.FailVerdicts) != 0 || deref0(al.FirstPass) != 2 ||
		deref0(al.Unreviewed) != 0 || al.FirstPassRate == nil || *al.FirstPassRate != 100 {
		t.Fatalf("alice = %+v, want done 2 · kicks 0 · judged 2 · fails 0 · first-pass 2 · unreviewed 0 · rate 100", al)
	}
	if !al.LowSample {
		t.Fatal("alice low_sample = false, want true (2 < 5 dones)")
	}
	if al.Cycle.N != 2 || al.Cycle.P50H != 28 || al.Cycle.P90H != 52 {
		t.Fatalf("alice cycle = %+v, want n 2 · p50 28 · p90 52", al.Cycle)
	}
	if al.Held != 1 || al.InReview != 0 || al.OldestHeld == nil ||
		al.OldestHeld.Key != "T6" || al.OldestHeld.AgeH != 48 {
		t.Fatalf("alice load = held %d · in-review %d · oldest %+v, want 1/0/T6 48h", al.Held, al.InReview, al.OldestHeld)
	}

	bo := sc.ByAgent["bob"]
	if bo.Done != 2 || deref0(bo.Kicks) != 1 || deref0(bo.Judged) != 1 ||
		deref0(bo.FailVerdicts) != 1 || deref0(bo.FirstPass) != 0 ||
		deref0(bo.Unreviewed) != 1 || bo.FirstPassRate == nil || *bo.FirstPassRate != 0 {
		t.Fatalf("bob = %+v, want done 2 · kicks 1 · judged 1 · fails 1 · first-pass 0 · unreviewed 1 · rate 0", bo)
	}
	if !bo.LowSample {
		t.Fatal("bob low_sample = false, want true")
	}
	if bo.Cycle.N != 2 || bo.Cycle.P50H != 52 || bo.Cycle.P90H != 70 {
		t.Fatalf("bob cycle = %+v, want n 2 · p50 52 · p90 70", bo.Cycle)
	}
	if bo.Held != 0 || bo.InReview != 1 || bo.OldestHeld != nil {
		t.Fatalf("bob load = held %d · in-review %d · oldest %+v, want 0/1/nil", bo.Held, bo.InReview, bo.OldestHeld)
	}

	cr := sc.ByAgent["carol"]
	if cr.Done != 0 || deref0(cr.Kicks) != 1 || deref0(cr.Judged) != 0 ||
		deref0(cr.FirstPass) != 0 || cr.FirstPassRate != nil {
		t.Fatalf("carol = %+v, want done 0 · kicks 1 · judged 0 · first-pass 0 · rate n/a", cr)
	}
	if !cr.LowSample {
		t.Fatal("carol low_sample = false, want true (0 < 5 dones)")
	}
	if cr.Cycle.N != 0 || cr.Held != 0 || cr.InReview != 0 {
		t.Fatalf("carol = %+v, want no cycle · no load", cr)
	}

	// The approver credits no scorecard row (the attribution law): the
	// report's ByAgent credits him, the scorecard credits the holders.
	if _, ok := sc.ByAgent["dave"]; ok {
		t.Fatal("dave in the scorecard, want absent (the scorecard credits the holder, not the approver)")
	}
	if r.ByAgent["dave"].Done != 4 {
		t.Fatalf("report by_agent dave = %d, want 4 (the actor credit stands beside the scorecard)", r.ByAgent["dave"].Done)
	}
}

// The gate law: the SAME history on a W1 (no-gate) board renders the
// quality columns n/a — never a fabricated 100% (carol's kick is real
// rework, but on a no-gate board the quality is not a signal, so she
// has no row: her only credit would be the n/a column).
func TestScorecardW1NoGate(t *testing.T) {
	tasks, events := fxBBoard()
	w := Window{Until: fxT(5, 0)}
	r := Compose("fx", &model.W1Default, tasks, events, w)

	sc := r.Scorecard
	if sc == nil || sc.Gated {
		t.Fatalf("scorecard = %+v, want non-nil and ungated (W1)", sc)
	}
	if len(sc.ByAgent) != 2 {
		t.Fatalf("by_agent = %v, want alice and bob (carol's only credit is the n/a kick)", sc.ByAgent)
	}
	for name, row := range sc.ByAgent {
		if row.Kicks != nil || row.FailVerdicts != nil || row.Judged != nil ||
			row.FirstPass != nil || row.FirstPassRate != nil || row.Unreviewed != nil {
			t.Fatalf("%s: quality columns present on a no-gate board: %+v", name, row)
		}
	}
	// The non-quality columns stand: the dones, the cycle, the load.
	al := sc.ByAgent["alice"]
	if al.Done != 2 || al.Cycle.P50H != 28 || al.Cycle.P90H != 52 || al.Held != 1 {
		t.Fatalf("alice (W1) = %+v, want done 2 · cycle 28/52 · held 1", al)
	}
	bo := sc.ByAgent["bob"]
	if bo.Done != 2 || bo.Cycle.P50H != 52 || bo.Cycle.P90H != 70 || bo.InReview != 1 {
		t.Fatalf("bob (W1) = %+v, want done 2 · cycle 52/70 · in-review 1", bo)
	}
}

// The property pin (the acceptance criterion): with the same seed, a
// task with ANY rework — a kick or a fail verdict — is never counted
// first-pass, on every random shape; and a judged task with no rework
// is. The walk is seeded (a failure reproduces) and stdlib-only (the
// property-pin convention, like the logic package's walks).
func TestScorecardNeverFirstPassWithRework(t *testing.T) {
	rng := rand.New(rand.NewSource(7))
	const n = 300
	for i := 0; i < n; i++ {
		kicks := rng.Intn(4) // 0..3
		// The verdict sequence: a random walk over pass/fail (0..3
		// transitions; the first from "" — the unreported fact).
		verdicts := []string{}
		prev := ""
		for v := rng.Intn(4); v > 0; v-- {
			next := "pass"
			if rng.Intn(2) == 0 {
				next = "fail"
			}
			if next == prev {
				next = otherVerdict(next)
			}
			verdicts = append(verdicts, next)
			prev = next
		}
		tasks, events := randomTask(i, kicks, verdicts)
		r := Compose("fx", &model.W2ReviewGated, tasks, events, Window{Until: fxT(5, 0)})
		sc := r.Scorecard
		row, ok := sc.ByAgent["agent"]
		if !ok {
			t.Fatalf("task %d: agent missing from the scorecard", i)
		}
		// The hand-computed expectation for this shape. The oracle
		// states the LAW, not the implementation's anchor: fails
		// before the final pass; a history with no pass has no
		// landing pass — every fail counts.
		judged := len(verdicts) > 0
		fails := 0
		if k := lastIndex(verdicts, "pass"); k < 0 {
			for _, v := range verdicts {
				if v == "fail" {
					fails++
				}
			}
		} else {
			for _, v := range verdicts[:k] {
				if v == "fail" {
					fails++
				}
			}
		}
		wantFirstPass := judged && kicks == 0 && fails == 0
		gotFirstPass := deref0(row.FirstPass)
		if judged {
			if gotFirstPass != 1 && wantFirstPass {
				t.Fatalf("task %d: rework-free judged done not first-pass (kicks %d, verdicts %v)", i, kicks, verdicts)
			}
			if gotFirstPass == 1 && (kicks > 0 || fails > 0) {
				t.Fatalf("task %d: reworked done counted first-pass (kicks %d, fails %d, verdicts %v) — the law is broken", i, kicks, fails, verdicts)
			}
		} else {
			if gotFirstPass != 0 {
				t.Fatalf("task %d: unreviewed done counted first-pass", i)
			}
		}
		if row.Judged == nil || *row.Judged != boolInt(judged) {
			t.Fatalf("task %d: judged = %v, want %v (verdicts %v)", i, row.Judged, judged, verdicts)
		}
		if row.Unreviewed == nil || *row.Unreviewed != boolInt(!judged) {
			t.Fatalf("task %d: unreviewed = %v, want %v", i, row.Unreviewed, !judged)
		}
	}
}

func otherVerdict(v string) string {
	if v == "pass" {
		return "fail"
	}
	return "pass"
}

func boolInt(b bool) int {
	if b {
		return 1
	}
	return 0
}

// randomTask builds one task's full history: claimed by "agent", the
// given kicks (each a review→active reject), the given verdict
// sequence, and a final approval to done — the shape the property
// walk exercises.
func randomTask(i, kicks int, verdicts []string) ([]model.Task, []model.Event) {
	key := "R" + itoa(i)
	tasks := []model.Task{
		{Key: key, Board: "fx", Title: key, Status: "done", Assignee: "agent", CreatedAt: fxT(1, 0)},
	}
	events := []model.Event{
		fxEvent(1, fxT(1, 0), key, string(model.EventTaskCreated), "a", ""),
		fxMove(2, fxT(1, 1), key, string(model.EventTaskMoved), "a", "backlog", "ready"),
		fxMove(3, fxT(1, 2), key, string(model.EventClaimed), "agent", "ready", "in_progress"),
	}
	seq := int64(4)
	// Each kick: into review, then rejected back to active.
	for k := 0; k < kicks; k++ {
		events = append(events,
			fxMove(seq, fxT(1, 6), key, string(model.EventTaskMoved), "agent", "in_progress", "review"),
			fxMove(seq+1, fxT(1, 12), key, string(model.EventRejected), "dave", "review", "in_progress"),
		)
		seq += 2
	}
	// The verdict sequence on the task's PR fact (each transition's
	// from is the previous verdict; the first is "" — unreported).
	for i, v := range verdicts {
		from := ""
		if i > 0 {
			from = verdicts[i-1]
		}
		events = append(events, fxVerdict(seq, fxT(2, 0), key, "dave", from, v))
		seq++
	}
	// The final submit and approval.
	events = append(events,
		fxMove(seq, fxT(2, 6), key, string(model.EventTaskMoved), "agent", "in_progress", "review"),
		fxMove(seq+1, fxT(3, 0), key, string(model.EventApproved), "dave", "review", "done"),
	)
	return tasks, events
}

func itoa(i int) string {
	if i == 0 {
		return "0"
	}
	s := ""
	for i > 0 {
		s = string(rune('0'+i%10)) + s
		i /= 10
	}
	return s
}

// The rework law, edge side: a fail reported AFTER the final pass is
// not rework of the pass that landed the row — only the fails BEFORE
// the last pass count.
func TestScorecardFailAfterFinalPassNotCounted(t *testing.T) {
	key := "T1"
	tasks := []model.Task{
		{Key: key, Board: "fx", Title: "t1", Status: "done", Assignee: "agent", CreatedAt: fxT(1, 0)},
	}
	events := []model.Event{
		fxEvent(1, fxT(1, 0), key, string(model.EventTaskCreated), "a", ""),
		fxMove(2, fxT(1, 1), key, string(model.EventTaskMoved), "a", "backlog", "ready"),
		fxMove(3, fxT(1, 2), key, string(model.EventClaimed), "agent", "ready", "in_progress"),
		fxMove(4, fxT(1, 6), key, string(model.EventTaskMoved), "agent", "in_progress", "review"),
		fxVerdict(5, fxT(2, 0), key, "dave", "", "fail"),
		fxVerdict(6, fxT(2, 6), key, "dave", "fail", "pass"),
		fxMove(7, fxT(2, 12), key, string(model.EventApproved), "dave", "review", "done"),
		fxVerdict(8, fxT(3, 0), key, "dave", "pass", "fail"), // after the done: not rework of the pass
	}
	r := Compose("fx", &model.W2ReviewGated, tasks, events, Window{Until: fxT(4, 0)})
	row, ok := r.Scorecard.ByAgent["agent"]
	if !ok {
		t.Fatal("agent missing from the scorecard")
	}
	if deref0(row.Judged) != 1 || deref0(row.FailVerdicts) != 1 || deref0(row.FirstPass) != 0 {
		t.Fatalf("row = %+v, want judged 1 · fails 1 (the pre-pass fail only) · first-pass 0", row)
	}
}

// The rework law, no-pass edge: a done judged fail and never pass has
// no landing pass — every fail counts, and the done is not a first
// pass. Reachable on the real paths: merge-then-approve (the PR merges
// despite the fail verdict — the superseded-review end — and the row is
// approved) and the operator's forced move review → done.
func TestScorecardFailOnlyDoneNotFirstPass(t *testing.T) {
	key := "T1"
	tasks := []model.Task{
		{Key: key, Board: "fx", Title: "t1", Status: "done", Assignee: "agent", CreatedAt: fxT(1, 0)},
	}
	events := []model.Event{
		fxEvent(1, fxT(1, 0), key, string(model.EventTaskCreated), "a", ""),
		fxMove(2, fxT(1, 1), key, string(model.EventTaskMoved), "a", "backlog", "ready"),
		fxMove(3, fxT(1, 2), key, string(model.EventClaimed), "agent", "ready", "in_progress"),
		fxMove(4, fxT(1, 6), key, string(model.EventTaskMoved), "agent", "in_progress", "review"),
		fxVerdict(5, fxT(2, 0), key, "dave", "", "fail"),
		fxMove(6, fxT(2, 6), key, string(model.EventApproved), "dave", "review", "done"),
	}
	r := Compose("fx", &model.W2ReviewGated, tasks, events, Window{Until: fxT(3, 0)})
	row, ok := r.Scorecard.ByAgent["agent"]
	if !ok {
		t.Fatal("agent missing from the scorecard")
	}
	if deref0(row.Judged) != 1 || deref0(row.FailVerdicts) != 1 || deref0(row.FirstPass) != 0 {
		t.Fatalf("row = %+v, want judged 1 · fails 1 (no pass landed — every fail counts) · first-pass 0", row)
	}
}

// The attribution law, edge side: a done with no holder (the board's
// own act — the reflex advance of an unclaimed row) counts in the
// report's Done but credits no agent; no empty-name row appears.
func TestScorecardUnattributableDone(t *testing.T) {
	key := "T1"
	tasks := []model.Task{
		{Key: key, Board: "fx", Title: "t1", Status: "done", CreatedAt: fxT(1, 0)},
	}
	events := []model.Event{
		fxEvent(1, fxT(1, 0), key, string(model.EventTaskCreated), "a", ""),
		fxMove(2, fxT(1, 1), key, string(model.EventTaskMoved), "a", "backlog", "ready"),
		fxMove(3, fxT(2, 0), key, string(model.EventTaskMoved), "board", "ready", "review"), // the reflex: no claim
		fxMove(4, fxT(2, 6), key, string(model.EventApproved), "dave", "review", "done"),
	}
	r := Compose("fx", &model.W2ReviewGated, tasks, events, Window{Until: fxT(3, 0)})
	if r.Done != 1 {
		t.Fatalf("done = %d, want 1", r.Done)
	}
	if len(r.Scorecard.ByAgent) != 0 {
		t.Fatalf("by_agent = %v, want empty (the done credits no agent)", r.Scorecard.ByAgent)
	}
}

// The no-wall-clock law: the same inputs give the same scorecard,
// byte for byte.
func TestScorecardDeterministic(t *testing.T) {
	tasks, events := fxBBoard()
	a := Compose("fx", &model.W2ReviewGated, tasks, events, Window{Until: fxT(5, 0)}).Scorecard
	b := Compose("fx", &model.W2ReviewGated, tasks, events, Window{Until: fxT(5, 0)}).Scorecard
	if !reflect.DeepEqual(a, b) {
		t.Fatalf("scorecards differ across identical runs:\n%+v\n%+v", a, b)
	}
}

// The window law: the window selects which dones count; a counted
// done's rework is full-history (the pre-window kick of T2's shape
// still bars first-pass), while the per-agent kicks column is
// window-scoped (the pre-window kick is not in it).
func TestScorecardWindowScope(t *testing.T) {
	key := "T1"
	tasks := []model.Task{
		{Key: key, Board: "fx", Title: "t1", Status: "done", Assignee: "agent", CreatedAt: fxT(1, 0)},
	}
	events := []model.Event{
		fxEvent(1, fxT(1, 0), key, string(model.EventTaskCreated), "a", ""),
		fxMove(2, fxT(1, 1), key, string(model.EventTaskMoved), "a", "backlog", "ready"),
		fxMove(3, fxT(1, 2), key, string(model.EventClaimed), "agent", "ready", "in_progress"),
		fxMove(4, fxT(1, 6), key, string(model.EventTaskMoved), "agent", "in_progress", "review"),
		fxMove(5, fxT(1, 12), key, string(model.EventRejected), "dave", "review", "in_progress"), // BEFORE the window
		fxMove(6, fxT(1, 18), key, string(model.EventTaskMoved), "agent", "in_progress", "review"),
		fxVerdict(7, fxT(2, 0), key, "dave", "", "pass"),
		fxMove(8, fxT(2, 6), key, string(model.EventApproved), "dave", "review", "done"), // IN the window
	}
	since := fxT(2, 0)
	r := Compose("fx", &model.W2ReviewGated, tasks, events, Window{Since: &since, Until: fxT(3, 0)})
	if r.Done != 1 {
		t.Fatalf("done = %d, want 1 (the in-window approval)", r.Done)
	}
	row, ok := r.Scorecard.ByAgent["agent"]
	if !ok {
		t.Fatal("agent missing from the scorecard")
	}
	if deref0(row.Kicks) != 0 {
		t.Fatalf("kicks = %d, want 0 (the kick is before the window — the column is window-scoped)", deref0(row.Kicks))
	}
	if deref0(row.Judged) != 1 || deref0(row.FirstPass) != 0 {
		t.Fatalf("row = %+v, want judged 1 · first-pass 0 (the full-history kick bars it)", row)
	}
}

// The deterministic text: the fixed line set, the exact numbers.
func TestScorecardText(t *testing.T) {
	tasks, events := fxBBoard()
	r := Compose("fx", &model.W2ReviewGated, tasks, events, Window{Until: fxT(5, 0)})
	text := r.Text()
	for _, want := range []string{
		"scorecard (gated):",
		"alice: done 2 · kicks 0 · fails 0 · first-pass 2/2 (100.00%) · unreviewed 0 · low sample · cycle n 2 · p50 28.00h · p90 52.00h · held 1 · in-review 0 · oldest T6 (48.00h)",
		"bob: done 2 · kicks 1 · fails 1 · first-pass 0/1 (0.00%) · unreviewed 1 · low sample · cycle n 2 · p50 52.00h · p90 70.00h · held 0 · in-review 1",
		"carol: done 0 · kicks 1 · fails 0 · first-pass 0/0 (n/a) · unreviewed 0 · low sample · cycle none · held 0 · in-review 0",
	} {
		if !contains(text, want) {
			t.Fatalf("text missing %q:\n%s", want, text)
		}
	}
}

// The W1 text: the quality columns n/a, the done/cycle/load stand.
func TestScorecardTextNoGate(t *testing.T) {
	tasks, events := fxBBoard()
	r := Compose("fx", &model.W1Default, tasks, events, Window{Until: fxT(5, 0)})
	text := r.Text()
	for _, want := range []string{
		"scorecard (no review gate — quality n/a):",
		"alice: done 2 · cycle n 2 · p50 28.00h · p90 52.00h · held 1 · in-review 0 · oldest T6 (48.00h) · low sample",
		"bob: done 2 · cycle n 2 · p50 52.00h · p90 70.00h · held 0 · in-review 1 · low sample",
	} {
		if !contains(text, want) {
			t.Fatalf("text missing %q:\n%s", want, text)
		}
	}
}
