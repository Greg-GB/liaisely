// SPDX-License-Identifier: AGPL-3.0-only

// Package report — the time-series half of the board's deterministic
// rollup (LIA-247).
//
// digest is the snapshot (what the board looks like now); report is the
// trend (how long tasks wait in ready, how fast agents clear in_progress,
// whether throughput is moving). The same deterministic law as digest: a
// pure function of board state with exact numbers, no LLM — the report
// is numbers, not a prose layer.
//
// Compose replays the gapless event log in ONE pass (O(n), no per-task
// rescans) and answers from the replay:
//
//   - per done task: lead time (created → done) and cycle time
//     (first active → done)
//   - per agent and board: p50/p90 of both, done count per day
//     (throughput), the oldest still-waiting row
//
// The window selects WHICH completions count (inclusive on both ends,
// the digest convention); each counted task's times are measured against
// its FULL history — created/first-active before the window are honored.
//
// Cancellation: a landing on an end status other than the primary end is
// a cancellation — EXCLUDED from the time stats (lead/cycle, percentiles,
// throughput) and counted separately in `cancelled` (the documented
// choice for the task's "excluded or a separate count" clause).
package report

import (
	"math"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/Greg-GB/liaisely/internal/model"
)

// Window is one report window. Since == nil means the full history.
// Inclusion is inclusive on both ends: Since <= At <= Until.
type Window struct {
	Since *time.Time `json:"since,omitempty"`
	Until time.Time  `json:"until"`
}

// Percentiles is the p50/p90 of a duration series, in hours.
//
// Percentiles are NEAREST-RANK on the sorted values (deterministic and
// hand-computable): with the n values sorted ascending, p is the
// ceil(p/100·n)-th smallest value (1-based). N is the series length;
// N = 0 is the empty series (both ranks 0).
type Percentiles struct {
	N    int     `json:"n"`
	P50H float64 `json:"p50_h"`
	P90H float64 `json:"p90_h"`
}

// TaskTimes is one completion in the window: the per-done-task half of
// the report. Lead is created → done; Cycle is first active → done.
// CycleH is nil when the task never entered an active status before done
// (undefined — not zero, not omitted from the row).
type TaskTimes struct {
	Key    string    `json:"key"`
	Actor  string    `json:"actor"`  // the done event's actor
	Status string    `json:"status"` // the end status landed on
	DoneAt time.Time `json:"done_at"`
	LeadH  float64   `json:"lead_h"`
	CycleH *float64  `json:"cycle_h"`
}

// OldestWaiting is the open (non-terminal) task that has existed longest,
// its current status, and its age at the window's end — the stall the
// per-status counts smooth over.
type OldestWaiting struct {
	Key    string  `json:"key"`
	Status string  `json:"status"`
	AgeH   float64 `json:"age_h"`
}

// AgentReport is one actor's completions (credited by the done event's
// actor — on a review-gated board the approver, whose event lands the
// row on done).
type AgentReport struct {
	Done  int         `json:"done"`
	Lead  Percentiles `json:"lead"`
	Cycle Percentiles `json:"cycle"`
}

// Report is the deterministic time-series rollup of one board.
//
// Current-state field (a snapshot at Until):
//
//	OldestWaiting — the oldest non-terminal task and its age
//
// Window fields (event-log replay over the window):
//
//	Done/Cancelled — completions in the window (cancelled = a non-primary
//	                 end landing; excluded from the time stats, counted
//	                 here)
//	Lead/Cycle     — p50/p90 over the window's completions
//	DonePerDay     — throughput: the UTC day → done count
//	ByAgent        — per-actor done count + p50/p90 of both
//	Tasks          — every completion in the window, with its times
//
// The scorecard (LIA-747, scorecard.go): the per-agent quality rollup
// (dones, kicks, fail verdicts, first pass, the unreviewed, the
// current load) — the "how well" half beside the "how fast" half.
type Report struct {
	Board         string                 `json:"board"`
	Window        Window                 `json:"window"`
	Done          int                    `json:"done"`
	Cancelled     int                    `json:"cancelled"`
	Lead          Percentiles            `json:"lead"`
	Cycle         Percentiles            `json:"cycle"`
	DonePerDay    map[string]int         `json:"done_per_day"`
	ByAgent       map[string]AgentReport `json:"by_agent,omitempty"`
	Tasks         []TaskTimes            `json:"tasks"`
	OldestWaiting *OldestWaiting         `json:"oldest_waiting,omitempty"`
	Scorecard     *Scorecard             `json:"scorecard,omitempty"`
}

// Compose builds the report from board state. It is a pure function: no
// I/O, no clock (the window is the time), no side effects — the same
// inputs always give the same report (fixture-tested, exact values).
//
// The replay is one pass over the event log in seq order: created (the
// task-created event's instant — the durable source, a deleted row's history
// survives), first active (the first landing onto an active-role status:
// a task-moved or the claimed event — a claim is its own kind, carrying
// from/to in its data), and the completion (the first move/approval onto
// an end-role status). No task is ever rescanned.
func Compose(board string, wf *model.Workflow, tasks []model.Task, events []model.Event, w Window) Report {
	r := Report{
		Board:      board,
		Window:     w,
		DonePerDay: map[string]int{},
		Tasks:      []TaskTimes{},
	}

	// The workflow's role map: which statuses are active, in review,
	// and which end.
	active := map[string]bool{}
	review := map[string]bool{}
	end := map[string]bool{}
	roleOf := map[string]model.Role{}
	for _, s := range wf.Statuses {
		roleOf[s.Key] = s.Role
		switch s.Role {
		case model.RoleActive:
			active[s.Key] = true
		case model.RoleReview:
			review[s.Key] = true
		case model.RoleEnd:
			end[s.Key] = true
		}
	}
	primaryEnd, _ := wf.PrimaryEnd()

	// The single pass over the event log (the O(n) law). The scorecard
	// (LIA-747) rides this same pass: the holder tracking, the kick
	// detection, and the verdict collection are collected here, and
	// scorecardOf assembles them after the pass.
	st := map[string]*taskState{}
	inWindow := func(at time.Time) bool {
		if w.Since != nil && at.Before(*w.Since) {
			return false
		}
		return !at.After(w.Until)
	}
	// The per-agent kicks column is window-scoped; the per-task kick
	// count (first-pass) is full history (the report's full-history
	// law). The credit goes to the holder at the kick (the agent that
	// produced the sent-back work — the attribution law); a kick with
	// no holder is a board act — unattributable, credited to no one.
	agentKicks := map[string]int{}
	kick := func(ev model.Event, ts *taskState) {
		ts.kicks++
		if ts.holder != "" && inWindow(ev.At) {
			agentKicks[ts.holder]++
		}
	}
	for i := range events {
		ev := events[i]
		if ev.Task == nil {
			continue
		}
		key := *ev.Task
		data, _ := ev.Data.(map[string]any)
		from, _ := data["from"].(string)
		to, _ := data["to"].(string)
		switch ev.Kind {
		case model.EventTaskCreated:
			st[key] = &taskState{created: ev.At, createdSeen: true}
		case model.EventClaimed:
			// A claim is a holder change: the claimer holds the row
			// (a heartbeat re-claim is the same actor — idempotent).
			ts := st[key]
			if ts == nil {
				ts = &taskState{}
				st[key] = ts
			}
			ts.holder = ev.Actor
			if active[to] && ts.firstActive == nil {
				t := ev.At
				ts.firstActive = &t
			}
		case model.EventTaskHandover:
			// The handover moves the hold: the successor holds from
			// here (from/to are AGENT names — not status keys).
			if to == "" {
				continue
			}
			ts := st[key]
			if ts == nil {
				ts = &taskState{}
				st[key] = ts
			}
			ts.holder = to
		case model.EventClaimExpired:
			// The reaper clears the assignee (the row returns to
			// ready): the hold is gone.
			if ts, ok := st[key]; ok {
				ts.holder = ""
			}
		case model.EventTaskMoved, model.EventApproved, model.EventRejected:
			if to == "" {
				continue
			}
			ts := st[key]
			if ts == nil {
				ts = &taskState{}
				st[key] = ts
			}
			if active[to] && ts.firstActive == nil {
				t := ev.At
				ts.firstActive = &t
			}
			// A kick: review back to the active role (the reject, or
			// the operator's forced move).
			if review[from] && active[to] {
				kick(ev, ts)
			}
			if end[to] && ts.doneAt == nil {
				t := ev.At
				ts.doneAt = &t
				ts.doneActor = ev.Actor
				ts.doneStatus = to
				// The attribution law: the done credits the holder at
				// the done — captured before the transition below
				// clears the hold.
				ts.doneHolder = ts.holder
			}
			// The holder transition (the assignee lifecycle): ready
			// clears the hold (a release, an unblock, a fresh ready
			// row), end is terminal; active, review, and blocked keep
			// it (a kick keeps its assignee, a submit keeps the claim).
			switch roleOf[to] {
			case model.RoleReady, model.RoleEnd:
				ts.holder = ""
			}
		case model.EventPRFact:
			// A verdict transition: the discriminator is the note key
			// (the findings reference) WITHOUT the check key — a state
			// transition carries no note, a check observation carries
			// the check, and the diff/late-hold observations carry no
			// from/to at all. The verdict is pass|fail (validated at
			// write time — the report law).
			if _, hasNote := data["note"]; !hasNote {
				continue
			}
			if _, hasCheck := data["check"]; hasCheck {
				continue
			}
			v, _ := data["to"].(string)
			if v == "" {
				continue
			}
			ts := st[key]
			if ts == nil {
				ts = &taskState{}
				st[key] = ts
			}
			ts.verdicts = append(ts.verdicts, v)
		}
	}

	// The window's completions, from the replay.
	leadVals := []float64{}
	cycleVals := []float64{}
	agentLead := map[string][]float64{}
	agentCycle := map[string][]float64{}
	agentDone := map[string]int{}
	for key, ts := range st {
		if ts.doneAt == nil || !inWindow(*ts.doneAt) {
			continue
		}
		if ts.doneStatus != primaryEnd.Key {
			// A cancellation: out of the time stats, counted here.
			r.Cancelled++
			continue
		}
		r.Done++
		r.DonePerDay[ts.doneAt.UTC().Format("2006-01-02")]++
		agentDone[ts.doneActor]++
		row := TaskTimes{Key: key, Actor: ts.doneActor, Status: ts.doneStatus, DoneAt: ts.doneAt.UTC()}
		if ts.createdSeen {
			row.LeadH = round2(ts.doneAt.Sub(ts.created).Hours())
			leadVals = append(leadVals, row.LeadH)
			agentLead[ts.doneActor] = append(agentLead[ts.doneActor], row.LeadH)
		}
		if ts.firstActive != nil {
			c := round2(ts.doneAt.Sub(*ts.firstActive).Hours())
			row.CycleH = &c
			cycleVals = append(cycleVals, c)
			agentCycle[ts.doneActor] = append(agentCycle[ts.doneActor], c)
		}
		r.Tasks = append(r.Tasks, row)
	}
	if len(agentDone) > 0 {
		r.ByAgent = map[string]AgentReport{}
		for a := range agentDone {
			r.ByAgent[a] = AgentReport{
				Done:  agentDone[a],
				Lead:  percentiles(agentLead[a]),
				Cycle: percentiles(agentCycle[a]),
			}
		}
	}
	r.Lead = percentiles(leadVals)
	r.Cycle = percentiles(cycleVals)
	sort.Slice(r.Tasks, func(i, j int) bool {
		if !r.Tasks[i].DoneAt.Equal(r.Tasks[j].DoneAt) {
			return r.Tasks[i].DoneAt.Before(r.Tasks[j].DoneAt)
		}
		return r.Tasks[i].Key < r.Tasks[j].Key
	})

	// The snapshot half: the oldest still-waiting row (open = non-terminal
	// at the window's end; age measured at Until, the digest convention).
	var oldest *model.Task
	for i := range tasks {
		t := tasks[i]
		ws, ok := wf.Status(t.Status)
		if !ok || ws.Role == model.RoleEnd {
			continue
		}
		if oldest == nil || t.CreatedAt.Before(oldest.CreatedAt) ||
			(t.CreatedAt.Equal(oldest.CreatedAt) && t.Key < oldest.Key) {
			tt := t
			oldest = &tt
		}
	}
	if oldest != nil {
		ageH := w.Until.Sub(oldest.CreatedAt).Hours()
		if ageH < 0 {
			ageH = 0
		}
		r.OldestWaiting = &OldestWaiting{
			Key:    oldest.Key,
			Status: oldest.Status,
			AgeH:   round2(ageH),
		}
	}
	// The scorecard (LIA-747): the per-agent quality rollup, from the
	// same replay (the laws in scorecard.go).
	r.Scorecard = scorecardOf(wf, tasks, st, agentKicks, w)
	return r
}

// percentiles takes the p50/p90 of a duration series (hours) — see
// Percentiles for the nearest-rank law.
func percentiles(vals []float64) Percentiles {
	if len(vals) == 0 {
		return Percentiles{}
	}
	sorted := make([]float64, 0, len(vals))
	sorted = append(sorted, vals...)
	sort.Float64s(sorted)
	return Percentiles{N: len(sorted), P50H: rank(sorted, 50), P90H: rank(sorted, 90)}
}

// rank is the nearest-rank percentile (1-based): the ceil(p/100·n)-th
// smallest of the sorted values, in integer math.
func rank(sorted []float64, p int) float64 {
	k := (p*len(sorted) + 99) / 100
	if k < 1 {
		k = 1
	}
	if k > len(sorted) {
		k = len(sorted)
	}
	return sorted[k-1]
}

// round2 is the two-decimal-hour convention (the digest's ageH rounding):
// the report shows hours, never sub-minute fractions.
func round2(h float64) float64 { return math.Round(h*100) / 100 }

// Text renders the report deterministically: a fixed line set, sorted
// keys, the exact numbers. No LLM is in the path (the law).
func (r Report) Text() string {
	var b strings.Builder
	b.WriteString("board: " + r.Board)
	if r.Window.Since == nil {
		b.WriteString(" · window: all history")
	} else {
		b.WriteString(" · window " + r.Window.Since.Format(time.RFC3339) + "→" +
			r.Window.Until.Format(time.RFC3339))
	}
	b.WriteString("\ndone " + strconv.Itoa(r.Done) + " · cancelled " + strconv.Itoa(r.Cancelled))
	b.WriteString("\nlead: " + pctLine(r.Lead))
	b.WriteString("\ncycle: " + pctLine(r.Cycle))
	b.WriteString("\nthroughput: " + dayLine(r.DonePerDay))
	if len(r.ByAgent) > 0 {
		b.WriteString("\nagents: " + agentLine(r.ByAgent))
	}
	if r.Scorecard != nil && len(r.Scorecard.ByAgent) > 0 {
		b.WriteString("\n" + r.Scorecard.textSection())
	}
	if r.OldestWaiting != nil {
		b.WriteString("\noldest waiting: " + r.OldestWaiting.Key + " (" + r.OldestWaiting.Status +
			", " + strconv.FormatFloat(r.OldestWaiting.AgeH, 'f', 2, 64) + "h)")
	}
	for i := range r.Tasks {
		tt := r.Tasks[i]
		cyc := "undefined"
		if tt.CycleH != nil {
			cyc = strconv.FormatFloat(*tt.CycleH, 'f', 2, 64) + "h"
		}
		b.WriteString("\n" + tt.Key + " · " + tt.Actor + " · " + tt.DoneAt.Format(time.RFC3339) +
			" · lead " + strconv.FormatFloat(tt.LeadH, 'f', 2, 64) + "h · cycle " + cyc)
	}
	return b.String()
}

func pctLine(p Percentiles) string {
	if p.N == 0 {
		return "none"
	}
	return "n " + strconv.Itoa(p.N) +
		" · p50 " + strconv.FormatFloat(p.P50H, 'f', 2, 64) + "h" +
		" · p90 " + strconv.FormatFloat(p.P90H, 'f', 2, 64) + "h"
}

func dayLine(m map[string]int) string {
	if len(m) == 0 {
		return "none"
	}
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	parts := make([]string, len(keys))
	for i, k := range keys {
		parts[i] = k + " " + strconv.Itoa(m[k])
	}
	return strings.Join(parts, " · ")
}

func agentLine(m map[string]AgentReport) string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	parts := make([]string, len(keys))
	for i, k := range keys {
		parts[i] = k + " " + strconv.Itoa(m[k].Done)
	}
	return strings.Join(parts, " · ")
}
