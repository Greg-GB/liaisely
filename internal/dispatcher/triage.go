// SPDX-License-Identifier: AGPL-3.0-only

//go:build dispatch

// triage — T1 triage (plan M7 §4.2, D1): advisory assignee
// suggestion on task create and relabel.
//
// Triage answers "who should look at this?" while the task is still
// unclaimed. It is ADVISORY ONLY (plan M7 §7: push is attention, never
// an assignment):
//
//   - no mention: the comment carries no @-target, so the engine posts
//     no mentioned event, there is no wake, and no R5 tracking
//   - no delivery-log row: triage comments must not count toward the
//     rate caps (the global cap counts agent="" delivered rows)
//   - the task row is untouched: AddComment posts a comment and an
//     activity event only; it never bumps the task's version or
//     updated_at (engine invariant — the task is byte-identical after
//     T1 fires)
//
// Deterministic by default (plan M7 §2.3): the ranking is pure
// capability-set arithmetic over the roster (D0). The ONLY LLM surface
// in M7 is the optional one-line rationale, config-gated on
// LLM_BASE_URL (off by default; any LLM failure degrades to the
// deterministic list standing, logged).
package dispatcher

import (
	"context"
	"fmt"
	"sort"
	"strings"

	"github.com/Greg-GB/liaisely/internal/model"
)

// Triage policies (Config.Triage; mirrors the Routing boundary).
const (
	TriageOn  = "on"  // default: T1 fires on task-created and relabel
	TriageOff = "off" // T1 disabled: no comment at all
)

// RuleTriage is the T1 rule id. T1 posts no delivery-log row (advisory
// only), so the id appears in log lines and docs, not in the delivery
// log.
const RuleTriage = "triage"

// triageOn reports whether T1 is enabled. The zero value (unset) means
// ON: Triage is the built-in family (like R1–R5); defaults() coerces an
// unrecognized value to TriageOn, and the CLI validates at the flag
// boundary.
func triageOn(cfg Config) bool { return cfg.Triage != TriageOff }

// onTriage is T1 (plan M7 §4.2, D1): the task was created, or its
// labels changed, and it is not in a terminal status → one advisory
// comment ranking the roster by capability fit. Idempotent per
// triggering event: the (board, task, event-seq) row in the `triaged`
// table is the key, checked and marked under d.lock, so a replayed
// event fires nothing. Called under d.lock.
func (d *Dispatcher) onTriage(ctx context.Context, ev model.Event) {
	sctx := stateCtx(ctx)
	if !triageOn(d.cfg) || ev.Task == nil {
		return
	}
	fire := false
	switch ev.Kind {
	case model.EventTaskCreated:
		fire = true
	case model.EventTaskPatched:
		fire = patchHasLabels(ev.Data)
	}
	if !fire {
		return
	}
	board, task := ev.Board, *ev.Task
	// Idempotency: one triage per triggering event (the event seq is
	// the key; a replayed tail re-fires nothing).
	if done, err := d.st.Triaged(sctx, board, task, ev.Seq); err != nil {
		d.logErr(err)
		return
	} else if done {
		return
	}
	// The labels and the status are read fresh: the task-created payload
	// carries no labels at all ({task,title,priority}), and a relabel
	// must be ranked against the NEW set.
	tsk, err := d.task(ctx, board, task)
	if err != nil {
		d.logf("triage: task lookup failed", "board", board, "task", task, "err", err)
		return
	}
	wf, err := d.workflow(ctx, board)
	if err != nil {
		d.logf("triage: workflow lookup failed", "board", board, "err", err)
		return
	}
	if st, ok := wf.Status(tsk.Status); !ok || st.Role == model.RoleEnd {
		return // terminal: no future work to advise on
	}
	agents, err := d.b.Who(ctx)
	if err != nil {
		d.logErr(err)
		return
	}
	// The tie-break pointer is READ, never advanced: advisory must not
	// consume R4's round-robin state. A read failure degrades to 0
	// (the advice still goes out).
	ptr := 0
	if p, err := d.st.RRPointer(sctx, board); err != nil {
		d.logf("triage: rr pointer read failed (using 0)", "board", board, "err", err)
	} else {
		ptr = p
	}
	ranked := rankCandidates(tsk.Labels, agents, ptr)
	if len(ranked) == 0 {
		d.logf("triage: no agents to rank", "board", board, "task", task)
		return
	}
	body := triageBody(task, tsk.Labels, ranked)
	if d.llm != nil {
		if r, err := d.llmRationale(ctx, tsk, ranked); err != nil {
			d.logf("triage: LLM rationale failed (deterministic stands)", "board", board, "task", task, "err", err)
		} else {
			body += " · rationale: " + r
		}
	}
	// Mark before posting (the R1 pattern): a crash between the two
	// loses one advisory comment at most, never double-posts on replay.
	if err := d.st.MarkTriaged(sctx, board, task, ev.Seq, d.now()); err != nil {
		d.logErr(err)
		return
	}
	if _, err := d.b.AddComment(ctx, board, task, body, "", Identity); err != nil {
		d.logf("triage: comment failed", "board", board, "task", task, "err", err)
		return
	}
	d.logf("triage posted", "board", board, "task", task, "top", ranked[0].Name)
}

// patchHasLabels reports whether a task-patched payload carries a labels
// change (the engine stamps {"fields": {"labels": [...]}} —
// logic/patch.go; a status change rides a task-moved event instead). A
// patch that only touches priority/reviewer does not re-triage: the
// capability fit did not change.
func patchHasLabels(data any) bool {
	m, ok := data.(map[string]any)
	if !ok {
		return false
	}
	f, ok := m["fields"].(map[string]any)
	if !ok {
		return false
	}
	_, ok = f["labels"]
	return ok
}

// rankCandidates ranks the roster for T1 (pure — unit-tested in
// isolation): capability fit against the task's labels
// (model.CapabilityIntersection) descending; ties (same score) are
// rotated by the per-board RR pointer — read-only, plan M7 §4.2: advice
// never consumes R4's state — so the suggestion spreads across
// equally-fit agents over time; score-0 (no fit) always ranks last.
// The dispatcher itself is excluded (it does no work); liveness is
// deliberately NOT filtered — advice is about capability fit, and a
// registered agent that has not woken yet may still be the right owner.
// Returns nil when the roster is only the dispatcher (nothing to
// suggest).
func rankCandidates(labels []string, agents []model.Agent, rrPtr int) []model.Agent {
	type scored struct {
		a     model.Agent
		score int
	}
	var sc []scored
	for _, a := range agents {
		if a.Name == Identity {
			continue
		}
		sc = append(sc, scored{a, model.CapabilityIntersection(a.Capabilities, labels)})
	}
	if len(sc) == 0 {
		return nil
	}
	// Score descending, then name: the deterministic base order the tie
	// rotation spins.
	sort.Slice(sc, func(i, j int) bool {
		if sc[i].score != sc[j].score {
			return sc[i].score > sc[j].score
		}
		return sc[i].a.Name < sc[j].a.Name
	})
	var out []model.Agent
	for i := 0; i < len(sc); {
		j := i
		for j < len(sc) && sc[j].score == sc[i].score {
			j++
		}
		var grp []model.Agent
		for k := i; k < j; k++ {
			grp = append(grp, sc[k].a)
		}
		rot := rrPtr % len(grp)
		out = append(out, grp[rot:]...)
		out = append(out, grp[:rot]...)
		i = j
	}
	return out
}

// triageBody renders the advisory comment. The prefix follows the
// rule-body convention ("[liaisely:<rule>] <task>: …") so the comment
// is machine-greppable on the pull side. One line:
//
//	[liaisely:triage] LIA-3: suggested assignees (advisory, not an
//	assignment): 1) hermes (caps: go,verify) 2) opencode (caps: go) ·
//	no capability match: tri, cli
//
// The "no capability match" part is omitted when everyone matches, and
// the suggestion part when nobody does.
func triageBody(task string, labels []string, ranked []model.Agent) string {
	split := len(ranked)
	for split > 0 && model.CapabilityIntersection(ranked[split-1].Capabilities, labels) == 0 {
		split--
	}
	pos, zero := ranked[:split], ranked[split:]
	body := fmt.Sprintf("[liaisely:%s] %s:", RuleTriage, task)
	if len(pos) > 0 {
		var b strings.Builder
		b.WriteString("suggested assignees (advisory, not an assignment): ")
		for i, a := range pos {
			if i > 0 {
				b.WriteString(" ")
			}
			fmt.Fprintf(&b, "%d) %s (caps: %s)", i+1, a.Name, strings.Join(a.Capabilities, ","))
		}
		body += " " + b.String()
	}
	if len(zero) > 0 {
		names := make([]string, len(zero))
		for i, a := range zero {
			names[i] = a.Name
		}
		sep := " · "
		if len(pos) == 0 {
			sep = " "
		}
		body += sep + "no capability match: " + strings.Join(names, ", ")
	}
	return body
}

// llmRationale asks the configured LLM for a one-line rationale for the
// deterministic ranking (plan M7 §2.3 — the only LLM surface in M7;
// config-gated, off by default). The LLM never changes the list: it
// only explains it. Any failure returns an error and the caller lets
// the deterministic body stand.
func (d *Dispatcher) llmRationale(ctx context.Context, tsk *model.Task, ranked []model.Agent) (string, error) {
	var b strings.Builder
	fmt.Fprintf(&b, "Task %s (status %s, labels %v), title: %q\n", tsk.Key, tsk.Status, tsk.Labels, tsk.Title)
	for i, a := range ranked {
		fmt.Fprintf(&b, "Suggested assignee %d: %s (capabilities: %v)\n", i+1, a.Name, a.Capabilities)
	}
	const system = "You explain a deterministic task-assignee ranking. " +
		"Reply with a short rationale of at most 2 lines for why the top-ranked agent fits the task best. " +
		"No lists, no markdown."
	out, err := d.llm.Chat(ctx, system, b.String())
	if err != nil {
		return "", err
	}
	return rationaleText(out), nil
}

// rationaleText normalizes a free-text LLM reply for comment appending
// (plan M7 §4.2: "a 2-line rationale"): keep at most two lines,
// collapse whitespace runs, cap the whole fragment at 240 chars.
func rationaleText(s string) string {
	var out []string
	for i, ln := range strings.Split(s, "\n") {
		if i >= 2 {
			break
		}
		if ln = strings.Join(strings.Fields(ln), " "); ln != "" {
			out = append(out, ln)
		}
	}
	s = strings.Join(out, " ")
	if len(s) > 240 {
		s = s[:240] + "…"
	}
	return s
}
