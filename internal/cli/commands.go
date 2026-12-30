// SPDX-License-Identifier: AGPL-3.0-only

package cli

import (
	"bufio"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/Greg-GB/liaisely/internal/exportview"
	"github.com/Greg-GB/liaisely/internal/logic"
	"github.com/Greg-GB/liaisely/internal/model"
	"github.com/Greg-GB/liaisely/internal/store"
	"github.com/Greg-GB/liaisely/internal/template"
)

// ---- task -----------------------------------------------------------------

// routerHelp handles the help aliases on a subcommand router: the command
// index on stderr, exit 0, and nothing runs.
func (a *App) routerHelp() int {
	a.usage()
	return 0
}

// taskSubs — cmdTask's subcommands (keep in sync with its switch; the
// suggestion pool for an unknown task subcommand, LIA-704).
var taskSubs = []string{"add", "list", "search", "get", "delete", "claim", "move", "batch", "patch", "comment", "comments", "block", "unblock", "release", "approve", "reject", "pr", "why"}

func (a *App) cmdTask(args []string) int {
	if len(args) == 0 {
		return a.usageFail("task: need a subcommand (add|list|search|get|delete|claim|move|batch|patch|comment|comments|block|unblock|release|approve|reject|pr|why)")
	}
	sub, rest := args[0], args[1:]
	switch sub {
	case "help", "--help", "-h":
		return a.routerHelp()
	case "add":
		return a.cmdTaskAdd(rest)
	case "list":
		return a.cmdTaskList(rest)
	case "search":
		return a.cmdTaskSearch(rest)
	case "delete":
		return a.cmdTaskDelete(rest)
	case "get":
		return a.cmdTaskGet(rest)
	case "claim":
		return a.cmdTaskClaim(rest)
	case "move":
		return a.cmdTaskMove(rest)
	case "batch":
		return a.cmdTaskBatch(rest)
	case "patch":
		return a.cmdTaskPatch(rest)
	case "comment":
		return a.cmdTaskComment(rest)
	case "comments":
		return a.cmdTaskComments(rest)
	case "block":
		return a.cmdTaskBlock(rest)
	case "unblock":
		return a.cmdTaskUnblock(rest)
	case "release":
		return a.cmdTaskRelease(rest)
	case "approve":
		return a.cmdTaskApprove(rest)
	case "reject":
		return a.cmdTaskReject(rest)
	case "pr":
		return a.cmdTaskPR(rest)
	case "why":
		return a.cmdTaskWhy(rest)
	case "artifact":
		return a.cmdTaskArtifact(rest)
	default:
		return a.usageFail("task: unknown subcommand %q%s", sub, suggestSub(sub, taskSubs))
	}
}

func (a *App) cmdTaskAdd(args []string) int {
	fs := flag.NewFlagSet("task add", flag.ContinueOnError)
	db := fs.String("db", defaultDB, "local DB file")
	board := fs.String("board", "", "board key")
	agent := fs.String("agent", "", "identity")
	title := fs.String("title", "", "task title (required, imperative)")
	desc := fs.String("desc", "", "task description (context + acceptance criteria)")
	priority := fs.Int("priority", -1, "priority 0..5 (default 2)")
	reviewer := fs.String("reviewer", "", "reviewer agent (enables the review gate)")
	status := fs.String("status", "", "start status (default: the board's start role; only start/ready roles)")
	var labels, blockedBy, paths stringSlice
	fs.Var(&labels, "label", "label (repeatable)")
	fs.Var(&blockedBy, "blocked-by", "blocker task key (repeatable)")
	fs.Var(&paths, "path", "declared scope: repo-relative path glob the task's work may touch (repeatable; empty = the default scope)")
	parent := fs.String("parent", "", "parent task key")
	ordered := fs.Bool("ordered", false, "ordered container: each new child is auto-blocked on the newest existing sibling (children run one at a time, in creation order)")
	dueS := fs.String("due", "", "due (optional): ISO-8601 (RFC3339) instant, e.g. 2030-01-15T09:00:00Z; empty = unscheduled")
	recur := fs.String("recur", "", "recurrence period: a Go duration, e.g. 24h; with --count or --until the row declares an engine-native recurrence")
	recurCount := fs.Int("recur-count", -1, "recurrence run count (exactly one of --recur-count / --recur-until is required with --recur)")
	recurUntil := fs.String("recur-until", "", "recurrence end instant (RFC3339; exactly one of --recur-count / --recur-until is required with --recur)")
	tmplName := fs.String("template", "", "task template name: fills the fields the flags leave empty — title, description, labels; flag values win; unknown or ill-shaped = a validation error")
	riskS := fs.String("risk", "", "risk level: low|medium|high; empty = absent (the low behavior); the engine validates it")
	fileS := fs.String("file", "", "full task-spec JSON: {title, description, priority, reviewer, labels, paths, artifacts, parent, blocked_by, status, ordered, due, template, risk, steps, children[]} — the atomic multi-row create; when present it is the single source of truth (the other spec flags are ignored)")
	if err := parseInterleaved(fs, args); err != nil {
		return parseExit(err)
	}
	if *fileS == "" && *tmplName == "" && *title == "" {
		a.failf(model.CodeBadRequest, "task add: --title is required")
		return 1
	}
	// The tree create (LIA-450): --file is the full task-spec JSON — the
	// REST create body's wire shape, recursive through children. When
	// present it is the single source of truth: the other spec flags are
	// ignored (one source of truth per call).
	var spec model.TaskSpec
	if *fileS != "" {
		raw, err := os.ReadFile(*fileS)
		if err != nil {
			a.failf(model.CodeBadRequest, "task add: read --file: %v", err)
			return 1
		}
		var cf cliCreateFile
		if err := json.Unmarshal(raw, &cf); err != nil {
			a.failf(model.CodeBadRequest, "task add: --file: invalid JSON: %v", err)
			return 1
		}
		spec, err = specFromCreateFile(cf)
		if err != nil {
			return a.fail(err)
		}
	}
	if err := a.open(*db); err != nil {
		return a.fail(err)
	}
	key, err := a.resolveBoard(*board)
	if err != nil {
		return a.fail(err)
	}
	// Task templates (LIA-250): the template fills the fields the flags
	// leave empty (flag > template); it is resolved after the board,
	// because the per-board template directory is keyed by board.
	if *fileS == "" && *tmplName != "" {
		tmpl, err := template.Resolve(key, *tmplName)
		if err != nil {
			a.failf(model.CodeBadRequest, "task add: %v", err)
			return 1
		}
		if *title == "" {
			*title = tmpl.Title
		}
		if *desc == "" {
			*desc = tmpl.Description
		}
		if len(labels) == 0 {
			labels = stringSlice(tmpl.Labels)
		}
	}
	if *fileS == "" {
		if *title == "" {
			a.failf(model.CodeBadRequest, "task add: --title is required")
			return 1
		}
		// Faces own the defaults (plan §9.3): priority 2 unless the caller
		// passes one (0 is a legal value, so -1 marks "unset").
		prio := 2
		if *priority >= 0 {
			prio = *priority
		}
		spec = model.TaskSpec{
			Title:       *title,
			Description: *desc,
			Priority:    prio,
			Reviewer:    *reviewer,
			Labels:      labels,
			Paths:       []string(paths),
			BlockedBy:   blockedBy,
			Parent:      *parent,
			Status:      *status,
			Ordered:     *ordered,
			Risk:        *riskS,
		}
		if *dueS != "" {
			d, err := logic.ParseDue(*dueS)
			if err != nil {
				return a.fail(err)
			}
			spec.Due = d
		}
		if *recur != "" {
			r := &model.Recurrence{Period: *recur}
			if *recurCount >= 0 {
				r.Count = *recurCount
			}
			if *recurUntil != "" {
				r.Until = *recurUntil
			}
			if err := logic.ValidateRecurrence(r); err != nil {
				return a.fail(err)
			}
			spec.Recurrence = r
		}
	}
	t, err := a.Svc.CreateTask(ctx(), key, spec, resolveAgent(*agent))
	if err != nil {
		return a.fail(err)
	}
	return a.emit(t)
}

// cliCreateFile — the wire shape for `task add --file` (LIA-450): the
// REST create body's field names, recursive through children.
type cliCreateFile struct {
	Title       string   `json:"title"`
	Description string   `json:"description,omitempty"`
	Priority    *int     `json:"priority,omitempty"`
	Reviewer    string   `json:"reviewer,omitempty"`
	Labels      []string `json:"labels,omitempty"`
	Paths       []string `json:"paths,omitempty"`
	// Artifacts — the deliverables declared at creation (LIA-504): the
	// REST create body's field name, the same recursive law through
	// children.
	Artifacts  []model.Artifact  `json:"artifacts,omitempty"`
	Parent     string            `json:"parent,omitempty"`
	BlockedBy  []string          `json:"blocked_by,omitempty"`
	Status     string            `json:"status,omitempty"`
	Ordered    *bool             `json:"ordered,omitempty"`
	Due        *string           `json:"due,omitempty"`
	Template   string            `json:"template,omitempty"`
	Recurrence *model.Recurrence `json:"recurrence,omitempty"`
	// Risk — the risk level (M13, LIA-575): "", low, medium, or high;
	// absent = the low behavior.
	Risk string `json:"risk,omitempty"`
	// Steps — the checklist (the steps feature, PR 1): the REST create
	// body's field name, the same recursive law through children. A
	// dropped field here silently drops the checklist (json.Unmarshal
	// ignores unknown fields) — the LIA-221 law, the createTaskBody
	// mirror's precedent.
	Steps    []model.Step    `json:"steps,omitempty"`
	Children []cliCreateFile `json:"children,omitempty"`
}

// specFromCreateFile maps the CLI --file spec (including the LIA-450
// children tree) to the engine spec, the same per-node defaults at
// every node (priority 2; omitted fields stay zero).
func specFromCreateFile(f cliCreateFile) (model.TaskSpec, error) {
	prio := 2
	if f.Priority != nil {
		prio = *f.Priority
	}
	spec := model.TaskSpec{
		Title:       f.Title,
		Description: f.Description,
		Priority:    prio,
		Reviewer:    f.Reviewer,
		Labels:      f.Labels,
		Paths:       f.Paths,
		Artifacts:   f.Artifacts,
		Parent:      f.Parent,
		BlockedBy:   f.BlockedBy,
		Status:      f.Status,
		Template:    f.Template,
		Risk:        f.Risk,
		Steps:       f.Steps,
	}
	if f.Ordered != nil {
		spec.Ordered = *f.Ordered
	}
	if f.Due != nil {
		d, err := logic.ParseDue(*f.Due)
		if err != nil {
			return model.TaskSpec{}, err
		}
		spec.Due = d
	}
	if f.Recurrence != nil {
		spec.Recurrence = f.Recurrence
	}
	for _, ch := range f.Children {
		cs, err := specFromCreateFile(ch)
		if err != nil {
			return model.TaskSpec{}, err
		}
		spec.Children = append(spec.Children, cs)
	}
	return spec, nil
}

func (a *App) cmdTaskList(args []string) int {
	fs := flag.NewFlagSet("task list", flag.ContinueOnError)
	db := fs.String("db", defaultDB, "local DB file")
	board := fs.String("board", "", "board key")
	status := fs.String("status", "", "filter: status key")
	assignee := fs.String("assignee", "", "filter: assignee")
	reviewer := fs.String("reviewer", "", "filter: reviewer")
	label := fs.String("label", "", "filter: label")
	parent := fs.String("parent", "", "filter: parent task key")
	limit := fs.Int("limit", 0, "page size (default 50, max 200)")
	cursor := fs.String("cursor", "", "page cursor (from next_cursor)")
	all := fs.Bool("all", false, "follow pages until exhausted (page size: --limit if set, else 200)")
	includeTerminal := fs.Bool("include-terminal", false, "include terminal (done/cancelled) rows — the default list read excludes them")
	if err := parseInterleaved(fs, args); err != nil {
		return parseExit(err)
	}
	if fs.NArg() != 0 {
		return a.usageFail("task list: takes no positional arguments (got: %s)", strings.Join(fs.Args(), " "))
	}
	if err := a.open(*db); err != nil {
		return a.fail(err)
	}
	key, err := a.resolveBoard(*board)
	if err != nil {
		return a.fail(err)
	}
	cur := 0
	if *cursor != "" {
		cur, err = strconv.Atoi(*cursor)
		if err != nil {
			return a.fail(model.New(model.CodeBadRequest, "bad cursor "+*cursor))
		}
	}
	f := model.TaskFilter{Status: *status, Assignee: *assignee, Reviewer: *reviewer, Label: *label, Parent: *parent}
	// The open-only default (LIA-1270): the list read excludes the
	// board's terminal rows unless --include-terminal opts out. (--all is
	// the pagination walk, LIA-475 — a different axis.)
	f.OpenOnly = !*includeTerminal
	// The --all walk (LIA-475): follow pages until exhausted. The walk's
	// page size is the effective limit — an explicit --limit is respected,
	// the default walk runs at the max (200/page, fewest round-trips).
	walk := *all
	size := *limit
	if walk && size <= 0 {
		size = logic.MaxListLimit
	}
	if walk && size > logic.MaxListLimit {
		size = logic.MaxListLimit
	}
	if key == model.BoardWildcard {
		// The cross-board read (M13, LIA-347): the union over the boards
		// this identity can reach (the mode B ownership law, engine-side);
		// the skipped boards are named in the response.
		union, err := a.Svc.ListTasksUnion(ctx(), a.Agent, f, size, cur)
		if err != nil {
			return a.fail(err)
		}
		for walk && union.NextCursor != nil {
			nxt, aerr := strconv.Atoi(*union.NextCursor)
			if aerr != nil {
				return a.fail(model.New(model.CodeBadRequest, "bad next_cursor "+*union.NextCursor))
			}
			more, merr := a.Svc.ListTasksUnion(ctx(), a.Agent, f, size, nxt)
			if merr != nil {
				// Walk stopped early: the partial read stays visible (the
				// same truncation notice); the canonical envelope follows.
				fmt.Fprintf(os.Stderr, "note: %d rows shown, more available — next page: --cursor %s\n",
					len(union.Items), *union.NextCursor)
				return a.fail(merr)
			}
			union.Items = append(union.Items, more.Items...)
			union.NextCursor = more.NextCursor
		}
		if union.NextCursor != nil {
			fmt.Fprintf(os.Stderr, "note: %d rows shown, more available — next page: --cursor %s\n",
				len(union.Items), *union.NextCursor)
		}
		return a.emit(union)
	}
	page, err := a.Svc.ListTasks(ctx(), key, f, size, cur)
	if err != nil {
		return a.fail(err)
	}
	for walk && page.NextCursor != nil {
		nxt, aerr := strconv.Atoi(*page.NextCursor)
		if aerr != nil {
			return a.fail(model.New(model.CodeBadRequest, "bad next_cursor "+*page.NextCursor))
		}
		more, merr := a.Svc.ListTasks(ctx(), key, f, size, nxt)
		if merr != nil {
			// Walk stopped early: the partial read stays visible (the
			// same truncation notice); the canonical envelope follows.
			fmt.Fprintf(os.Stderr, "note: %d rows shown, more available — next page: --cursor %s --limit %d\n",
				len(page.Items), *page.NextCursor, size)
			return a.fail(merr)
		}
		page.Items = append(page.Items, more.Items...)
		page.NextCursor = more.NextCursor
	}
	// The truncation hint: the list caps at the effective limit (default
	// 50, max 200 — the engine's law), and a full page that still has more
	// must say so on stderr (the 168-row-board-reads-as-50 footgun).
	if page.NextCursor != nil {
		eff := *limit
		if eff <= 0 {
			eff = logic.DefaultListLimit
		}
		if eff > logic.MaxListLimit {
			eff = logic.MaxListLimit
		}
		fmt.Fprintf(os.Stderr, "note: %d rows shown, more available — next page: --cursor %s --limit %d\n",
			len(page.Items), *page.NextCursor, eff)
	}
	if a.Table {
		return a.outTableTasks(page)
	}
	return a.emit(page)
}

// cmdTaskSearch — `task search <text>` (LIA-249): full-text search over
// task titles, descriptions, and comment bodies; every term must match.
func (a *App) cmdTaskSearch(args []string) int {
	fs := flag.NewFlagSet("task search", flag.ContinueOnError)
	db := fs.String("db", defaultDB, "local DB file")
	board := fs.String("board", "", "board key")
	limit := fs.Int("limit", 0, "page size (default 50, max 200)")
	cursor := fs.String("cursor", "", "page cursor (from next_cursor)")
	if err := parseInterleaved(fs, args); err != nil {
		return parseExit(err)
	}
	if fs.NArg() != 1 || fs.Arg(0) == "" {
		return a.usageFail("usage: task search <text> — whitespace-separated terms, all must match")
	}
	if err := a.open(*db); err != nil {
		return a.fail(err)
	}
	key, err := a.resolveBoard(*board)
	if err != nil {
		return a.fail(err)
	}
	cur := 0
	if *cursor != "" {
		cur, err = strconv.Atoi(*cursor)
		if err != nil {
			return a.fail(model.New(model.CodeBadRequest, "bad cursor "+*cursor))
		}
	}
	page, err := a.Svc.SearchTasks(ctx(), key, strings.TrimSpace(fs.Arg(0)), *limit, cur)
	if err != nil {
		return a.fail(err)
	}
	// The truncation hint, the cmdTaskList precedent.
	if page.NextCursor != nil {
		eff := *limit
		if eff <= 0 {
			eff = logic.DefaultListLimit
		}
		if eff > logic.MaxListLimit {
			eff = logic.MaxListLimit
		}
		fmt.Fprintf(os.Stderr, "note: %d rows shown, more available — next page: --cursor %s --limit %d\n",
			len(page.Items), *page.NextCursor, eff)
	}
	if a.Table {
		return a.outTableTasks(page)
	}
	return a.emit(page)
}

// cmdTaskDelete — `task delete <board> <task>` (plan M7 §4.6, D5):
// delete one task. Only terminal or never-started tasks are deletable;
// anything with history is refused with CONFLICT (the event log keeps
// the record). Both positionals are required: the delete surface does
// not guess a board (a task key's prefix is not enough to name the
// board for a destructive verb).
func (a *App) cmdTaskDelete(args []string) int {
	fs := flag.NewFlagSet("task delete", flag.ContinueOnError)
	db := fs.String("db", defaultDB, "local DB file")
	if err := parseInterleaved(fs, args); err != nil {
		return parseExit(err)
	}
	if fs.NArg() != 2 || fs.Arg(0) == "" || fs.Arg(1) == "" {
		a.failf(model.CodeBadRequest, "usage: task delete <board> <task>")
		return 1
	}
	board, task := fs.Arg(0), fs.Arg(1)
	if a.EnvURL != "" {
		if err := a.remoteTokenClient().DeleteTask(ctx(), board, task); err != nil {
			return a.fail(err)
		}
		return 0
	}
	if err := a.openLocal(*db); err != nil {
		return a.fail(err)
	}
	defer a.local.Close()
	if err := store.DeleteTask(ctx(), a.local, board, task, "cli"); err != nil {
		return a.fail(err)
	}
	return 0
}

func (a *App) cmdTaskGet(args []string) int {
	fs := flag.NewFlagSet("task get", flag.ContinueOnError)
	db := fs.String("db", defaultDB, "local DB file")
	board := fs.String("board", "", "board key")
	agent := fs.String("agent", "", "identity (a named read stamps the thread-read watermark — a @mention at or below it is seen)")
	resumeOut := fs.Bool("resume", false,
		"human surface: the resume brief (facts / open questions / decisions) instead of the JSON state; prose is appended when LLM_BASE_URL is set")
	briefingOut := fs.Bool("briefing", false,
		"the deterministic briefing pack instead of the JSON state: the task, its dependency summaries (key, status, assignee), its recent events, the board's law (the claim config + review gate); no LLM")
	if err := parseInterleaved(fs, args); err != nil {
		return parseExit(err)
	}
	if fs.NArg() != 1 {
		a.failf(model.CodeBadRequest, "task get: <key>")
		return 1
	}
	if err := a.open(*db); err != nil {
		return a.fail(err)
	}
	key, err := a.resolveBoard(*board)
	if err != nil {
		return a.fail(err)
	}
	if *briefingOut {
		p, err := a.Svc.TaskBriefing(ctx(), key, fs.Arg(0))
		if err != nil {
			return a.fail(err)
		}
		return a.emit(p)
	}
	st, err := a.Svc.GetTask(ctx(), key, fs.Arg(0), resolveAgent(*agent))
	if err != nil {
		return a.fail(err)
	}
	if !*resumeOut {
		return a.emit(st)
	}
	return a.resumeTask(st, key)
}

// cmdTaskClaim claims a SPECIFIC task (REST parity: POST .../claim). Unlike
// top-level `claim` (which takes the best ready task), this names the task.
// The keyed law: the call answers for the NAMED row — it heartbeats the
// row only when it is the caller's own active hold (held=true), otherwise
// it claims the named row; under cap pressure the refusal names the held
// rows and the cap. A keyed claim never returns another row.
func (a *App) cmdTaskClaim(args []string) int {
	fs := flag.NewFlagSet("task claim", flag.ContinueOnError)
	db := fs.String("db", defaultDB, "local DB file")
	board := fs.String("board", "", "board key")
	agent := fs.String("agent", "", "identity")
	if err := parseInterleaved(fs, args); err != nil {
		return parseExit(err)
	}
	if fs.NArg() != 1 {
		a.failf(model.CodeBadRequest, "task claim: <key>")
		return 1
	}
	if err := a.open(*db); err != nil {
		return a.fail(err)
	}
	key, err := a.resolveBoard(*board)
	if err != nil {
		return a.fail(err)
	}
	res, err := a.Svc.ClaimTask(ctx(), key, fs.Arg(0), resolveAgent(*agent))
	if err != nil {
		return a.fail(err)
	}
	return a.emit(res)
}

func (a *App) cmdTaskMove(args []string) int {
	fs := flag.NewFlagSet("task move", flag.ContinueOnError)
	db := fs.String("db", defaultDB, "local DB file")
	board := fs.String("board", "", "board key")
	agent := fs.String("agent", "", "identity")
	to := fs.String("to", "", "target status key (required)")
	note := fs.String("note", "", "note (required for note-gated targets)")
	version := fs.Int("version", -1, "expected task version (optimistic concurrency; ignored with --subtree)")
	subtree := fs.Bool("subtree", false, "move the task's whole subtree (root + every descendant, children before parent); --version is ignored")
	if err := parseInterleaved(fs, args); err != nil {
		return parseExit(err)
	}
	if fs.NArg() != 1 || *to == "" {
		a.failf(model.CodeBadRequest, "task move: <key> --to <status>")
		return 1
	}
	if err := a.open(*db); err != nil {
		return a.fail(err)
	}
	key, err := a.resolveBoard(*board)
	if err != nil {
		return a.fail(err)
	}
	if *subtree {
		// The bulk path (LIA-251): the report is stdout; a refused row
		// is a visible failure — no silent partial success.
		rep, err := a.Svc.SubtreeMove(ctx(), key, fs.Arg(0), *to, *note, resolveAgent(*agent))
		if err != nil {
			return a.fail(err)
		}
		if code := a.emit(rep); code != 0 {
			return code
		}
		if rep.Refused > 0 {
			return 1
		}
		return 0
	}
	var v *int
	if *version >= 0 {
		vv := *version
		v = &vv
	}
	t, err := a.Svc.MoveTask(ctx(), key, fs.Arg(0), *to, *note, v, resolveAgent(*agent))
	if err != nil {
		return a.fail(err)
	}
	return a.emit(t)
}

// cmdTaskPatch — patch a task's fields (the CLI face of the patch
// surface, REST parity: PATCH .../tasks/{key}). The engine's patch
// contract applies as-is (the engine is the law): version required,
// priority 0..5, the reviewer must differ from the acting agent and the
// assignee, the label list is replaced wholesale, and the assignee-only
// declarations — the artifacts (the PR the work lands in, M8 D5) and the
// declared scope (the path globs the work may touch, M11 LIA-127) — are
// settable by the assignee only (non-assignee → NOT_ASSIGNEE). The paths
// list is replaced wholesale; clearing it back to the default scope is
// the REST face's empty list (the CLI's repeatable flags cannot express
// "no value", the same as labels).
func (a *App) cmdTaskPatch(args []string) int {
	fs := flag.NewFlagSet("task patch", flag.ContinueOnError)
	db := fs.String("db", defaultDB, "local DB file")
	board := fs.String("board", "", "board key")
	agent := fs.String("agent", "", "identity")
	artifacts := fs.String("artifacts", "",
		`artifact list JSON: [{"kind":"pr","ref":"29","url":"..."}] — "[]" clears`)
	steps := fs.String("steps", "",
		`step list JSON: [{"text":"...","state":"pending"}] — "[]" clears; assignee only; the engine validates the shape (a malformed step is a named refusal)`)
	priority := fs.Int("priority", -1, "priority 0..5")
	reviewer := fs.String("reviewer", "", "reviewer agent name (must differ from you and the assignee)")
	var labels, paths stringSlice
	fs.Var(&labels, "label", "label (repeatable; the label list is replaced wholesale — pass every label that should remain)")
	fs.Var(&paths, "path", "declared scope glob (repeatable; the paths list is replaced wholesale — pass every glob that should remain; assignee only)")
	version := fs.Int("version", -1, "expected task version (required, optimistic concurrency)")
	dueS := fs.String("due", "", "due: ISO-8601 (RFC3339) instant; the CLI cannot express 'clear the due' (same as labels — use the REST face with due=\"\")")
	title := fs.String("title", "", "amend the title (the text amend: unclaimed, artifact-free rows only)")
	desc := fs.String("desc", "", "amend the description (the text amend; the CLI cannot express 'clear the description' — use the REST face with description=\"\")")
	riskS := fs.String("risk", "", "risk level: low|medium|high; assignee only; the CLI cannot express 'clear the risk' (same as labels — use the REST face with risk=\"\")")
	workingMemory := fs.String("working-memory", "", "the row's living current-state note (the agent's mid-work progress, carried across sessions); assignee only; the CLI cannot express 'clear it' (use the REST face with working_memory=\"\")")
	if err := parseInterleaved(fs, args); err != nil {
		return parseExit(err)
	}
	if fs.NArg() != 1 || *version < 0 ||
		(*artifacts == "" && *steps == "" && *priority < 0 && *reviewer == "" && len(labels) == 0 && len(paths) == 0 && *dueS == "" && *title == "" && *desc == "" && *riskS == "" && *workingMemory == "") {
		a.failf(model.CodeBadRequest,
			"task patch: <key> --version <n> plus at least one of --artifacts <json> / --steps <json> / --priority N / --reviewer A / --label L / --path G / --due T / --title S / --desc S / --risk L / --working-memory S")
		return 1
	}
	p := logic.TaskPatch{}
	if *artifacts != "" {
		var arts []model.Artifact
		if err := json.Unmarshal([]byte(*artifacts), &arts); err != nil {
			a.failf(model.CodeBadRequest, "artifacts: invalid JSON: %v", err)
			return 1
		}
		p.Artifacts = &arts
	}
	if *steps != "" {
		var st []model.Step
		if err := json.Unmarshal([]byte(*steps), &st); err != nil {
			a.failf(model.CodeBadRequest, "steps: invalid JSON: %v", err)
			return 1
		}
		p.Steps = &st
	}
	if *priority >= 0 {
		pr := *priority
		p.Priority = &pr
	}
	if *reviewer != "" {
		rv := *reviewer
		p.Reviewer = &rv
	}
	if len(labels) > 0 {
		l := []string(labels)
		p.Labels = &l
	}
	if len(paths) > 0 {
		pth := []string(paths)
		p.Paths = &pth
	}
	if *dueS != "" {
		d, err := logic.ParseDue(*dueS)
		if err != nil {
			return a.fail(err)
		}
		s := d.Format(time.RFC3339)
		p.Due = &s
	}
	if *title != "" {
		ti := *title
		p.Title = &ti
	}
	if *desc != "" {
		de := *desc
		p.Description = &de
	}
	if *riskS != "" {
		rk := *riskS
		p.Risk = &rk
	}
	if *workingMemory != "" {
		wm := *workingMemory
		p.WorkingMemory = &wm
	}
	if err := a.open(*db); err != nil {
		return a.fail(err)
	}
	key, err := a.resolveBoard(*board)
	if err != nil {
		return a.fail(err)
	}
	v := *version
	t, err := a.Svc.PatchTask(ctx(), key, fs.Arg(0), p, &v, resolveAgent(*agent))
	if err != nil {
		return a.fail(err)
	}
	return a.emit(t)
}

// cmdTaskBatch — the batch write face: an ordered call list in ONE write
// transaction, all-or-nothing. The calls ride the engine's tagged
// BatchCall wire form; "$N.key"/"$N.version" reference an earlier call's
// answer. --calls - reads the list from stdin.
func (a *App) cmdTaskBatch(args []string) int {
	fs := flag.NewFlagSet("task batch", flag.ContinueOnError)
	db := fs.String("db", defaultDB, "local DB file")
	board := fs.String("board", "", "board key")
	agent := fs.String("agent", "", "identity")
	callsJSON := fs.String("calls", "",
		`the ordered call list JSON: [{"op":"create","spec":{"title":"..."}},...] — ops: create, patch, move, done, comment; "$N.key"/"$N.version" reference an earlier call's answer; "-" reads stdin`)
	if err := parseInterleaved(fs, args); err != nil {
		return parseExit(err)
	}
	if fs.NArg() != 0 || *callsJSON == "" {
		a.failf(model.CodeBadRequest,
			`task batch: --calls <json> (the ordered call list; "-" for stdin) — ops: create, patch, move, done, comment`)
		return 1
	}
	raw := []byte(*callsJSON)
	if *callsJSON == "-" {
		b, err := io.ReadAll(os.Stdin)
		if err != nil {
			a.failf(model.CodeBadRequest, "calls: reading stdin: %v", err)
			return 1
		}
		raw = b
	}
	var calls []logic.BatchCall
	if err := json.Unmarshal(raw, &calls); err != nil {
		a.failf(model.CodeBadRequest, "calls: invalid JSON: %v", err)
		return 1
	}
	if err := a.open(*db); err != nil {
		return a.fail(err)
	}
	key, err := a.resolveBoard(*board)
	if err != nil {
		return a.fail(err)
	}
	results, err := a.Svc.Batch(ctx(), key, calls, resolveAgent(*agent))
	if err != nil {
		return a.fail(err)
	}
	return a.emit(results)
}

func (a *App) cmdTaskComment(args []string) int {
	fs := flag.NewFlagSet("task comment", flag.ContinueOnError)
	db := fs.String("db", defaultDB, "local DB file")
	board := fs.String("board", "", "board key")
	agent := fs.String("agent", "", "identity")
	body := fs.String("body", "", "comment body (required)")
	at := fs.String("at", "", "mention an agent (their name)")
	if err := parseInterleaved(fs, args); err != nil {
		return parseExit(err)
	}
	if fs.NArg() != 1 || *body == "" {
		a.failf(model.CodeBadRequest, "task comment: <key> --body <text>")
		return 1
	}
	if err := a.open(*db); err != nil {
		return a.fail(err)
	}
	key, err := a.resolveBoard(*board)
	if err != nil {
		return a.fail(err)
	}
	cm, err := a.Svc.AddComment(ctx(), key, fs.Arg(0), *body, *at, resolveAgent(*agent))
	if err != nil {
		return a.fail(err)
	}
	return a.emit(cm)
}

// cmdTaskComments — the native comment-thread read: one page of a task's
// comments, newest first (the resume point). Same service call the REST
// face makes (GET .../tasks/{key}/comments) — the engine is the law.
// JSON mode (the default) emits the page envelope; --table renders a
// block per comment (bodies are multi-line, so no columnar table).
func (a *App) cmdTaskComments(args []string) int {
	fs := flag.NewFlagSet("task comments", flag.ContinueOnError)
	db := fs.String("db", defaultDB, "local DB file")
	board := fs.String("board", "", "board key")
	limit := fs.Int("limit", 0, "page size (default 50, max 200)")
	cursor := fs.String("cursor", "", "page cursor (from next_cursor)")
	if err := parseInterleaved(fs, args); err != nil {
		return parseExit(err)
	}
	if fs.NArg() != 1 {
		a.failf(model.CodeBadRequest, "task comments: <key> [--limit N] [--cursor C]")
		return 1
	}
	if err := a.open(*db); err != nil {
		return a.fail(err)
	}
	key, err := a.resolveBoard(*board)
	if err != nil {
		return a.fail(err)
	}
	cur := 0
	if *cursor != "" {
		cur, err = strconv.Atoi(*cursor)
		if err != nil {
			return a.fail(model.New(model.CodeBadRequest, "bad cursor "+*cursor))
		}
	}
	page, err := a.Svc.ListComments(ctx(), key, fs.Arg(0), *limit, cur)
	if err != nil {
		return a.fail(err)
	}
	if a.Table {
		return a.outTableComments(page)
	}
	return a.emit(page)
}

// cmdTaskBlock — block a task with a reason (the ops-task convention,
// AGENTS.md: the reason names the exact action the row waits on). The
// move law applies in full (block only from ready/active/review; the
// reason is required). No --version flag: the engine takes an absent
// version as "no concurrency check"; in remote mode the client reads
// the task's current version itself (the REST contract requires one on
// the wire — a concurrent change surfaces as VERSION_CONFLICT, retry).
func (a *App) cmdTaskBlock(args []string) int {
	fs := flag.NewFlagSet("task block", flag.ContinueOnError)
	db := fs.String("db", defaultDB, "local DB file")
	board := fs.String("board", "", "board key")
	agent := fs.String("agent", "", "identity")
	reason := fs.String("reason", "", "why it is blocked (required)")
	if err := parseInterleaved(fs, args); err != nil {
		return parseExit(err)
	}
	if fs.NArg() != 1 || *reason == "" {
		a.failf(model.CodeBadRequest, "task block: <key> --reason <text>")
		return 1
	}
	if err := a.open(*db); err != nil {
		return a.fail(err)
	}
	key, err := a.resolveBoard(*board)
	if err != nil {
		return a.fail(err)
	}
	b, err := a.Svc.GetBoard(ctx(), key)
	if err != nil {
		return a.fail(err)
	}
	blockedSt, ok := b.Workflow.ByRole(model.RoleBlocked)
	if !ok {
		return a.fail(model.New(model.CodeWorkflowInvalid, "board workflow has no blocked role"))
	}
	t, err := a.Svc.MoveTask(ctx(), key, fs.Arg(0), blockedSt.Key, *reason, nil, resolveAgent(*agent))
	if err != nil {
		return a.fail(err)
	}
	return a.emit(t)
}

// cmdTaskUnblock — return a blocked task to the status it was blocked
// from (the stored blocked_status; the caller never guesses it). No
// --version flag: the dedicated endpoint takes an optional version, and
// the engine treats an absent one as "no concurrency check". The optional
// --note rides the unblock transition event (why the row re-armed — the
// exit side of the block-with-reason convention).
func (a *App) cmdTaskUnblock(args []string) int {
	fs := flag.NewFlagSet("task unblock", flag.ContinueOnError)
	db := fs.String("db", defaultDB, "local DB file")
	board := fs.String("board", "", "board key")
	agent := fs.String("agent", "", "identity")
	note := fs.String("note", "", "why the row re-armed (rides the unblock event)")
	if err := parseInterleaved(fs, args); err != nil {
		return parseExit(err)
	}
	if fs.NArg() != 1 {
		a.failf(model.CodeBadRequest, "task unblock: <key>")
		return 1
	}
	if err := a.open(*db); err != nil {
		return a.fail(err)
	}
	key, err := a.resolveBoard(*board)
	if err != nil {
		return a.fail(err)
	}
	t, err := a.Svc.Unblock(ctx(), key, fs.Arg(0), *note, nil, resolveAgent(*agent))
	if err != nil {
		return a.fail(err)
	}
	return a.emit(t)
}

// cmdTaskRelease — return a held task to the ready pool: the assignee's
// voluntary release (M10, LIA-93). The row is re-armed for any agent
// (assignee and claim TTL cleared). Active-role rows only — review rows
// exit via approve/reject (or cancel), blocked rows via unblock. The
// optional note rides the event (why the row is back in the pool). No
// --version flag: the dedicated endpoint takes an optional version, and
// the engine treats an absent one as "no concurrency check" (the unblock
// verb's convention).
func (a *App) cmdTaskRelease(args []string) int {
	fs := flag.NewFlagSet("task release", flag.ContinueOnError)
	db := fs.String("db", defaultDB, "local DB file")
	board := fs.String("board", "", "board key")
	agent := fs.String("agent", "", "identity (must be the task's assignee)")
	note := fs.String("note", "", "release note (optional; rides the event)")
	if err := parseInterleaved(fs, args); err != nil {
		return parseExit(err)
	}
	if fs.NArg() != 1 {
		a.failf(model.CodeBadRequest, "task release: <key> [--note N]")
		return 1
	}
	if err := a.open(*db); err != nil {
		return a.fail(err)
	}
	key, err := a.resolveBoard(*board)
	if err != nil {
		return a.fail(err)
	}
	t, err := a.Svc.Release(ctx(), key, fs.Arg(0), *note, nil, resolveAgent(*agent))
	if err != nil {
		return a.fail(err)
	}
	return a.emit(t)
}

func (a *App) cmdTaskApprove(args []string) int {
	fs := flag.NewFlagSet("task approve", flag.ContinueOnError)
	db := fs.String("db", defaultDB, "local DB file")
	board := fs.String("board", "", "board key")
	agent := fs.String("agent", "", "identity (must be the task's reviewer)")
	note := fs.String("note", "", "approval note (required for evidence-gated end)")
	version := fs.Int("version", -1, "expected task version (optimistic concurrency)")
	if err := parseInterleaved(fs, args); err != nil {
		return parseExit(err)
	}
	if fs.NArg() != 1 {
		a.failf(model.CodeBadRequest, "task approve: <key> --note <text>")
		return 1
	}
	if err := a.open(*db); err != nil {
		return a.fail(err)
	}
	key, err := a.resolveBoard(*board)
	if err != nil {
		return a.fail(err)
	}
	var v *int
	if *version >= 0 {
		vv := *version
		v = &vv
	}
	t, err := a.Svc.Approve(ctx(), key, fs.Arg(0), *note, v, resolveAgent(*agent))
	if err != nil {
		return a.fail(err)
	}
	return a.emit(t)
}

func (a *App) cmdTaskReject(args []string) int {
	fs := flag.NewFlagSet("task reject", flag.ContinueOnError)
	db := fs.String("db", defaultDB, "local DB file")
	board := fs.String("board", "", "board key")
	agent := fs.String("agent", "", "identity (must be the task's reviewer)")
	note := fs.String("note", "", "rejection note (required)")
	version := fs.Int("version", -1, "expected task version (optimistic concurrency)")
	if err := parseInterleaved(fs, args); err != nil {
		return parseExit(err)
	}
	if fs.NArg() != 1 || *note == "" {
		a.failf(model.CodeBadRequest, "task reject: <key> --note <text>")
		return 1
	}
	if err := a.open(*db); err != nil {
		return a.fail(err)
	}
	key, err := a.resolveBoard(*board)
	if err != nil {
		return a.fail(err)
	}
	var v *int
	if *version >= 0 {
		vv := *version
		v = &vv
	}
	t, err := a.Svc.Reject(ctx(), key, fs.Arg(0), *note, v, resolveAgent(*agent))
	if err != nil {
		return a.fail(err)
	}
	return a.emit(t)
}

// cmdTaskPR — the PR-fact surface (M10, LIA-60, docs/
// github-integration.md §2). Two shapes through one verb:
//
//	report (needs --ref + exactly one of --state / --error-class /
//	--review-verdict):
//
//	  task pr <key> --ref 7 --state open
//	  task pr <key> --ref 7 --state merged --commit <sha> --merged-at <ts>
//	  task pr <key> --ref 7 --error-class rate-limited
//	  task pr <key> --ref 7 --review-verdict fail --review-note <ref>
//
//	read (no observation flag):
//
//	  task pr <key>           — all of the task's facts
//	  task pr <key> --ref 7   — one fact
//
// Report and read route through the same service surface, so local and
// remote agree (the I10 gate pins both). The agent flag is the reporting
// identity (a registered agent only). The observation law (exactly one of
// state / error class / verdict, the verdict's note requirement, where the
// merged evidence rides) is the engine's (internal/logic/prfacts.go): the
// flags map 1:1 onto the report, so a violation reaches the engine and
// surfaces the engine's canonical error — the same message the MCP and
// REST faces return for the same report (M12, LIA-182).
func (a *App) cmdTaskPR(args []string) int {
	fs := flag.NewFlagSet("task pr", flag.ContinueOnError)
	db := fs.String("db", defaultDB, "local DB file")
	board := fs.String("board", "", "board key")
	agent := fs.String("agent", "", "identity (the reporting agent; registered agents only)")
	ref := fs.String("ref", "", "PR number (must match a kind=\"pr\" artifact on the task; required to report)")
	state := fs.String("state", "", "observed PR state: open | merged | closed")
	commit := fs.String("commit", "", "merge commit SHA (required with --state merged)")
	mergedAt := fs.String("merged-at", "", "merge time, RFC3339 (required with --state merged)")
	errorClass := fs.String("error-class", "", "query failure class: unreachable | rate-limited | unauthorized | not-found")
	reviewVerdict := fs.String("review-verdict", "", "review verdict: pass | fail (needs --review-note; orthogonal to --state)")
	reviewNote := fs.String("review-note", "", "the verdict's findings reference (required with --review-verdict)")
	if err := parseInterleaved(fs, args); err != nil {
		return parseExit(err)
	}
	if fs.NArg() != 1 {
		a.failf(model.CodeBadRequest, "task pr: <key> [--ref N] [--state S | --error-class E | --review-verdict V]")
		return 1
	}
	reporting := *state != "" || *errorClass != "" || *reviewVerdict != ""
	if reporting && *ref == "" {
		a.failf(model.CodeBadRequest, "task pr: a report needs --ref (the PR number)")
		return 1
	}
	if err := a.open(*db); err != nil {
		return a.fail(err)
	}
	key, err := a.resolveBoard(*board)
	if err != nil {
		return a.fail(err)
	}
	if !reporting {
		page, err := a.Svc.ListPRFacts(ctx(), key, fs.Arg(0))
		if err != nil {
			return a.fail(err)
		}
		if *ref != "" {
			out := make([]model.PRFact, 0, 1)
			for _, f := range page.Items {
				if f.PR == *ref {
					out = append(out, f)
				}
			}
			return a.emit(model.Page[model.PRFact]{Items: out})
		}
		return a.emit(page)
	}
	// 1:1 flag → report mapping: every flag the user set rides the
	// report, so a broken combination (two observations, a verdict
	// without its note, evidence on the wrong class) reaches the engine
	// and is refused with the engine's canonical error — byte-identical
	// to what the MCP and REST faces return for the same report.
	rep := model.PRFactReport{
		PR:            *ref,
		State:         *state,
		MergeCommit:   *commit,
		ErrorClass:    *errorClass,
		ReviewVerdict: *reviewVerdict,
		ReviewNote:    *reviewNote,
	}
	if *mergedAt != "" {
		ts, err := time.Parse(time.RFC3339, *mergedAt)
		if err != nil {
			a.failf(model.CodeBadRequest, "task pr: --merged-at is not RFC3339: %v", err)
			return 1
		}
		rep.MergedAt = &ts
	}
	f, err := a.Svc.ReportPRFact(ctx(), key, fs.Arg(0), rep, resolveAgent(*agent))
	if err != nil {
		return a.fail(err)
	}
	return a.emit(f)
}

// cmdTaskArtifact — `task artifact <key>` (M13, LIA-312): the task's
// artifact bodies — plan/markdown as inline text, diff as the diff text
// (the renderable kinds); pr/gate carry the reference line only. The
// read is the same one-board-read as task get (the artifacts ride the
// task JSON, local and remote).
func (a *App) cmdTaskArtifact(args []string) int {
	fb := flag.NewFlagSet("task artifact", flag.ContinueOnError)
	db := fb.String("db", defaultDB, "local DB file")
	board := fb.String("board", "", "board key")
	agent := fb.String("agent", "", "identity (a named read stamps the thread-read watermark)")
	if err := parseInterleaved(fb, args); err != nil {
		return parseExit(err)
	}
	if fb.NArg() != 1 {
		a.failf(model.CodeBadRequest, "task artifact: <key>")
		return 1
	}
	if err := a.open(*db); err != nil {
		return a.fail(err)
	}
	key, err := a.resolveBoard(*board)
	if err != nil {
		return a.fail(err)
	}
	st, err := a.Svc.GetTask(ctx(), key, fb.Arg(0), resolveAgent(*agent))
	if err != nil {
		return a.fail(err)
	}
	fmt.Fprintln(os.Stdout, st.Task.Key+":")
	if len(st.Task.Artifacts) == 0 {
		fmt.Fprintln(os.Stdout, "  (no artifacts)")
		return 0
	}
	for i, art := range st.Task.Artifacts {
		head := fmt.Sprintf("  [%d] %s ref=%s", i, art.Kind, art.Ref)
		if art.Commit != "" {
			head += " commit=" + art.Commit
		}
		if art.URL != "" {
			head += " url=" + art.URL
		}
		if art.Note != "" {
			head += " note=" + art.Note
		}
		fmt.Fprintln(os.Stdout, head)
		if art.Body != "" {
			fmt.Fprintln(os.Stdout, art.Body)
			fmt.Fprintln(os.Stdout)
		}
	}
	return 0
}

// outTableTasks renders a task page for humans.
func (a *App) outTableTasks(page *model.Page[model.Task]) int {
	w := bufio.NewWriter(os.Stdout)
	defer w.Flush()
	fmt.Fprintln(w, "KEY\tSTATUS\tASSIGNEE\tPRI\tTITLE")
	for _, t := range page.Items {
		fmt.Fprintf(w, "%s\t%s\t%s\t%d\t%s\n", t.Key, t.Status, t.Assignee, t.Priority, t.Title)
	}
	if page.NextCursor != nil {
		fmt.Fprintf(w, "... next_cursor=%s\n", *page.NextCursor)
	}
	return 0
}

// outTableComments renders a comment page for humans: a block per comment
// (header line, then the body verbatim) — the body is the content and is
// multi-line, so a columnar table would mangle the thread.
func (a *App) outTableComments(page *model.Page[model.Comment]) int {
	w := bufio.NewWriter(os.Stdout)
	defer w.Flush()
	for _, c := range page.Items {
		at := ""
		if c.At != nil {
			at = *c.At
		}
		fmt.Fprintf(w, "#%d  %s  at=%s  %s\n", c.ID, c.Author, at, c.CreatedAt)
		fmt.Fprintln(w, c.Body)
		fmt.Fprintln(w)
	}
	if page.NextCursor != nil {
		fmt.Fprintf(w, "... next_cursor=%s\n", *page.NextCursor)
	}
	return 0
}

// ---- the work loop ---------------------------------------------------------

func (a *App) cmdClaim(args []string) int {
	fs := flag.NewFlagSet("claim", flag.ContinueOnError)
	db := fs.String("db", defaultDB, "local DB file")
	board := fs.String("board", "", "board key")
	agent := fs.String("agent", "", "identity")
	label := fs.String("label", "", "optional: claim only from ready rows carrying this label (self-selection; empty = the unfiltered claim)")
	caps := fs.String("caps", "", "optional: comma-separated capability set — claim only from ready rows whose labels intersect it (self-selection by capability; empty = the unfiltered claim)")
	if err := parseInterleaved(fs, args); err != nil {
		return parseExit(err)
	}
	if fs.NArg() != 0 {
		return a.usageFail("claim: takes no positional arguments (got: %s)", strings.Join(fs.Args(), " "))
	}
	if err := a.open(*db); err != nil {
		return a.fail(err)
	}
	key, err := a.resolveBoard(*board)
	if err != nil {
		return a.fail(err)
	}
	var capSet []string
	if *caps != "" {
		capSet = strings.Split(*caps, ",")
	}
	res, err := a.Svc.Claim(ctx(), key, resolveAgent(*agent), *label, capSet)
	if err != nil {
		return a.fail(err)
	}
	return a.emit(res)
}

func (a *App) cmdNext(args []string) int {
	fs := flag.NewFlagSet("next", flag.ContinueOnError)
	db := fs.String("db", defaultDB, "local DB file")
	board := fs.String("board", "", "board key")
	agent := fs.String("agent", "", "identity")
	if err := parseInterleaved(fs, args); err != nil {
		return parseExit(err)
	}
	if fs.NArg() != 0 {
		return a.usageFail("next: takes no positional arguments (got: %s)", strings.Join(fs.Args(), " "))
	}
	if err := a.open(*db); err != nil {
		return a.fail(err)
	}
	key, err := a.resolveBoard(*board)
	if err != nil {
		return a.fail(err)
	}
	t, err := a.Svc.NextTask(ctx(), key, resolveAgent(*agent))
	if err != nil {
		return a.fail(err)
	}
	return a.emit(t)
}

func (a *App) cmdDone(args []string) int {
	fs := flag.NewFlagSet("done", flag.ContinueOnError)
	db := fs.String("db", defaultDB, "local DB file")
	board := fs.String("board", "", "board key")
	agent := fs.String("agent", "", "identity")
	note := fs.String("note", "", "evidence note (required)")
	version := fs.Int("version", -1, "expected task version (optimistic concurrency)")
	if err := parseInterleaved(fs, args); err != nil {
		return parseExit(err)
	}
	if fs.NArg() != 1 || *note == "" {
		a.failf(model.CodeBadRequest, "done: <key> --note <evidence>")
		return 1
	}
	if err := a.open(*db); err != nil {
		return a.fail(err)
	}
	key, err := a.resolveBoard(*board)
	if err != nil {
		return a.fail(err)
	}
	var v *int
	if *version >= 0 {
		vv := *version
		v = &vv
	}
	// Done resolves the board's primary end status and applies the evidence
	// + review-gate rules (logic.Done) — same law as task_move, one less
	// flag for the common path.
	t, err := a.Svc.Done(ctx(), key, fs.Arg(0), *note, v, resolveAgent(*agent))
	if err != nil {
		return a.fail(err)
	}
	return a.emit(t)
}

// cmdCeilingReset — the operator's attempt-ceiling reset (LIA-449,
// docs/llm-surfaces.md §4a): the human "resume" decision on a row the
// engine force-blocked at the ops ceiling. One durable ceiling-reset event
// starts a new counting epoch; the row's status is untouched (unblock is
// the status verb). The note is required — it rides the reset event as the
// reason. This verb is the operator surface: local mode calls the engine
// with the operator caller class; remote mode posts to the server, which
// applies the class law to the caller's token (an agent-class token is
// refused with FORBIDDEN — a client never decides the law).
func (a *App) cmdCeilingReset(args []string) int {
	fs := flag.NewFlagSet("ceiling-reset", flag.ContinueOnError)
	db := fs.String("db", defaultDB, "local DB file")
	board := fs.String("board", "", "board key")
	agent := fs.String("agent", "", "identity")
	note := fs.String("note", "", "reason note (required)")
	if err := parseInterleaved(fs, args); err != nil {
		return parseExit(err)
	}
	if fs.NArg() != 1 || *note == "" {
		a.failf(model.CodeBadRequest, "ceiling-reset: <key> --note <reason>")
		return 1
	}
	if err := a.open(*db); err != nil {
		return a.fail(err)
	}
	key, err := a.resolveBoard(*board)
	if err != nil {
		return a.fail(err)
	}
	t, err := a.Svc.ResetAttemptCeiling(ctx(), key, fs.Arg(0), *note, resolveAgent(*agent), model.CallerOperator)
	if err != nil {
		return a.fail(err)
	}
	return a.emit(t)
}

// ---- observation -----------------------------------------------------------

// cmdHealth reports liveness + build identity (LIA-15). Remote mode
// probes the server's public /healthz — no token required — and answers
// "which binary is the board running?" in one command; the version field
// is the container's stamped identity (the source commit, -dirty
// suffixed when the build was dirty). Local mode answers from the
// in-process engine: the binary you are running.
// cmdHandover — hand a held task (the active role, or the blocked role —
// M9 D1, the vanished-assignee takeover) to a named successor
// (docs/engine-features.md, LIA-38/LIA-47). Local mode: engine in-process;
// remote mode: POST .../tasks/{key}/handover. The exit-code law is the
// standing map: NOTE_REQUIRED/FORBIDDEN_TRANSITION → 4, NOT_FOUND → 2,
// FORBIDDEN (self-handover) → 1.
func (a *App) cmdHandover(args []string) int {
	fs := flag.NewFlagSet("handover", flag.ContinueOnError)
	db := fs.String("db", defaultDB, "local DB file")
	board := fs.String("board", "", "board key")
	agent := fs.String("agent", "", "identity (the initiator, stamped on the event)")
	to := fs.String("to", "", "successor agent (required)")
	note := fs.String("note", "", "handover note (required: what is done, what is open)")
	branch := fs.String("branch", "", "WIP branch/commit ref (optional; empty = abandon variant)")
	if err := parseInterleaved(fs, args); err != nil {
		return parseExit(err)
	}
	if fs.NArg() != 1 || *to == "" || *note == "" {
		a.failf(model.CodeBadRequest, "handover: <key> --to <agent> --note <evidence> [--branch <ref>]")
		return 1
	}
	if err := a.open(*db); err != nil {
		return a.fail(err)
	}
	key, err := a.resolveBoard(*board)
	if err != nil {
		return a.fail(err)
	}
	var bp *string
	if *branch != "" {
		bp = branch
	}
	t, err := a.Svc.Handover(ctx(), key, fs.Arg(0), *to, *note, bp, resolveAgent(*agent))
	if err != nil {
		return a.fail(err)
	}
	return a.emit(t)
}

func (a *App) cmdHealth(args []string) int {
	fs := flag.NewFlagSet("health", flag.ContinueOnError)
	db := fs.String("db", defaultDB, "local DB file")
	if err := parseInterleaved(fs, args); err != nil {
		return parseExit(err)
	}
	if fs.NArg() != 0 {
		return a.usageFail("health: takes no positional arguments (got: %s)", strings.Join(fs.Args(), " "))
	}
	if err := a.open(*db); err != nil {
		return a.fail(err)
	}
	h, err := a.Svc.Health(ctx())
	if err != nil {
		return a.fail(err)
	}
	return a.emit(h)
}

// cmdAttention — `attention [--board B] [--agent X] [--limit N]
// [--cursor C]` (M13, LIA-311): the pending-decision window. The board
// selector follows the roster law: an explicit --board, else the
// agent's LIAISELY_BOARD, else the single board. The identity flag is
// --agent; --actor is its deprecated alias (one release cycle: it
// warns on stderr, then goes). The agent is optional (the
// actor-independent reasons stand alone). The machine surface is the
// page JSON; a human can read it straight — the entries are small.
func (a *App) cmdAttention(args []string) int {
	fs := flag.NewFlagSet("attention", flag.ContinueOnError)
	db := fs.String("db", defaultDB, "local DB file")
	board := fs.String("board", "", "board key (empty = LIAISELY_BOARD, else the single board)")
	agent := fs.String("agent", "", "identity (whose click the window is for; empty = the actor-independent reasons only)")
	actor := fs.String("actor", "", "deprecated: use --agent (one release cycle; warns on stderr)")
	limit := fs.Int("limit", 0, "page size (default 50, max 200)")
	cursor := fs.Int("cursor", 0, "page cursor (integer offset from next_cursor)")
	if err := parseInterleaved(fs, args); err != nil {
		return parseExit(err)
	}
	if fs.NArg() != 0 {
		return a.usageFail("attention: takes no positional arguments (got: %s)", strings.Join(fs.Args(), " "))
	}
	// The identity-flag law: --agent is the name; --actor is the
	// deprecated alias. It warns on stderr and wins while --agent is
	// empty; a disagreement refuses (no ambiguous identity).
	if *actor != "" {
		fmt.Fprintf(os.Stderr, "attention: --actor is deprecated; use --agent\n")
		if *agent == "" {
			*agent = *actor
		} else if *agent != *actor {
			return a.usageFail("attention: --agent (%q) and --actor (%q) disagree — name one identity", *agent, *actor)
		}
	}
	if err := a.open(*db); err != nil {
		return a.fail(err)
	}
	// Board resolution (the roster law): explicit, env, single.
	b := *board
	if b == "" {
		b = os.Getenv("LIAISELY_BOARD")
	}
	if b == "" {
		boards, berr := a.Svc.ListBoards(ctx())
		if berr != nil {
			return a.fail(berr)
		}
		if len(boards) == 1 {
			b = boards[0].Key
		}
	}
	if b == "" {
		return a.usageFail("attention: no board selected (--board or LIAISELY_BOARD)")
	}
	page, err := a.Svc.Attention(ctx(), b, *agent, *limit, *cursor)
	if err != nil {
		return a.fail(err)
	}
	return a.emit(page)
}

// cmdSummary — `summary [--board B] [--agent X]` (M14, LIA-611): the
// one-call board read — the actor's active rows (me), the pending-
// decision window (attention), the roster, the board's counts. Pure
// read: no state change, no events. The board selector follows the
// roster law: an explicit --board, else the agent's LIAISELY_BOARD,
// else the single board. The identity flag is --agent; --actor is its
// deprecated alias (one release cycle: it warns on stderr, then
// goes). The agent is optional (absent = no me section).
// The machine surface is the deck JSON; every section is an explicit
// array (a quiet agent gets an empty deck, never null).
func (a *App) cmdSummary(args []string) int {
	fs := flag.NewFlagSet("summary", flag.ContinueOnError)
	db := fs.String("db", defaultDB, "local DB file")
	board := fs.String("board", "", "board key (empty = LIAISELY_BOARD, else the single board)")
	agent := fs.String("agent", "", "identity (whose rows the me section lists; empty = no me section)")
	actor := fs.String("actor", "", "deprecated: use --agent (one release cycle; warns on stderr)")
	if err := parseInterleaved(fs, args); err != nil {
		return parseExit(err)
	}
	if fs.NArg() != 0 {
		return a.usageFail("summary: takes no positional arguments (got: %s)", strings.Join(fs.Args(), " "))
	}
	// The identity-flag law: --agent is the name; --actor is the
	// deprecated alias. It warns on stderr and wins while --agent is
	// empty; a disagreement refuses (no ambiguous identity).
	if *actor != "" {
		fmt.Fprintf(os.Stderr, "summary: --actor is deprecated; use --agent\n")
		if *agent == "" {
			*agent = *actor
		} else if *agent != *actor {
			return a.usageFail("summary: --agent (%q) and --actor (%q) disagree — name one identity", *agent, *actor)
		}
	}
	if err := a.open(*db); err != nil {
		return a.fail(err)
	}
	// Board resolution (the roster law): explicit, env, single.
	b := *board
	if b == "" {
		b = os.Getenv("LIAISELY_BOARD")
	}
	if b == "" {
		boards, berr := a.Svc.ListBoards(ctx())
		if berr != nil {
			return a.fail(berr)
		}
		if len(boards) == 1 {
			b = boards[0].Key
		}
	}
	if b == "" {
		return a.usageFail("summary: no board selected (--board or LIAISELY_BOARD)")
	}
	out, err := a.Svc.Summary(ctx(), b, *agent)
	if err != nil {
		return a.fail(err)
	}
	return a.emit(out)
}

func (a *App) cmdWho(args []string) int {
	fs := flag.NewFlagSet("who", flag.ContinueOnError)
	db := fs.String("db", defaultDB, "local DB file")
	board := fs.String("board", "", "board key (scopes the roster to that board; empty = LIAISELY_BOARD, else the single board, else the global roster)")
	if err := parseInterleaved(fs, args); err != nil {
		return parseExit(err)
	}
	if fs.NArg() != 0 {
		return a.usageFail("who: takes no positional arguments (got: %s)", strings.Join(fs.Args(), " "))
	}
	if err := a.open(*db); err != nil {
		return a.fail(err)
	}
	// Board-scoped roster (M11, LIA-129): an explicit --board, else the
	// agent's LIAISELY_BOARD, else the single board. With several boards and
	// no selector there is no board to scope to — the global roster.
	var (
		agents []model.Agent
		err    error
	)
	switch {
	case *board != "":
		agents, err = a.Svc.WhoBoard(ctx(), *board)
	case os.Getenv("LIAISELY_BOARD") != "":
		agents, err = a.Svc.WhoBoard(ctx(), os.Getenv("LIAISELY_BOARD"))
	default:
		boards, berr := a.Svc.ListBoards(ctx())
		if berr != nil {
			return a.fail(berr)
		}
		if len(boards) == 1 {
			agents, err = a.Svc.WhoBoard(ctx(), boards[0].Key)
		} else {
			agents, err = a.Svc.Who(ctx())
		}
	}
	if err != nil {
		return a.fail(err)
	}
	// The server's build identity (LIA-181): locally the stamp of this
	// process (it is the server); remotely /healthz's version — the same
	// value every who surface returns, so a running MCP session can
	// compare it against its handshake to spot a mid-session upgrade.
	page := model.WhoPage{Items: agents}
	if page.Items == nil {
		page.Items = []model.Agent{}
	}
	if h, herr := a.Svc.Health(ctx()); herr == nil {
		page.Server = h.Version
	}
	if a.Table {
		w := bufio.NewWriter(os.Stdout)
		defer w.Flush()
		// STATE and BLOCKED make the parked-vs-dead distinction a single
		// glance: parked = assigned to a blocked row (human wait), dead =
		// stale with nothing assigned.
		fmt.Fprintln(w, "NAME	STATE	ALIVE	LAST_SEEN	HELD	BLOCKED")
		for _, ag := range agents {
			held := ""
			if ag.HeldTask != nil {
				held = *ag.HeldTask
			}
			blocked := ""
			if ag.BlockedTask != nil {
				blocked = *ag.BlockedTask
			}
			fmt.Fprintf(w, "%s	%s	%v	%s	%s	%s\n", ag.Name, ag.State, ag.Alive, ag.LastSeen, held, blocked)
		}
		fmt.Fprintln(w, "server: "+page.Server)
		return 0
	}
	return a.emit(page)
}

func (a *App) cmdExport(args []string) int {
	fs := flag.NewFlagSet("export", flag.ContinueOnError)
	db := fs.String("db", defaultDB, "local DB file")
	board := fs.String("board", "", "board key")
	format := fs.String("format", "json",
		"the export shape: json (the machine shape — the backup unit, the default), csv (one row per task: key, board, title, status, assignee, reviewer, labels, created, updated, due, note count), html (the self-contained snapshot; no external assets)")
	if err := parseInterleaved(fs, args); err != nil {
		return parseExit(err)
	}
	if fs.NArg() != 0 {
		return a.usageFail("export: takes no positional arguments (got: %s)", strings.Join(fs.Args(), " "))
	}
	if *format != "json" && *format != exportview.FormatCSV && *format != exportview.FormatHTML {
		a.failf(model.CodeBadRequest, "export: --format must be json, csv, or html (got: %q)", *format)
		return 1
	}
	if err := a.open(*db); err != nil {
		return a.fail(err)
	}
	key, err := a.resolveBoard(*board)
	if err != nil {
		return a.fail(err)
	}
	exp, err := a.Svc.Export(ctx(), key)
	if err != nil {
		return a.fail(err)
	}
	switch *format {
	case exportview.FormatCSV:
		body, err := exportview.CSV(exp)
		if err != nil {
			return a.fail(err)
		}
		fmt.Fprint(os.Stdout, body)
	case exportview.FormatHTML:
		fmt.Fprint(os.Stdout, exportview.HTML(exp))
	default:
		return a.emit(exp)
	}
	return 0
}

// cmdLog prints an activity snapshot: a window of the durable log (NDJSON,
// one event per line) plus a final meta line with the current last seq.
// The window is --since S (events with seq > S, the default) or --tail N
// (the N most recent events of the filtered stream); --kind/--actor are
// equality filters composing with the window. The query runs in the
// engine (service EventsSnapshot — the same call the REST face makes), so
// local and remote modes agree and the face owns no filter law.
func (a *App) cmdLog(args []string) int {
	fs := flag.NewFlagSet("log", flag.ContinueOnError)
	db := fs.String("db", defaultDB, "local DB file")
	board := fs.String("board", "", "board key (empty = all boards)")
	since := fs.Int64("since", 0, "only events with seq greater than this (mutually exclusive with --tail)")
	limit := fs.Int("limit", 200, "max events (capped at 200)")
	tail := fs.Int("tail", 0, "the N most recent events of the filtered stream (mutually exclusive with --since)")
	kind := fs.String("kind", "", "only events of this kind (equality filter)")
	actor := fs.String("actor", "", "only events by this actor (equality filter)")
	task := fs.String("task", "", "only one task's events, by key (equality filter; board-scoped with --board)")
	if err := parseInterleaved(fs, args); err != nil {
		return parseExit(err)
	}
	if fs.NArg() != 0 {
		return a.usageFail("log: takes no positional arguments (got: %s)", strings.Join(fs.Args(), " "))
	}
	if *tail > 0 && *since > 0 {
		return a.fail(model.BadRequest("log: --tail and --since are mutually exclusive"))
	}
	if err := a.open(*db); err != nil {
		return a.fail(err)
	}
	boardKey := *board
	// "" means all boards; a set key means that board.
	page, err := a.Svc.EventsSnapshot(ctx(), model.EventFilter{
		Board: boardKey, Since: *since, Tail: *tail, Kind: *kind, Actor: *actor, Task: *task, Limit: *limit,
	})
	if err != nil {
		return a.fail(err)
	}
	w := bufio.NewWriter(os.Stdout)
	defer w.Flush()
	enc := json.NewEncoder(w)
	enc.SetEscapeHTML(false)
	for _, e := range page.Items {
		if err := enc.Encode(e); err != nil {
			return a.fail(err)
		}
	}
	fmt.Fprintf(w, "{\"meta\":\"last_seq\",\"seq\":%d}\n", page.LastSeq)
	return 0
}

// cmdWatch follows the activity stream: NDJSON events, one per line, until
// interrupted. Long-polls the engine's event bus in 30 s cycles so new
// commits appear promptly; --since resumes from a cursor.
func (a *App) cmdWatch(args []string) int {
	fs := flag.NewFlagSet("watch", flag.ContinueOnError)
	db := fs.String("db", defaultDB, "local DB file")
	board := fs.String("board", "", "board key (empty = all boards)")
	since := fs.Int64("since", 0, "only events with seq greater than this (0 = start at the tail — the last 200 events)")
	if err := parseInterleaved(fs, args); err != nil {
		return parseExit(err)
	}
	if fs.NArg() != 0 {
		return a.usageFail("watch: takes no positional arguments (got: %s)", strings.Join(fs.Args(), " "))
	}
	if err := a.open(*db); err != nil {
		return a.fail(err)
	}
	w := bufio.NewWriter(os.Stdout)
	defer w.Flush()
	enc := json.NewEncoder(w)
	enc.SetEscapeHTML(false)
	cursor := *since
	for {
		page, err := a.Svc.WaitEvents(ctx(), *board, cursor, 30*time.Second)
		if err != nil {
			return a.fail(err)
		}
		// Timeout with no new events: loop (the WaitEvents wait just
		// elapsed); otherwise emit the batch and advance the cursor.
		if len(page.Items) == 0 {
			continue
		}
		for _, e := range page.Items {
			if err := enc.Encode(e); err != nil {
				return a.fail(err)
			}
		}
		w.Flush()
		cursor = page.LastSeq
	}
}

// cmdWait is the CLI-side equivalent of the MCP event_wait tool: one bounded
// long-poll of the activity log. It blocks up to --timeout seconds (default
// 30, max 55; 0 = snapshot, no wait) until an event with seq > --since
// appears, then prints the NDJSON events plus the final last_seq meta line —
// the same shape as `log`, so a cursor from either feeds the other.
func (a *App) cmdWait(args []string) int {
	fs := flag.NewFlagSet("wait", flag.ContinueOnError)
	db := fs.String("db", defaultDB, "local DB file")
	board := fs.String("board", "", "board key (empty = all boards)")
	since := fs.Int64("since", 0, "only events with seq greater than this (0 = the tail — the last 200 events)")
	timeout := fs.Int("timeout", 30, "max seconds to wait (0..55; 0 = no wait)")
	if err := parseInterleaved(fs, args); err != nil {
		return parseExit(err)
	}
	if *timeout < 0 || *timeout > 55 {
		return a.fail(model.BadRequest("wait: --timeout must be 0..55 (0 = no wait)"))
	}
	if err := a.open(*db); err != nil {
		return a.fail(err)
	}
	page, err := a.Svc.WaitEvents(ctx(), *board, *since, time.Duration(*timeout)*time.Second)
	if err != nil {
		return a.fail(err)
	}
	w := bufio.NewWriter(os.Stdout)
	defer w.Flush()
	enc := json.NewEncoder(w)
	enc.SetEscapeHTML(false)
	for _, e := range page.Items {
		if err := enc.Encode(e); err != nil {
			return a.fail(err)
		}
	}
	fmt.Fprintf(w, "{\"meta\":\"last_seq\",\"seq\":%d}\n", page.LastSeq)
	return 0
}
