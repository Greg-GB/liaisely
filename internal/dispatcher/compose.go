// SPDX-License-Identifier: AGPL-3.0-only

//go:build dispatch

// compose.go — the work-ready wake composer: the R4 wake carries a
// context pack assembled from board state, not the fixed template
// prompt (E1, LIA-2). Only the layer-2 wake body changes; the layer-1
// board comment keeps the bodyFor template verbatim (the durable
// mention is unchanged, plan M6 §2.5).
//
// Wake shape: the greppable template line, then the sections that the
// board state supports — Task (title), Description, Deps (blockers and
// blockees with current status), Recent (the last few comments and
// moves), Resume (the E4 brief over the same feeds: facts, open
// questions, decisions), and the loop conventions (the LIA-1 working
// agreement, abridged).
//
// Degradation: a bare task — no description, no dependencies, no
// comments — gets the exact bodyFor template, byte-identical to
// pre-E1 behavior (the law extends to the E4 Resume section: the bare
// template carries no Resume). A section fetch drops the section (never
// the wake): the composer can degrade a wake's context, never lose the
// wake.
//
// The wake is the pull-side machine signal and stays deterministic
// only: the E4 composer's LLM layer (optional prose over the comment
// thread) is the CLI's --resume surface, never the wake.

package dispatcher

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/Greg-GB/liaisely/internal/model"
	"github.com/Greg-GB/liaisely/internal/resume"
)

const (
	// recentComments / recentMoves bound the Recent section (the last few,
	// newest first).
	recentComments = 3
	recentMoves    = 3

	// resumeFeed is the thread window the Resume section composes from
	// (the same last-20 window `task get` / TaskState carries); Recent
	// shows its first recentComments entries.
	resumeFeed = 20

	// loopBrief is the LIA-1 working agreement, abridged for the wake
	// (the full agreement is task LIA-1 on the board).
	loopBrief = "Loop (LIA-1): branch from main → test locally (go build/vet/test -race, gofmt clean) → push + PR via gh; the owner reviews and merges; the task is done only once the PR is merged (done note = PR number + one-line test result); docs ship in the same PR."
)

// composeWake builds the R4 wake body for key. tsk is the task the
// caller already read for routing (nil when that read failed → the
// template). See the file doc for the sections and the degradation
// rules.
func (d *Dispatcher) composeWake(ctx context.Context, board, key, agent string, tsk *model.Task) string {
	template := bodyFor(RuleWorkReady, key, agent, 0, "")
	if tsk == nil {
		return template
	}

	// One board scan yields both dependency directions: blocker
	// statuses and the blockees (the tasks whose blocked_by names key).
	// ponytail: a full ListTasks per R4 fire; fine while the board is
	// one team's work queue — swap for a bounded deps query if a board
	// outgrows it.
	var blockers, blockees []string
	if page, err := d.b.ListTasks(ctx, board, model.TaskFilter{}, 0, 0); err == nil && page != nil {
		statusOf := make(map[string]string, len(page.Items))
		for _, t := range page.Items {
			statusOf[t.Key] = t.Status
			for _, dep := range t.BlockedBy {
				if dep == key {
					blockees = append(blockees, fmt.Sprintf("%s (%s)", t.Key, t.Status))
				}
			}
		}
		for _, dep := range tsk.BlockedBy {
			if s, ok := statusOf[dep]; ok {
				blockers = append(blockers, fmt.Sprintf("%s (%s)", dep, s))
			} else {
				blockers = append(blockers, dep+" (unknown)")
			}
		}
	}

	// One comment feed (the TaskState window) feeds both Recent (its
	// first entries) and the resume brief; one event snapshot feeds
	// Recent's moves and the brief's facts.
	comments, _ := d.b.ListComments(ctx, board, key, resumeFeed, 0)
	snapshot := d.eventSnapshot(ctx, board)
	moves := filterMoves(snapshot, key)

	// Bare task (no description, no dependencies, no comments) → the
	// exact pre-E1 wake. Moves do not count toward bare: a task that
	// just entered ready always carries its own move event, and the
	// byte-identical fallback must still hold for fresh tasks.
	if tsk.Description == "" && len(blockers) == 0 && len(blockees) == 0 &&
		(comments == nil || len(comments.Items) == 0) {
		return template
	}

	var b strings.Builder
	b.WriteString(template)
	b.WriteString("\nTask: " + tsk.Title)
	if tsk.Description != "" {
		b.WriteString("\nDescription:\n" + tsk.Description)
	}
	if len(blockers) > 0 || len(blockees) > 0 {
		b.WriteString("\nDeps:")
		if len(blockers) > 0 {
			b.WriteString(" blocked by " + strings.Join(blockers, ", "))
		}
		if len(blockees) > 0 {
			b.WriteString("; blocks " + strings.Join(blockees, ", "))
		}
	}
	if (comments != nil && len(comments.Items) > 0) || len(moves) > 0 {
		b.WriteString("\nRecent:")
		n := len(comments.Items)
		if n > recentComments {
			n = recentComments
		}
		for _, c := range comments.Items[:n] { // newest first (the board's order)
			// Comment bodies stay whole on the board; the wake carries
			// a one-line digest (whitespace-collapsed).
			b.WriteString("\n  comment " + c.Author + ": " + strings.Join(strings.Fields(c.Body), " "))
		}
		for i := len(moves) - 1; i >= 0; i-- {
			b.WriteString("\n  " + moveLine(moves[i]))
		}
	}
	// E4: the Resume section — the deterministic brief over the same
	// feeds Recent used (no extra fetches). A degraded read drops the
	// section, never the wake (the E1 law); the wake itself stays
	// LLM-free (the prose layer is the CLI's --resume surface).
	if text := d.resumeSection(ctx, board, key, comments, snapshot); text != "" {
		b.WriteString("\n" + text)
	}
	b.WriteString("\n" + loopBrief)
	return b.String()
}

// eventSnapshot returns the board's event log (a since-0 snapshot); one
// read feeds both Recent's moves and the resume brief's facts. A failed
// read degrades to nil (both lose their event-derived lines; the wake
// stands).
//
// ponytail: a whole-board event snapshot per R4 fire, filtered to the
// task; bounded in practice by the board's event retention — move to a
// per-task cursor (or a bounded ListEvents API) if a board's log
// outgrows it.
func (d *Dispatcher) eventSnapshot(ctx context.Context, board string) []model.Event {
	page, err := d.b.WaitEvents(ctx, board, 0, 0)
	if err != nil || page == nil {
		return nil
	}
	return page.Items
}

// filterMoves returns the task's task-moved events, oldest first (the
// log's order), capped at recentMoves.
func filterMoves(events []model.Event, key string) []model.Event {
	var moves []model.Event
	for _, ev := range events {
		if ev.Kind == model.EventTaskMoved && ev.Task != nil && *ev.Task == key {
			moves = append(moves, ev)
		}
	}
	if len(moves) > recentMoves {
		moves = moves[len(moves)-recentMoves:]
	}
	return moves
}

// resumeSection renders the E4 resume brief for the wake's Resume
// section, or "" when the thread carries nothing (the section is
// dropped, never the wake — the E1 degradation law). The brief is the
// pure composer's output over the same feeds Recent used: facts
// (spine events, verbatim), open questions (unanswered mentions),
// decisions (done/approve notes). The wake stays deterministic only —
// the composer's LLM layer is the CLI's --resume surface.
func (d *Dispatcher) resumeSection(ctx context.Context, board, key string, comments *model.Page[model.Comment], snapshot []model.Event) string {
	var cmts []model.Comment
	if comments != nil {
		cmts = comments.Items
	}
	// The workflow's primary end key ("" when the read degraded — the
	// brief then carries approve-notes only, never a misread done-note).
	endKey := ""
	if wf, err := d.workflow(ctx, board); err == nil {
		if st, err := wf.PrimaryEnd(); err == nil {
			endKey = st.Key
		}
	}
	brief := resume.Compose(key, endKey, cmts, snapshot)
	if brief.Empty() {
		return ""
	}
	var b strings.Builder
	b.WriteString("Resume:\n")
	for _, line := range strings.Split(brief.Text(), "\n") {
		b.WriteString("  " + line + "\n")
	}
	return strings.TrimRight(b.String(), "\n")
}

// moveLine renders one task-moved event for the Recent section.
func moveLine(ev model.Event) string {
	from, to, ok := moveData(ev.Data)
	if !ok {
		return fmt.Sprintf("moved by %s (%s)", ev.Actor, ev.At.UTC().Format(time.RFC3339))
	}
	return fmt.Sprintf("moved %s→%s by %s (%s)", from, to, ev.Actor, ev.At.UTC().Format(time.RFC3339))
}
