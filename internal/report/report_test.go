// SPDX-License-Identifier: AGPL-3.0-only

// report_test.go — the LIA-247 acceptance pin: a fixture board with a
// known event history returns hand-computed lead/cycle values.
//
// The fixture (all times UTC, workflow W1Default):
//
//	T1 created 01-01T00 · active 01-01T02 · done 01-01T06 (alice)
//	T2 created 01-01T10 · active 01-02T01 · done 01-02T09 (bob)
//	T3 created 01-02T00 · active 01-02T02 · done 01-03T03 (alice)
//	T4 created 01-03T00 · active 01-03T01 · cancelled 01-03T05 (bob)
//	T5 created 01-01T05 · active 01-01T07 · blocked 01-01T08 (open)
//	T6 created 01-04T00 · ready (open)
//
// Hand-computed, window [all history → 01-04T12]:
//
//	done 3 · cancelled 1
//	lead  values 6, 23, 27 → sorted 6, 23, 27 → p50 23 · p90 27
//	cycle values 4, 8, 25  → sorted 4, 8, 25  → p50 8  · p90 25
//	per day 01-01: 1 · 01-02: 1 · 01-03: 1
//	alice done 2: lead 6, 27 (p50 6 · p90 27) · cycle 4, 25 (p50 4 · p90 25)
//	bob   done 1: lead 23 · cycle 8
//	oldest waiting T5 (blocked), age 01-04T12 − 01-01T05 = 79h
//	tasks ordered by done_at: T1, T2, T3
package report

import (
	"testing"
	"time"

	"github.com/Greg-GB/liaisely/internal/model"
)

var fxUTC = time.UTC

func fxT(day, hour int) time.Time {
	return time.Date(2026, 1, day, hour, 0, 0, 0, fxUTC)
}

func fxKey(s string) *string { return &s }

func fxEvent(seq int64, at time.Time, key, kind, actor, to string) model.Event {
	data := map[string]any{}
	if to != "" {
		data["to"] = to
	}
	return model.Event{
		Seq:   seq,
		At:    at,
		Board: "fx",
		Task:  fxKey(key),
		Kind:  model.EventKind(kind),
		Actor: actor,
		Data:  data,
	}
}

// fxBoard is the fixture above: the current task rows and the full event
// history (seq order).
func fxBoard() ([]model.Task, []model.Event) {
	tasks := []model.Task{
		{Key: "T1", Board: "fx", Title: "t1", Status: "done", CreatedAt: fxT(1, 0)},
		{Key: "T2", Board: "fx", Title: "t2", Status: "done", CreatedAt: fxT(1, 10)},
		{Key: "T3", Board: "fx", Title: "t3", Status: "done", CreatedAt: fxT(2, 0)},
		{Key: "T4", Board: "fx", Title: "t4", Status: "cancelled", CreatedAt: fxT(3, 0)},
		{Key: "T5", Board: "fx", Title: "t5", Status: "blocked", CreatedAt: fxT(1, 5)},
		{Key: "T6", Board: "fx", Title: "t6", Status: "ready", CreatedAt: fxT(4, 0)},
	}
	events := []model.Event{
		fxEvent(1, fxT(1, 0), "T1", string(model.EventTaskCreated), "a", ""),
		fxEvent(2, fxT(1, 1), "T1", string(model.EventTaskMoved), "a", "ready"),
		fxEvent(3, fxT(1, 2), "T1", string(model.EventClaimed), "a", "in_progress"),
		fxEvent(4, fxT(1, 6), "T1", string(model.EventTaskMoved), "alice", "done"),
		fxEvent(5, fxT(1, 5), "T5", string(model.EventTaskCreated), "a", ""),
		fxEvent(6, fxT(1, 6), "T5", string(model.EventTaskMoved), "a", "ready"),
		fxEvent(7, fxT(1, 7), "T5", string(model.EventClaimed), "a", "in_progress"),
		fxEvent(8, fxT(1, 8), "T5", string(model.EventTaskMoved), "a", "blocked"),
		fxEvent(9, fxT(1, 10), "T2", string(model.EventTaskCreated), "a", ""),
		fxEvent(10, fxT(1, 11), "T2", string(model.EventTaskMoved), "a", "ready"),
		fxEvent(11, fxT(2, 1), "T2", string(model.EventClaimed), "a", "in_progress"),
		fxEvent(12, fxT(2, 9), "T2", string(model.EventTaskMoved), "bob", "done"),
		fxEvent(13, fxT(2, 0), "T3", string(model.EventTaskCreated), "a", ""),
		fxEvent(14, fxT(2, 1), "T3", string(model.EventTaskMoved), "a", "ready"),
		fxEvent(15, fxT(2, 2), "T3", string(model.EventClaimed), "a", "in_progress"),
		fxEvent(16, fxT(3, 3), "T3", string(model.EventTaskMoved), "alice", "done"),
		fxEvent(17, fxT(3, 0), "T4", string(model.EventTaskCreated), "a", ""),
		fxEvent(18, fxT(3, 1), "T4", string(model.EventTaskMoved), "a", "ready"),
		fxEvent(19, fxT(3, 2), "T4", string(model.EventClaimed), "a", "in_progress"),
		fxEvent(20, fxT(3, 5), "T4", string(model.EventTaskMoved), "bob", "cancelled"),
		fxEvent(21, fxT(4, 0), "T6", string(model.EventTaskCreated), "a", ""),
		fxEvent(22, fxT(4, 1), "T6", string(model.EventTaskMoved), "a", "ready"),
	}
	return tasks, events
}

// The acceptance pin: hand-computed values, full history.
func TestReportHandComputed(t *testing.T) {
	wf := model.W1Default
	tasks, events := fxBoard()
	w := Window{Until: fxT(4, 12)}
	r := Compose("fx", &wf, tasks, events, w)

	if r.Done != 3 || r.Cancelled != 1 {
		t.Fatalf("done/cancelled = %d/%d, want 3/1", r.Done, r.Cancelled)
	}
	if r.Lead.N != 3 || r.Lead.P50H != 23 || r.Lead.P90H != 27 {
		t.Fatalf("lead = %+v, want n 3 · p50 23 · p90 27", r.Lead)
	}
	if r.Cycle.N != 3 || r.Cycle.P50H != 8 || r.Cycle.P90H != 25 {
		t.Fatalf("cycle = %+v, want n 3 · p50 8 · p90 25", r.Cycle)
	}
	wantDay := map[string]int{"2026-01-01": 1, "2026-01-02": 1, "2026-01-03": 1}
	if len(r.DonePerDay) != len(wantDay) {
		t.Fatalf("done_per_day = %v, want %v", r.DonePerDay, wantDay)
	}
	for d, n := range wantDay {
		if r.DonePerDay[d] != n {
			t.Fatalf("done_per_day[%s] = %d, want %d (all: %v)", d, r.DonePerDay[d], n, r.DonePerDay)
		}
	}
	if len(r.ByAgent) != 2 {
		t.Fatalf("by_agent = %v, want alice + bob", r.ByAgent)
	}
	al := r.ByAgent["alice"]
	if al.Done != 2 || al.Lead.P50H != 6 || al.Lead.P90H != 27 ||
		al.Cycle.P50H != 4 || al.Cycle.P90H != 25 {
		t.Fatalf("alice = %+v, want done 2 · lead p50 6 p90 27 · cycle p50 4 p90 25", al)
	}
	bo := r.ByAgent["bob"]
	if bo.Done != 1 || bo.Lead.P50H != 23 || bo.Lead.P90H != 23 || bo.Cycle.P50H != 8 {
		t.Fatalf("bob = %+v, want done 1 · lead 23 · cycle 8", bo)
	}
	if r.OldestWaiting == nil || r.OldestWaiting.Key != "T5" ||
		r.OldestWaiting.Status != "blocked" || r.OldestWaiting.AgeH != 79 {
		t.Fatalf("oldest waiting = %+v, want T5 (blocked, 79h)", r.OldestWaiting)
	}
	if len(r.Tasks) != 3 {
		t.Fatalf("tasks = %d rows, want 3", len(r.Tasks))
	}
	wantTasks := []TaskTimes{
		{Key: "T1", Actor: "alice", Status: "done", DoneAt: fxT(1, 6), LeadH: 6, CycleH: ptr(4)},
		{Key: "T2", Actor: "bob", Status: "done", DoneAt: fxT(2, 9), LeadH: 23, CycleH: ptr(8)},
		{Key: "T3", Actor: "alice", Status: "done", DoneAt: fxT(3, 3), LeadH: 27, CycleH: ptr(25)},
	}
	for i, want := range wantTasks {
		got := r.Tasks[i]
		if got.Key != want.Key || got.Actor != want.Actor || got.Status != want.Status ||
			!got.DoneAt.Equal(want.DoneAt) || got.LeadH != want.LeadH {
			t.Fatalf("task[%d] = %+v, want %+v", i, got, want)
		}
		if got.CycleH == nil || *got.CycleH != *want.CycleH {
			t.Fatalf("task[%d] cycle = %v, want %v", i, got.CycleH, want.CycleH)
		}
	}
}

// The window selects which completions count; the times are still
// measured against the full history (T2's created is before the window).
func TestReportWindowFilter(t *testing.T) {
	wf := model.W1Default
	tasks, events := fxBoard()
	since := fxT(2, 0)
	w := Window{Since: &since, Until: fxT(4, 12)}
	r := Compose("fx", &wf, tasks, events, w)

	if r.Done != 2 || r.Cancelled != 1 {
		t.Fatalf("done/cancelled = %d/%d, want 2/1 (T2, T3 done; T4 cancelled in window)", r.Done, r.Cancelled)
	}
	// T1's completion (01-01T06) is before the window: out.
	if r.Lead.N != 2 || r.Lead.P50H != 23 || r.Lead.P90H != 27 {
		t.Fatalf("lead = %+v, want n 2 · p50 23 · p90 27 (full-history values of T2, T3)", r.Lead)
	}
	if r.Cycle.N != 2 || r.Cycle.P50H != 8 || r.Cycle.P90H != 25 {
		t.Fatalf("cycle = %+v, want n 2 · p50 8 · p90 25", r.Cycle)
	}
	if len(r.DonePerDay) != 2 || r.DonePerDay["2026-01-02"] != 1 || r.DonePerDay["2026-01-03"] != 1 {
		t.Fatalf("done_per_day = %v, want 01-02:1 · 01-03:1", r.DonePerDay)
	}
	if r.ByAgent["alice"].Done != 1 || r.ByAgent["bob"].Done != 1 {
		t.Fatalf("by_agent = %v, want one each", r.ByAgent)
	}
	// The snapshot half is window-independent: T5 is still the oldest wait.
	if r.OldestWaiting == nil || r.OldestWaiting.Key != "T5" || r.OldestWaiting.AgeH != 79 {
		t.Fatalf("oldest waiting = %+v, want T5 (79h at 01-04T12)", r.OldestWaiting)
	}
}

// An empty board: zeros, an (empty) task list, no oldest-waiting row.
func TestReportEmpty(t *testing.T) {
	wf := model.W1Default
	w := Window{Until: fxT(4, 12)}
	r := Compose("fx", &wf, nil, nil, w)
	if r.Done != 0 || r.Cancelled != 0 || r.Lead.N != 0 || r.Cycle.N != 0 {
		t.Fatalf("report = %+v, want all zeros", r)
	}
	if len(r.Tasks) != 0 || len(r.DonePerDay) != 0 {
		t.Fatalf("tasks/done_per_day = %d/%d, want 0/0", len(r.Tasks), len(r.DonePerDay))
	}
	if r.ByAgent != nil || r.OldestWaiting != nil {
		t.Fatalf("by_agent/oldest = %v/%v, want nil/nil", r.ByAgent, r.OldestWaiting)
	}
	// The scorecard is always present (the gate state is the answer);
	// on an empty board it has no agent rows.
	if r.Scorecard == nil || r.Scorecard.Gated || len(r.Scorecard.ByAgent) != 0 {
		t.Fatalf("scorecard = %+v, want non-nil, ungated, no rows", r.Scorecard)
	}
}

// A completion that never entered an active status: the lead is measured,
// the cycle is UNDEFINED (nil — not zero, not a missing row).
func TestReportCycleUndefined(t *testing.T) {
	wf := model.W1Default
	tasks := []model.Task{
		{Key: "T1", Board: "fx", Title: "t1", Status: "done", CreatedAt: fxT(1, 0)},
	}
	events := []model.Event{
		fxEvent(1, fxT(1, 0), "T1", string(model.EventTaskCreated), "a", ""),
		fxEvent(2, fxT(1, 1), "T1", string(model.EventTaskMoved), "a", "ready"),
		fxEvent(3, fxT(1, 12), "T1", string(model.EventTaskMoved), "carol", "done"),
	}
	w := Window{Until: fxT(1, 13)}
	r := Compose("fx", &wf, tasks, events, w)
	if r.Done != 1 {
		t.Fatalf("done = %d, want 1", r.Done)
	}
	if r.Tasks[0].CycleH != nil {
		t.Fatalf("cycle = %v, want nil (never active)", *r.Tasks[0].CycleH)
	}
	if r.Tasks[0].LeadH != 12 {
		t.Fatalf("lead = %v, want 12h", r.Tasks[0].LeadH)
	}
	if r.Cycle.N != 0 {
		t.Fatalf("cycle percentiles = %+v, want empty", r.Cycle)
	}
	if r.Lead.N != 1 || r.Lead.P50H != 12 {
		t.Fatalf("lead percentiles = %+v, want n 1 · 12h", r.Lead)
	}
}

// The review-gated path: an approval is ONE event (kind approved, data
// carries to) and lands the row on done — the approver is credited.
func TestReportApprovedPath(t *testing.T) {
	wf := model.W2ReviewGated
	tasks := []model.Task{
		{Key: "T1", Board: "fx", Title: "t1", Status: "done", CreatedAt: fxT(1, 0)},
	}
	events := []model.Event{
		fxEvent(1, fxT(1, 0), "T1", string(model.EventTaskCreated), "a", ""),
		fxEvent(2, fxT(1, 2), "T1", string(model.EventTaskMoved), "alice", "in_progress"),
		fxEvent(3, fxT(2, 0), "T1", string(model.EventTaskMoved), "alice", "review"),
		fxEvent(4, fxT(2, 6), "T1", string(model.EventApproved), "boss", "done"),
	}
	w := Window{Until: fxT(2, 7)}
	r := Compose("fx", &wf, tasks, events, w)
	if r.Done != 1 {
		t.Fatalf("done = %d, want 1 (the approved landing)", r.Done)
	}
	if r.Tasks[0].Actor != "boss" || r.Tasks[0].LeadH != 30 || r.Tasks[0].CycleH == nil || *r.Tasks[0].CycleH != 28 {
		t.Fatalf("task = %+v, want boss · lead 30h · cycle 28h", r.Tasks[0])
	}
	if r.ByAgent["boss"].Done != 1 {
		t.Fatalf("by_agent = %v, want boss credited", r.ByAgent)
	}
}

// The deterministic text: the fixed line set with the exact numbers.
func TestReportText(t *testing.T) {
	wf := model.W1Default
	tasks, events := fxBoard()
	r := Compose("fx", &wf, tasks, events, Window{Until: fxT(4, 12)})
	text := r.Text()
	for _, want := range []string{
		"board: fx · window: all history",
		"done 3 · cancelled 1",
		"lead: n 3 · p50 23.00h · p90 27.00h",
		"cycle: n 3 · p50 8.00h · p90 25.00h",
		"throughput: 2026-01-01 1 · 2026-01-02 1 · 2026-01-03 1",
		"agents: alice 2 · bob 1",
		"oldest waiting: T5 (blocked, 79.00h)",
		"T1 · alice · 2026-01-01T06:00:00Z · lead 6.00h · cycle 4.00h",
	} {
		if !contains(text, want) {
			t.Fatalf("text missing %q:\n%s", want, text)
		}
	}
}

func ptr(v float64) *float64 { return &v }

func contains(haystack, needle string) bool {
	for i := 0; i+len(needle) <= len(haystack); i++ {
		if haystack[i:i+len(needle)] == needle {
			return true
		}
	}
	return false
}
