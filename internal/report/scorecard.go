// SPDX-License-Identifier: AGPL-3.0-only

// scorecard.go — the per-agent scorecard (LIA-747): the "how well" half
// of the report.
//
// The report answers "how fast" (lead/cycle, throughput); the scorecard
// answers "how well": which agents get approved without rework, which
// get sent back, and what they are holding right now.
//
// The computation is the report's own one-pass replay (Compose extends
// the pass with the holder tracking, the kick detection, and the
// verdict collection, then calls scorecardOf) — no second scan, the
// O(n) law. It is a pure function of (event log, current tasks,
// window): no wall clock, no I/O.
//
// The laws (docs/engine-features.md):
//
//   - The gate law: a board whose workflow review.gated_by is "none"
//     (the W1 boards) has no review gate — the quality columns are
//     n/a, never a fabricated 100%. Only a "reviewer"-gated board
//     computes them.
//   - The attribution law: a done credits the holder at the done; each
//     kick credits the holder at the kick (the agent that produced the
//     sent-back work). Per-event attribution is what makes the
//     scorecard survive task_handover. A done with no holder (the
//     board's own act, e.g. the reflex advance of an unclaimed row)
//     credits no agent.
//   - The rework law: a kick is a move out of review back to the active
//     role (the reject, or the operator's forced move); a fail verdict
//     is a review_verdict: fail on the task's PR fact BEFORE the final
//     pass (the full history of the counted done). first_pass is a
//     judged done with zero kicks AND zero fail verdicts;
//     unreviewed_at_done is a done with no verdict at all — counted
//     separately, never folded into first_pass.
//   - The window law: the window selects which dones count; a counted
//     done's kicks and verdicts are measured against its FULL history
//     (the report's full-history law, like lead/cycle). The per-agent
//     kicks column is window-scoped.
//   - The cancellation law: a landing on a non-primary end is excluded
//     from the dones (the report's law); its kicks still count in the
//     window's rework.
//   - The small-sample honesty: counts always beside rates; a
//     low-sample mark under 5 dones.
package report

import (
	"sort"
	"strconv"
	"time"

	"github.com/Greg-GB/liaisely/internal/model"
)

// Scorecard is the per-agent quality rollup of one board.
//
// Gated is the board's review-gate state (the workflow's
// review.gated_by): false (the W1 no-gate boards) makes the quality
// columns n/a — see the gate law in the package comment.
type Scorecard struct {
	Gated   bool                      `json:"gated"`
	ByAgent map[string]AgentScorecard `json:"by_agent,omitempty"`
}

// AgentScorecard is one agent's row: the window's dones and rework
// (the quality columns — nil = n/a on a no-gate board) plus the
// current load (the snapshot at the window's end).
type AgentScorecard struct {
	Done int `json:"done"`
	// The quality columns (the gate law: nil on a no-gate board).
	Kicks         *int     `json:"kicks,omitempty"`
	FailVerdicts  *int     `json:"fail_verdicts,omitempty"`
	Judged        *int     `json:"judged,omitempty"`
	FirstPass     *int     `json:"first_pass,omitempty"`
	FirstPassRate *float64 `json:"first_pass_rate,omitempty"` // percent, two decimals
	Unreviewed    *int     `json:"unreviewed_at_done,omitempty"`
	// LowSample — the small-sample honesty mark (under 5 dones).
	LowSample bool `json:"low_sample,omitempty"`
	// Cycle — the existing computation (p50/p90 of the agent's dones).
	Cycle Percentiles `json:"cycle"`
	// The current load (the snapshot half).
	Held       int         `json:"held"`
	InReview   int         `json:"in_review"`
	OldestHeld *OldestHeld `json:"oldest_held,omitempty"`
}

// OldestHeld is the agent's longest-held row (oldest by created, the
// report's age law; ties break on the key), with its age at the
// window's end.
type OldestHeld struct {
	Key  string  `json:"key"`
	AgeH float64 `json:"age_h"`
}

// taskState is the replay's per-task state — the one-pass
// accumulation over the event log (the O(n) law): the times the report
// measures, and the scorecard's (LIA-747) holder tracking, kick count,
// and verdict sequence.
type taskState struct {
	created     time.Time
	createdSeen bool
	firstActive *time.Time
	doneAt      *time.Time
	doneActor   string
	doneStatus  string
	// The scorecard half (LIA-747):
	holder     string   // the current holder (the assignee the replay tracks)
	doneHolder string   // the holder at the done landing (the attribution law)
	kicks      int      // this task's kicks (review → active), full history
	verdicts   []string // the verdict transitions in seq order (pass/fail)
}

// scorecardOf assembles the scorecard from the replay's per-task state
// (the holder, the kicks, the verdict sequence — collected in
// Compose's single pass), the window's dones, and the current tasks
// (the load snapshot). The laws live in the package comment; this
// function is their application.
func scorecardOf(wf *model.Workflow, tasks []model.Task, st map[string]*taskState, agentKicks map[string]int, w Window) *Scorecard {
	gated := wf.Review.GatedBy == "reviewer"
	primaryEnd, _ := wf.PrimaryEnd()

	// The per-agent accumulators, built lazily (an agent appears only
	// if something credits to it: a done, a window kick, or a load row).
	type acc struct {
		done, kicks, judged, fails, firstPass, unreviewed, held, inReview int
		cycle                                                             []float64
		oldestKey                                                         string
		oldestAt                                                          time.Time
	}
	accs := map[string]*acc{}
	get := func(name string) *acc {
		a := accs[name]
		if a == nil {
			a = &acc{}
			accs[name] = a
		}
		return a
	}

	inWindow := func(at time.Time) bool {
		if w.Since != nil && at.Before(*w.Since) {
			return false
		}
		return !at.After(w.Until)
	}

	// The window's primary-end dones (the report's own filter): the
	// credit goes to the holder at the done (the attribution law), and
	// the quality is the task's FULL history (the window selects which
	// dones count; the times and the rework are measured against the
	// whole history — the report's law).
	for _, ts := range st {
		if ts.doneAt == nil || !inWindow(*ts.doneAt) {
			continue
		}
		if ts.doneStatus != primaryEnd.Key {
			continue // a cancellation: excluded from the dones (the law)
		}
		if ts.doneHolder == "" {
			// A done with no holder is the board's own act (the reflex
			// advance of an unclaimed row): it counts in the report's
			// Done, but it credits no agent (the attribution law).
			continue
		}
		a := get(ts.doneHolder)
		a.done++
		if ts.firstActive != nil {
			a.cycle = append(a.cycle, round2(ts.doneAt.Sub(*ts.firstActive).Hours()))
		}
		if gated {
			judged := len(ts.verdicts) > 0
			if judged {
				a.judged++
			} else {
				a.unreviewed++
			}
			// The fail verdicts BEFORE the final pass (the rework law):
			// a fail reported after the last pass is not rework of the
			// pass that landed the row. A history with NO pass has no
			// landing pass — every fail counts (a fail-only done is
			// rework, not a first pass).
			fails := 0
			if i := lastIndex(ts.verdicts, "pass"); i < 0 {
				for _, v := range ts.verdicts {
					if v == "fail" {
						fails++
					}
				}
			} else {
				for _, v := range ts.verdicts[:i] {
					if v == "fail" {
						fails++
					}
				}
			}
			a.fails += fails
			if judged && ts.kicks == 0 && fails == 0 {
				a.firstPass++
			}
		}
	}
	// The per-agent kicks column is window-scoped AND gated (the gate
	// law: on a no-gate board the quality columns — kicks included —
	// are n/a, so a kick there credits no row).
	if gated {
		for name, n := range agentKicks {
			get(name).kicks = n
		}
	}

	// The current load (the snapshot at the window's end): held is an
	// active-role row the agent holds; in-review is a review-role row
	// the agent holds (the review detour does not consume the claim);
	// the oldest held is the oldest by created (ties on the key), aged
	// at Until (the report's age law).
	for i := range tasks {
		t := tasks[i]
		if t.Assignee == "" {
			continue
		}
		ws, ok := wf.Status(t.Status)
		if !ok {
			continue
		}
		// The row is created only by a load credit: a terminal task
		// with a surviving assignee (a done row) carries no load, so it
		// must not conjure a phantom row.
		switch ws.Role {
		case model.RoleActive:
			a := get(t.Assignee)
			a.held++
			if a.oldestKey == "" || t.CreatedAt.Before(a.oldestAt) ||
				(t.CreatedAt.Equal(a.oldestAt) && t.Key < a.oldestKey) {
				a.oldestKey = t.Key
				a.oldestAt = t.CreatedAt
			}
		case model.RoleReview:
			a := get(t.Assignee)
			a.inReview++
		}
	}

	sc := &Scorecard{Gated: gated}
	if len(accs) > 0 {
		sc.ByAgent = make(map[string]AgentScorecard, len(accs))
		for name, a := range accs {
			row := AgentScorecard{Done: a.done, Cycle: percentiles(a.cycle)}
			if gated {
				k, f, j, fp, u := a.kicks, a.fails, a.judged, a.firstPass, a.unreviewed
				row.Kicks, row.FailVerdicts, row.Judged, row.FirstPass, row.Unreviewed = &k, &f, &j, &fp, &u
				if j > 0 {
					rate := round2(float64(fp) / float64(j) * 100)
					row.FirstPassRate = &rate
				}
			}
			if a.done < 5 {
				row.LowSample = true
			}
			row.Held, row.InReview = a.held, a.inReview
			if a.oldestKey != "" {
				age := w.Until.Sub(a.oldestAt).Hours()
				if age < 0 {
					age = 0
				}
				row.OldestHeld = &OldestHeld{Key: a.oldestKey, AgeH: round2(age)}
			}
			sc.ByAgent[name] = row
		}
	}
	return sc
}

// lastIndex returns the index of the last element equal to v, or -1.
func lastIndex(vals []string, v string) int {
	for i := len(vals) - 1; i >= 0; i-- {
		if vals[i] == v {
			return i
		}
	}
	return -1
}

// textSection renders the scorecard as the report's fixed line set
// (sorted agents, the exact numbers): the gated board's full quality
// line, or the no-gate board's done/cycle/load line with the quality
// columns n/a.
func (s *Scorecard) textSection() string {
	label := "no review gate — quality n/a"
	if s.Gated {
		label = "gated"
	}
	if len(s.ByAgent) == 0 {
		return "scorecard (" + label + "): none"
	}
	keys := make([]string, 0, len(s.ByAgent))
	for k := range s.ByAgent {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	lines := make([]string, len(keys))
	for i, k := range keys {
		lines[i] = "  " + scorecardLine(k, s.Gated, s.ByAgent[k])
	}
	return "scorecard (" + label + "):\n" + joinLines(lines)
}

func scorecardLine(name string, gated bool, r AgentScorecard) string {
	cyc := pctLine(r.Cycle)
	load := "held " + strconv.Itoa(r.Held) + " · in-review " + strconv.Itoa(r.InReview)
	if r.OldestHeld != nil {
		load += " · oldest " + r.OldestHeld.Key + " (" + strconv.FormatFloat(r.OldestHeld.AgeH, 'f', 2, 64) + "h)"
	}
	if !gated {
		line := name + ": done " + strconv.Itoa(r.Done) + " · cycle " + cyc + " · " + load
		if r.LowSample {
			line += " · low sample"
		}
		return line
	}
	line := name + ": done " + strconv.Itoa(r.Done) +
		" · kicks " + strconv.Itoa(deref0(r.Kicks)) +
		" · fails " + strconv.Itoa(deref0(r.FailVerdicts)) +
		" · first-pass " + strconv.Itoa(deref0(r.FirstPass)) + "/" + strconv.Itoa(deref0(r.Judged))
	if r.FirstPassRate != nil {
		line += " (" + strconv.FormatFloat(*r.FirstPassRate, 'f', 2, 64) + "%)"
	} else {
		line += " (n/a)"
	}
	line += " · unreviewed " + strconv.Itoa(deref0(r.Unreviewed))
	if r.LowSample {
		line += " · low sample"
	}
	line += " · cycle " + cyc + " · " + load
	return line
}

func deref0(p *int) int {
	if p == nil {
		return 0
	}
	return *p
}

func joinLines(lines []string) string {
	out := ""
	for i, l := range lines {
		if i > 0 {
			out += "\n"
		}
		out += l
	}
	return out
}
