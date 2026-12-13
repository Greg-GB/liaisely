// SPDX-License-Identifier: AGPL-3.0-only

// metrics.go — `liaisely metrics` (plan M7 §4.3, D2): the per-agent human
// view of a board, assembled from read-only surfaces only (who + board +
// tasks + event history — in remote mode, plain REST GETs; no new
// endpoint, no scrape, no side effect on the task rows).
//
// Per-agent row:
//   - alive, capabilities, held          — from who (the roster face)
//   - done                              — board tasks in an end role,
//     credited to the completing agent (updated_by — the same credit rule
//     as Stats.by_agent.done and the lia_tasks_done_by_agent gauge)
//   - active                            — board tasks in the active role,
//     assigned to the agent
//   - in_review                         — board tasks in the review role,
//     the agent as reviewer
//   - claims                            — "claimed" events the agent acted
//     (on this board)
//   - mentions                          — "mentioned" events where the
//     agent is the @-mentioned one (the wake target)
//   - oldest_review                     — the agent's oldest task in the
//     review role (its updated_at as the entry clock; the same MVP-scale
//     semantics as the lia_review_age_seconds gauge)
package cli

import (
	"bufio"
	"flag"
	"fmt"
	"os"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/Greg-GB/liaisely/internal/logic"
	"github.com/Greg-GB/liaisely/internal/model"
)

// metricsOut is the `metrics` JSON payload.
type metricsOut struct {
	Board  string         `json:"board"`
	Agents []agentMetrics `json:"agents"`
}

// agentMetrics is one row of the per-agent view.
type agentMetrics struct {
	Agent        string        `json:"agent"`
	Alive        bool          `json:"alive"`
	Capabilities []string      `json:"capabilities"`
	Held         *string       `json:"held,omitempty"`
	Done         int           `json:"done"`
	Active       int           `json:"active"`
	InReview     int           `json:"in_review"`
	Claims       int           `json:"claims"`
	Mentions     int           `json:"mentions"`
	OldestReview *oldestReview `json:"oldest_review,omitempty"`
}

// oldestReview names the reviewing agent's longest-waiting review task.
type oldestReview struct {
	Key  string  `json:"key"`
	AgeH float64 `json:"age_h"` // hours since the task entered review (updated_at)
}

// cmdMetrics implements `liaisely metrics --board KEY [--agent NAME]`.
func (a *App) cmdMetrics(args []string) int {
	fs := flag.NewFlagSet("metrics", flag.ContinueOnError)
	db := fs.String("db", defaultDB, "local DB file")
	board := fs.String("board", "", "board key (default: $LIAISELY_BOARD, else the sole board)")
	agent := fs.String("agent", "", "show only this agent's row")
	if err := parseInterleaved(fs, args); err != nil {
		return parseExit(err)
	}
	if fs.NArg() != 0 {
		return a.usageFail("metrics: takes no positional arguments (got: %s)", strings.Join(fs.Args(), " "))
	}
	if err := a.open(*db); err != nil {
		return a.fail(err)
	}
	key, err := a.resolveBoard(*board)
	if err != nil {
		return a.fail(err)
	}

	// Read-only assembly: roster, workflow (for role classification),
	// the full task list, and the board's full event history.
	roster, err := a.Svc.Who(ctx())
	if err != nil {
		return a.fail(err)
	}
	bd, err := a.Svc.GetBoard(ctx(), key)
	if err != nil {
		return a.fail(err)
	}
	if bd.Workflow == nil {
		a.failf(model.CodeBadRequest, "board %s has no workflow", key)
		return 1
	}
	tasks, err := listAllTasks(a, key)
	if err != nil {
		return a.fail(err)
	}
	events, err := listAllEvents(a, key)
	if err != nil {
		return a.fail(err)
	}

	now := time.Now().UTC()
	rows := map[string]*agentMetrics{}
	row := func(name string) *agentMetrics {
		r, ok := rows[name]
		if !ok {
			r = &agentMetrics{Agent: name, Capabilities: []string{}}
			rows[name] = r
		}
		return r
	}
	// Roster rows first: liveness, capabilities, held task.
	for _, ag := range roster {
		r := row(ag.Name)
		r.Alive = ag.Alive
		if ag.Capabilities != nil {
			r.Capabilities = ag.Capabilities
		}
		r.Held = ag.HeldTask
	}
	// Task-derived counts (roles from the board workflow).
	oldest := map[string]model.Task{} // reviewer → oldest review-role task
	for _, t := range tasks {
		st, ok := bd.Workflow.Status(t.Status)
		if !ok {
			continue
		}
		switch st.Role {
		case model.RoleEnd:
			if t.UpdatedBy != "" {
				row(t.UpdatedBy).Done++
			}
		case model.RoleActive:
			if t.Assignee != "" {
				row(t.Assignee).Active++
			}
		case model.RoleReview:
			if t.Reviewer != "" {
				row(t.Reviewer).InReview++
				if prev, seen := oldest[t.Reviewer]; !seen || t.UpdatedAt.Before(prev.UpdatedAt) {
					oldest[t.Reviewer] = t
				}
			}
		}
	}
	// Event-derived counts (this board's history, full paged read).
	for _, ev := range events {
		switch ev.Kind {
		case model.EventClaimed:
			if ev.Actor != "" {
				row(ev.Actor).Claims++
			}
		case model.EventMentioned:
			if at := mentionedAgent(ev); at != "" {
				row(at).Mentions++
			}
		}
	}
	// Oldest review per reviewing agent.
	for name, t := range oldest {
		age := now.Sub(t.UpdatedAt)
		if age < 0 {
			age = 0
		}
		hrs := float64(age) / float64(time.Hour)
		hrs = float64(int(hrs*100)) / 100 // two decimals, stable output
		rows[name].OldestReview = &oldestReview{Key: t.Key, AgeH: hrs}
	}

	names := make([]string, 0, len(rows))
	for n := range rows {
		names = append(names, n)
	}
	sort.Strings(names)
	out := metricsOut{Board: key, Agents: make([]agentMetrics, 0, len(names))}
	for _, n := range names {
		if *agent != "" && n != *agent {
			continue
		}
		out.Agents = append(out.Agents, *rows[n])
	}
	if *agent != "" && len(out.Agents) == 0 {
		a.failf(model.CodeNotFound, "agent %q not in the board's roster or history", *agent)
		return 2
	}

	if a.Table {
		return emitMetricsTable(out)
	}
	return a.emit(out)
}

// listAllTasks pages the board's task list to completion.
func listAllTasks(a *App, board string) ([]model.Task, error) {
	var all []model.Task
	cursor := 0
	for {
		page, err := a.Svc.ListTasks(ctx(), board, model.TaskFilter{}, 0, cursor)
		if err != nil {
			return nil, err
		}
		all = append(all, page.Items...)
		if page.NextCursor == nil {
			return all, nil
		}
		cursor, err = strconv.Atoi(*page.NextCursor)
		if err != nil {
			return nil, model.Internalf("bad task cursor %q", *page.NextCursor)
		}
	}
}

// listAllEvents pages the board's event history to completion: WaitEvents
// with a zero timeout is a snapshot read, capped at MaxEventBatch per page.
func listAllEvents(a *App, board string) ([]model.Event, error) {
	var all []model.Event
	since := int64(0)
	for {
		page, err := a.Svc.WaitEvents(ctx(), board, since, 0)
		if err != nil {
			return nil, err
		}
		all = append(all, page.Items...)
		if len(page.Items) == 0 || len(page.Items) < logic.MaxEventBatch {
			return all, nil
		}
		last := page.Items[len(page.Items)-1].Seq
		if last <= since {
			return all, model.Internalf("event paging made no progress at seq %d", since)
		}
		since = last
	}
}

// mentionedAgent extracts the @-mentioned agent from a "mentioned" event
// (data.at — the wake target, not the commenter).
func mentionedAgent(ev model.Event) string {
	if m, ok := ev.Data.(map[string]any); ok {
		if at, ok := m["at"].(string); ok {
			return at
		}
	}
	return ""
}

// emitMetricsTable renders the per-agent view for humans (--table).
func emitMetricsTable(out metricsOut) int {
	w := bufio.NewWriter(os.Stdout)
	defer w.Flush()
	fmt.Fprintln(w, fmt.Sprintf("board %s:", out.Board))
	fmt.Fprintln(w, "AGENT\tALIVE\tCAPS\tHELD\tDONE\tACTIVE\tIN_REVIEW\tCLAIMS\tMENTIONS\tOLDEST_REVIEW")
	for _, r := range out.Agents {
		held := ""
		if r.Held != nil {
			held = *r.Held
		}
		or := ""
		if r.OldestReview != nil {
			or = fmt.Sprintf("%s %.2fh", r.OldestReview.Key, r.OldestReview.AgeH)
		}
		fmt.Fprintf(w, "%s\t%v\t%s\t%s\t%d\t%d\t%d\t%d\t%d\t%s\n",
			r.Agent, r.Alive, capsString(r.Capabilities), held,
			r.Done, r.Active, r.InReview, r.Claims, r.Mentions, or)
	}
	return 0
}

// capsString renders the capability list ("go,review"; empty = no
// registered capabilities).
func capsString(caps []string) string {
	s := ""
	for i, c := range caps {
		if i > 0 {
			s += ","
		}
		s += c
	}
	return s
}
