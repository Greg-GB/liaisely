// SPDX-License-Identifier: AGPL-3.0-only

package cli

import (
	"bufio"
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/Greg-GB/liaisely/internal/model"
	"github.com/Greg-GB/liaisely/internal/store"
)

// stringSlice is a repeatable --flag value (labels, blocked_by).
type stringSlice []string

func (s *stringSlice) String() string { return strings.Join(*s, ",") }
func (s *stringSlice) Set(v string) error {
	*s = append(*s, v)
	return nil
}

// defaultDB is the local-mode DB location (cwd).
const defaultDB = "liaisely.db"

// workflowByName maps the short workflow names to definitions.
func workflowByName(name string) (model.Workflow, error) {
	switch name {
	case "", "default", "w1":
		return model.W1Default, nil
	case "w2":
		return model.W2ReviewGated, nil
	default:
		return model.Workflow{}, model.New(model.CodeBadRequest, "unknown workflow "+name+" (want w1 or w2)")
	}
}

// loadWorkflowFile reads a workflow definition from a JSON file (board
// workflow set). The file holds the model.Workflow JSON.
func loadWorkflowFile(path string) (model.Workflow, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return model.Workflow{}, model.New(model.CodeBadRequest, "read workflow file: "+err.Error())
	}
	var wf model.Workflow
	if err := json.Unmarshal(b, &wf); err != nil {
		return model.Workflow{}, model.New(model.CodeBadRequest, "parse workflow file: "+err.Error())
	}
	return wf, nil
}

// ---- init -----------------------------------------------------------------

// cmdInit creates the local DB (if needed) and the default board.
func (a *App) cmdInit(args []string) int {
	fs := flag.NewFlagSet("init", flag.ContinueOnError)
	db := fs.String("db", defaultDB, "local DB file")
	boardKey := fs.String("board", "default", "board key to create")
	name := fs.String("name", "", "board name (default: the key)")
	prefix := fs.String("prefix", "LIA", "task key prefix")
	wfName := fs.String("workflow", "w1", "initial workflow: w1 | w2")
	demo := fs.Bool("demo", false, "seed one ready hello task on the fresh board (opt-in demo data; the default init stays clean)")
	if err := parseInterleaved(fs, args); err != nil {
		return parseExit(err)
	}
	wf, err := workflowByName(*wfName)
	if err != nil {
		return a.fail(err)
	}
	if a.EnvURL != "" {
		return a.fail(model.New(model.CodeBadRequest, "init is a local-mode command; clear LIAISELY_URL"))
	}
	if err := a.openLocal(*db); err != nil {
		return a.fail(err)
	}
	spec := model.BoardSpec{Name: *name, Key: *boardKey, Prefix: *prefix, Workflow: wf}
	if spec.Name == "" {
		spec.Name = spec.Key
	}
	board, err := a.Svc.CreateBoard(ctx(), spec, resolveAgent(""))
	if err != nil {
		return a.fail(err)
	}
	// The opt-in demo seed (M12, LIA-215): one ready hello task so a
	// fresh agent's first claim returns something — the first value of a
	// fresh board, without a human-created task. Default init stays clean
	// (no demo data by default: the flag, not the default).
	if *demo {
		if _, err := a.Svc.CreateTask(ctx(), board.Key, helloTaskSpec(), resolveAgent("")); err != nil {
			return a.fail(err)
		}
	}
	code := a.emit(board)
	// The next-step block (M12, LIA-214) rides stderr: stdout stays
	// exactly the board's JSON document — the machine contract (tooling
	// decodes the whole stream, the test harness included) — while a
	// terminal installer sees both streams. Pinned in firstrun_test.go.
	if code == 0 {
		fmt.Fprint(os.Stderr, initNextSteps(*db))
	}
	return code
}

// initNextSteps is init's human next-step block (M12, LIA-214): serve THIS
// db, then pair an agent, then the full onboarding pointer. The pairing
// step is the pair verb (LIA-211, on main): one command prints the
// paste-ready block — personal token, URL, board key, the env lines, the
// verify step. (The pre-pair-verb text — `token add` + a hand-assembled
// env line — was switched to the verb when LIA-211 merged, the recorded
// follow-up on LIA-214's thread.)
func initNextSteps(db string) string {
	return "next steps:\n" +
		"  serve the board:  liaisely serve --db " + db + "\n" +
		"  pair an agent:    liaisely pair <agent>   (the shared token; prints the pairing block: token, URL, env, verify)\n" +
		"  full onboarding:  docs/quickstart.md\n"
}

// helloTaskTitle / helloTaskDescription — the seeded hello task's content
// (M12, LIA-215): the onboarding pointer lives in the description (the
// acceptance pins it there), the title names the act.
const (
	helloTaskTitle       = "Hello from Liaisely — claim me"
	helloTaskDescription = "Claim me, read docs/quickstart.md (or the MCP onboarding resource), comment on this task with what you learned, then close me with the done command (its note carries your evidence). I am the seeded hello task (init --demo): a fresh board's first value — the loop works end to end without a human-created task."
)

// helloTaskSpec is the seeded task's spec. Status is pinned to the ready
// role (not the workflow's start role — that is backlog on both shipped
// workflows): the point of the seed is that the fresh agent's FIRST claim
// returns it, and claim draws only from ready.
func helloTaskSpec() model.TaskSpec {
	return model.TaskSpec{
		Title:       helloTaskTitle,
		Description: helloTaskDescription,
		Priority:    2,
		Status:      string(model.RoleReady),
	}
}

// ---- board ----------------------------------------------------------------

func (a *App) cmdBoard(args []string) int {
	if len(args) == 0 {
		return a.usageFail("board: need a subcommand (create|list|get|delete|export|stats|workflow|automerge|stale)")
	}
	sub, rest := args[0], args[1:]
	switch sub {
	case "help", "--help", "-h":
		return a.routerHelp()
	case "create":
		return a.cmdBoardCreate(rest)
	case "list":
		return a.cmdBoardList(rest)
	case "delete":
		return a.cmdBoardDelete(rest)
	case "get":
		return a.cmdBoardGet(rest)
	case "export":
		return a.cmdBoardExport(rest)
	case "stats":
		return a.cmdBoardStats(rest)
	case "workflow":
		return a.cmdBoardWorkflow(rest)
	case "automerge":
		return a.cmdBoardAutomerge(rest)
	case "stale":
		return a.cmdBoardStale(rest)
	case "github-repo":
		return a.cmdBoardGitHubRepo(rest)
	default:
		return a.usageFail("board: unknown board subcommand %q", sub)
	}
}

func (a *App) cmdBoardCreate(args []string) int {
	fs := flag.NewFlagSet("board create", flag.ContinueOnError)
	db := fs.String("db", defaultDB, "local DB file")
	name := fs.String("name", "", "board name (required)")
	key := fs.String("key", "", "board key (default: name)")
	prefix := fs.String("prefix", "LIA", "task key prefix")
	wfName := fs.String("workflow", "w1", "initial workflow: w1 | w2 | <file.json>")
	inputCap := fs.Int64("input-cap", 0, "free-text byte cap: 0 = inherit the engine default (64KB), positive = the board's own bound")
	retentionFlag := fs.String("retention", "", "event retention window (stored as seconds): 0 (absent) = inherit the server's --retention flag; a plain integer (3600 = 1h) or a Go duration / Nd / Nw = the board's own window")
	recurrence := fs.Bool("recurrence", false, "opt the board into the recurrence spawner: the serve tick spawns the due runs of declared recurring tasks; absent = today, byte-for-byte")
	agent := fs.String("agent", "", "identity")
	if err := parseInterleaved(fs, args); err != nil {
		return parseExit(err)
	}
	if *name == "" {
		a.failf(model.CodeBadRequest, "board create: --name is required")
		return 1
	}
	if err := a.open(*db); err != nil {
		return a.fail(err)
	}
	spec := model.BoardSpec{Name: *name, Key: *key, Prefix: *prefix, InputCap: *inputCap, Recurrence: *recurrence}
	// The per-board event retention window (M13, LIA-338): 0/absent =
	// inherit the server's --retention flag (byte-for-byte today);
	// positive = the board's own window. The value is stored as seconds
	// (the wire unit): a plain integer is seconds; a Go duration, Nd or
	// Nw is converted (the server flag's own forms).
	if *retentionFlag != "" {
		var retDur time.Duration
		if n, err := strconv.ParseInt(*retentionFlag, 10, 64); err == nil {
			retDur = time.Duration(n) * time.Second
		} else {
			var err error
			retDur, err = parseRetention(*retentionFlag)
			if err != nil {
				a.failf(model.CodeBadRequest, "board create: bad --retention: %v", err)
				return 1
			}
		}
		spec.Retention = int64(retDur / time.Second)
	}
	if spec.Key == "" {
		spec.Key = spec.Name
	}
	var wf model.Workflow
	var err error
	if strings.Contains(*wfName, ".") {
		wf, err = loadWorkflowFile(*wfName)
	} else {
		wf, err = workflowByName(*wfName)
	}
	if err != nil {
		return a.fail(err)
	}
	spec.Workflow = wf
	board, err := a.Svc.CreateBoard(ctx(), spec, resolveAgent(*agent))
	if err != nil {
		return a.fail(err)
	}
	return a.emit(board)
}

func (a *App) cmdBoardList(args []string) int {
	fs := flag.NewFlagSet("board list", flag.ContinueOnError)
	db := fs.String("db", defaultDB, "local DB file")
	if err := parseInterleaved(fs, args); err != nil {
		return parseExit(err)
	}
	if fs.NArg() != 0 {
		return a.usageFail("board list: takes no positional arguments (got: %s)", strings.Join(fs.Args(), " "))
	}
	if err := a.open(*db); err != nil {
		return a.fail(err)
	}
	boards, err := a.Svc.ListBoards(ctx())
	if err != nil {
		return a.fail(err)
	}
	if a.Table {
		return a.outTableBoards(boards)
	}
	return a.emit(boards)
}

// cmdBoardDelete — `board delete <key> [--force]` (plan M7 §4.6, D5):
// delete a board and its tasks. Refused with CONFLICT while any task is
// non-terminal; --force overrides. The event log is untouched. Local
// mode talks to the store directly; remote mode requires the shared
// token (the server refuses personal tokens).
func (a *App) cmdBoardDelete(args []string) int {
	fs := flag.NewFlagSet("board delete", flag.ContinueOnError)
	db := fs.String("db", defaultDB, "local DB file")
	force := fs.Bool("force", false, "delete even with non-terminal tasks")
	if err := parseInterleaved(fs, args); err != nil {
		return parseExit(err)
	}
	if fs.NArg() != 1 || fs.Arg(0) == "" {
		a.failf(model.CodeBadRequest, "usage: board delete <key> [--force]")
		return 1
	}
	key := fs.Arg(0)
	if a.EnvURL != "" {
		if err := a.remoteTokenClient().DeleteBoard(ctx(), key, *force); err != nil {
			return a.fail(err)
		}
		return 0
	}
	if err := a.openLocal(*db); err != nil {
		return a.fail(err)
	}
	defer a.local.Close()
	if err := store.DeleteBoard(ctx(), a.local, key, *force, "cli"); err != nil {
		return a.fail(err)
	}
	return 0
}

func (a *App) cmdBoardGet(args []string) int {
	fs := flag.NewFlagSet("board get", flag.ContinueOnError)
	db := fs.String("db", defaultDB, "local DB file")
	board := fs.String("board", "", "board key")
	if err := parseInterleaved(fs, args); err != nil {
		return parseExit(err)
	}
	if fs.NArg() != 0 {
		return a.usageFail("board get: takes no positional arguments (got: %s)", strings.Join(fs.Args(), " "))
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
	return a.emit(b)
}

func (a *App) cmdBoardExport(args []string) int {
	return a.cmdExport(args)
}

func (a *App) cmdBoardStats(args []string) int {
	fs := flag.NewFlagSet("board stats", flag.ContinueOnError)
	db := fs.String("db", defaultDB, "local DB file")
	board := fs.String("board", "", "board key (scopes every stats field to that board; absent = the global view across all boards)")
	all := fs.Bool("all", false, "the merged cross-board view: per-board attention arrays + the combined waiting_on, over the boards this identity can reach (skipped boards named)")
	if err := parseInterleaved(fs, args); err != nil {
		return parseExit(err)
	}
	if fs.NArg() != 0 {
		return a.usageFail("board stats: takes no positional arguments (got: %s)", strings.Join(fs.Args(), " "))
	}
	if err := a.open(*db); err != nil {
		return a.fail(err)
	}
	var stats *model.Stats
	var err error
	switch {
	case *board != "":
		// The board-scoped stats read: every field scoped to that board.
		// The flag value is used as-is (StatsBoard refuses an unknown
		// board with NOT_FOUND); an absent --board stays the global view, so
		// resolveBoard's sole-board default does not apply here.
		stats, err = a.Svc.StatsBoard(ctx(), *board)
	case *all:
		stats, err = a.Svc.StatsAll(ctx(), a.Agent)
	default:
		stats, err = a.Svc.Stats(ctx())
	}
	if err != nil {
		return a.fail(err)
	}
	return a.emit(stats)
}

func (a *App) cmdBoardWorkflow(args []string) int {
	if len(args) == 0 {
		return a.usageFail("board workflow: need get | set")
	}
	sub, rest := args[0], args[1:]
	switch sub {
	case "help", "--help", "-h":
		return a.routerHelp()
	case "get":
		return a.cmdBoardWorkflowGet(rest)
	case "set":
		return a.cmdBoardWorkflowSet(rest)
	default:
		return a.usageFail("board workflow: unknown subcommand %q%s", sub, suggestSub(sub, []string{"get", "set"}))
	}
}

func (a *App) cmdBoardWorkflowGet(args []string) int {
	fs := flag.NewFlagSet("board workflow get", flag.ContinueOnError)
	db := fs.String("db", defaultDB, "local DB file")
	board := fs.String("board", "", "board key")
	if err := parseInterleaved(fs, args); err != nil {
		return parseExit(err)
	}
	if fs.NArg() != 0 {
		return a.usageFail("board workflow get: takes no positional arguments (got: %s)", strings.Join(fs.Args(), " "))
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
	return a.emit(b.Workflow)
}

func (a *App) cmdBoardWorkflowSet(args []string) int {
	fs := flag.NewFlagSet("board workflow set", flag.ContinueOnError)
	db := fs.String("db", defaultDB, "local DB file")
	board := fs.String("board", "", "board key")
	wfName := fs.String("workflow", "", "new workflow: w1 | w2 | <file.json> (required)")
	agent := fs.String("agent", "", "identity")
	if err := parseInterleaved(fs, args); err != nil {
		return parseExit(err)
	}
	if fs.NArg() != 0 {
		return a.usageFail("board workflow set: takes no positional arguments (got: %s)", strings.Join(fs.Args(), " "))
	}
	if *wfName == "" {
		a.failf(model.CodeBadRequest, "board workflow set: --workflow is required")
		return 1
	}
	if err := a.open(*db); err != nil {
		return a.fail(err)
	}
	key, err := a.resolveBoard(*board)
	if err != nil {
		return a.fail(err)
	}
	var wf model.Workflow
	if strings.Contains(*wfName, ".") {
		wf, err = loadWorkflowFile(*wfName)
	} else {
		wf, err = workflowByName(*wfName)
	}
	if err != nil {
		return a.fail(err)
	}
	// The local CLI is the operator's surface (M12, LIA-142,
	// docs/engine-law.md §4): a human at the server host is the
	// operator class by construction. In remote mode the server resolves
	// the class from the token itself — the parameter rides along for
	// interface conformance.
	b, err := a.Svc.SetWorkflow(ctx(), key, wf, resolveAgent(*agent), model.CallerOperator)
	if err != nil {
		return a.fail(err)
	}
	return a.emit(b)
}

func (a *App) cmdBoardAutomerge(args []string) int {
	if len(args) == 0 {
		return a.usageFail("board automerge: need get | set")
	}
	sub, rest := args[0], args[1:]
	switch sub {
	case "help", "--help", "-h":
		return a.routerHelp()
	case "get":
		return a.cmdBoardAutomergeGet(rest)
	case "set":
		return a.cmdBoardAutomergeSet(rest)
	default:
		return a.usageFail("board automerge: unknown subcommand %q%s", sub, suggestSub(sub, []string{"get", "set"}))
	}
}
func (a *App) cmdBoardAutomergeGet(args []string) int {
	fs := flag.NewFlagSet("board automerge get", flag.ContinueOnError)
	db := fs.String("db", defaultDB, "local DB file")
	board := fs.String("board", "", "board key")
	if err := parseInterleaved(fs, args); err != nil {
		return parseExit(err)
	}
	if fs.NArg() != 0 {
		return a.usageFail("board automerge get: takes no positional arguments (got: %s)", strings.Join(fs.Args(), " "))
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
	return a.emit(b)
}
func (a *App) cmdBoardAutomergeSet(args []string) int {
	fs := flag.NewFlagSet("board automerge set", flag.ContinueOnError)
	db := fs.String("db", defaultDB, "local DB file")
	board := fs.String("board", "", "board key")
	maxFiles := fs.Int64("files", 0, "max changed files for the auto-merge diff-bound gate (0 = inherit the env/constant)")
	maxLines := fs.Int64("lines", 0, "max diff lines for the auto-merge diff-bound gate (0 = inherit the env/constant)")
	agent := fs.String("agent", "", "identity")
	if err := parseInterleaved(fs, args); err != nil {
		return parseExit(err)
	}
	if fs.NArg() != 0 {
		return a.usageFail("board automerge set: takes no positional arguments (got: %s)", strings.Join(fs.Args(), " "))
	}
	if err := a.open(*db); err != nil {
		return a.fail(err)
	}
	key, err := a.resolveBoard(*board)
	if err != nil {
		return a.fail(err)
	}
	// The local CLI is the operator's surface (M12, LIA-142,
	// docs/engine-law.md §4): a human at the server host is the
	// operator class by construction. In remote mode the server
	// resolves the class from the token itself — the parameter rides
	// along for interface conformance.
	b, err := a.Svc.SetAutoMergeBounds(ctx(), key, int(*maxFiles), int(*maxLines), resolveAgent(*agent), model.CallerOperator)
	if err != nil {
		return a.fail(err)
	}
	return a.emit(b)
}

// cmdBoardStale — the board's roster stale window (roster hygiene):
// get prints the board (stale_window rides the board shape); set writes
// it. The local CLI is the operator's surface (M12, LIA-142,
// docs/engine-law.md §4): a human at the server host is the
// operator class by construction. In remote mode the server resolves the
// class from the token itself.
func (a *App) cmdBoardStale(args []string) int {
	if len(args) == 0 {
		return a.usageFail("board stale: need get | set")
	}
	sub, rest := args[0], args[1:]
	switch sub {
	case "help", "--help", "-h":
		return a.routerHelp()
	case "get":
		return a.cmdBoardStaleGet(rest)
	case "set":
		return a.cmdBoardStaleSet(rest)
	default:
		return a.usageFail("board stale: unknown subcommand %q", sub)
	}
}

func (a *App) cmdBoardStaleGet(args []string) int {
	fs := flag.NewFlagSet("board stale get", flag.ContinueOnError)
	db := fs.String("db", defaultDB, "local DB file")
	board := fs.String("board", "", "board key")
	if err := parseInterleaved(fs, args); err != nil {
		return parseExit(err)
	}
	if fs.NArg() != 0 {
		return a.usageFail("board stale get: takes no positional arguments (got: %s)", strings.Join(fs.Args(), " "))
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
	return a.emit(b)
}

func (a *App) cmdBoardStaleSet(args []string) int {
	fs := flag.NewFlagSet("board stale set", flag.ContinueOnError)
	db := fs.String("db", defaultDB, "local DB file")
	board := fs.String("board", "", "board key")
	seconds := fs.Int64("seconds", 0, "roster stale window in seconds (0 = inherit the engine default, 30 days)")
	agent := fs.String("agent", "", "identity")
	if err := parseInterleaved(fs, args); err != nil {
		return parseExit(err)
	}
	if fs.NArg() != 0 {
		return a.usageFail("board stale set: takes no positional arguments (got: %s)", strings.Join(fs.Args(), " "))
	}
	if err := a.open(*db); err != nil {
		return a.fail(err)
	}
	key, err := a.resolveBoard(*board)
	if err != nil {
		return a.fail(err)
	}
	b, err := a.Svc.SetStaleWindow(ctx(), key, int(*seconds), resolveAgent(*agent), model.CallerOperator)
	if err != nil {
		return a.fail(err)
	}
	return a.emit(b)
}

// cmdBoardGitHubRepo — the board's GitHub repo binding (LIA-1034): get
// prints the board (github_repo rides the board shape); set writes it
// (owner/repo, "" clears the binding back to the deployment's
// configured repo). The local CLI is the operator's surface (M12,
// LIA-142): a human at the server host is the operator class by
// construction. In remote mode the server resolves the class from the
// token itself.
func (a *App) cmdBoardGitHubRepo(args []string) int {
	if len(args) == 0 {
		return a.usageFail("board github-repo: need get | set")
	}
	sub, rest := args[0], args[1:]
	switch sub {
	case "help", "--help", "-h":
		return a.routerHelp()
	case "get":
		return a.cmdBoardGitHubRepoGet(rest)
	case "set":
		return a.cmdBoardGitHubRepoSet(rest)
	default:
		return a.usageFail("board github-repo: unknown subcommand %q", sub)
	}
}

func (a *App) cmdBoardGitHubRepoGet(args []string) int {
	fs := flag.NewFlagSet("board github-repo get", flag.ContinueOnError)
	db := fs.String("db", defaultDB, "local DB file")
	board := fs.String("board", "", "board key")
	if err := parseInterleaved(fs, args); err != nil {
		return parseExit(err)
	}
	if fs.NArg() != 0 {
		return a.usageFail("board github-repo get: takes no positional arguments (got: %s)", strings.Join(fs.Args(), " "))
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
	return a.emit(b)
}

func (a *App) cmdBoardGitHubRepoSet(args []string) int {
	fs := flag.NewFlagSet("board github-repo set", flag.ContinueOnError)
	db := fs.String("db", defaultDB, "local DB file")
	board := fs.String("board", "", "board key")
	repo := fs.String("repo", "", "the board's GitHub repo (owner/repo; \"\" clears the binding back to LIAISELY_GITHUB_REPO)")
	agent := fs.String("agent", "", "identity")
	if err := parseInterleaved(fs, args); err != nil {
		return parseExit(err)
	}
	if fs.NArg() != 0 {
		return a.usageFail("board github-repo set: takes no positional arguments (got: %s)", strings.Join(fs.Args(), " "))
	}
	if err := a.open(*db); err != nil {
		return a.fail(err)
	}
	key, err := a.resolveBoard(*board)
	if err != nil {
		return a.fail(err)
	}
	b, err := a.Svc.SetGitHubRepo(ctx(), key, strings.TrimSpace(*repo), resolveAgent(*agent), model.CallerOperator)
	if err != nil {
		return a.fail(err)
	}
	return a.emit(b)
}

// outTableBoards renders the board list for humans.
func (a *App) outTableBoards(boards []model.Board) int {
	w := bufio.NewWriter(os.Stdout)
	defer w.Flush()
	fmt.Fprintln(w, "KEY\tNAME\tPREFIX\tSTATUSES")
	for _, b := range boards {
		fmt.Fprintf(w, "%s\t%s\t%s\t%d\n", b.Key, b.Name, b.KeyPrefix, len(b.Workflow.Statuses))
	}
	return 0
}
