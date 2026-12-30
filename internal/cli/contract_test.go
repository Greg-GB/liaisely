// SPDX-License-Identifier: AGPL-3.0-only

// contract_test.go — tests I8 + I9 (plan §25.2):
//
//   - I8: the CLI contract — the exit-code ladder (0 ok · 1 error class ·
//     2 not found · 3 version conflict · 4 other 409-class), the JSON-on-
//     stdout / envelope-on-stderr convention, and BYTE PARITY with the REST
//     face: for identical values the CLI emits exactly the bytes the server
//     writes (both faces share one encoder convention).
//
//   - I9: the two-process claim race — two CLI processes claim the same
//     board concurrently; exactly one wins, the loser gets a legitimate
//     task:null, both exit 0 (WAL + busy_timeout serialize the writers).
//
// Both tests run the REAL binary (the contract is the process surface:
// argv in, exit code + stdout/stdout bytes out).
package cli_test

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Greg-GB/liaisely/internal/api"
	"github.com/Greg-GB/liaisely/internal/model"
)

// ---- the binary under test ------------------------------------------------

var binPath string

// TestMain builds liaisely once for the whole package. The build honours
// buildTags (the buildtag marker files): it mirrors the test binary's
// own build tags, so a tagged suite tests a tagged binary and an
// untagged suite tests an untagged one (the dispatch verb's tag split).
func TestMain(m *testing.M) {
	tmp, err := os.MkdirTemp("", "liaisely-cli-*")
	if err != nil {
		fmt.Fprintln(os.Stderr, "tempdir:", err)
		os.Exit(1)
	}
	buildArgs := []string{"build"}
	if buildTags != "" {
		buildArgs = append(buildArgs, "-tags", buildTags)
	}
	buildArgs = append(buildArgs, "-o", filepath.Join(tmp, "liaisely"), "./cmd/liaisely")
	cmd := exec.Command("go", buildArgs...)
	cmd.Dir = filepath.Join("..", "..")
	if out, err := cmd.CombinedOutput(); err != nil {
		fmt.Fprintf(os.Stderr, "build: %v\n%s\n", err, out)
		os.RemoveAll(tmp)
		os.Exit(1)
	}
	binPath = filepath.Join(tmp, "liaisely")
	code := m.Run()
	os.RemoveAll(tmp)
	os.Exit(code)
}

// ---- run helpers -----------------------------------------------------------

// env builds the subprocess environment: the host environment with the
// LIAISELY_* and LLM_* controls stripped (a stray LIAISELY_URL would
// silently switch commands to remote mode; a stray LLM_BASE_URL would
// silently enable the digest's prose layer against the host's LLM; a
// stray LIAISELY_CONFIG would point the CLI at a user config file), then
// the per-test overrides. The config FILE surface is the second
// configuration plane (config.json under $LIAISELY_CONFIG or the XDG
// default, whose 'url' backfills LIAISELY_URL): env() covers only the
// variable plane, so tests go through testEnv, which pins
// XDG_CONFIG_HOME per test.
func env(over map[string]string) []string {
	var out []string
	for _, kv := range os.Environ() {
		if strings.HasPrefix(kv, "LIAISELY_") || strings.HasPrefix(kv, "LLM_") {
			continue
		}
		out = append(out, kv)
	}
	keys := make([]string, 0, len(over))
	for k := range over {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		out = append(out, k+"="+over[k])
	}
	return out
}

// testEnv is env() with the config-file surface pinned:
// XDG_CONFIG_HOME points at a fresh per-test directory, so the user's
// config.json (the second configuration surface — $LIAISELY_CONFIG or
// the XDG default, whose 'url' backfills LIAISELY_URL) is never read by
// a subprocess. An explicit XDG_CONFIG_HOME from the caller still wins.
func testEnv(t *testing.T, over map[string]string) []string {
	t.Helper()
	ovr := make(map[string]string, len(over)+1)
	for k, v := range over {
		ovr[k] = v
	}
	if _, ok := ovr["XDG_CONFIG_HOME"]; !ok {
		ovr["XDG_CONFIG_HOME"] = t.TempDir()
	}
	return env(ovr)
}

// run executes one CLI invocation synchronously and returns the exit code
// and both streams.
func run(t *testing.T, over map[string]string, args ...string) (int, []byte, []byte) {
	t.Helper()
	cmd := exec.Command(binPath, args...)
	cmd.Env = testEnv(t, over)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	err := cmd.Run()
	code := 0
	if err != nil {
		if ee, ok := err.(*exec.ExitError); ok {
			code = ee.ExitCode()
		} else {
			t.Fatalf("run %v: %v", args, err)
		}
	}
	return code, stdout.Bytes(), stderr.Bytes()
}

// runOK asserts exit 0 and decodes the stdout JSON into out.
func runOK(t *testing.T, over map[string]string, out any, args ...string) {
	t.Helper()
	code, stdout, stderr := run(t, over, args...)
	if code != 0 {
		t.Fatalf("%v: exit %d, want 0\nstdout: %s\nstderr: %s", args, code, stdout, stderr)
	}
	if out != nil {
		if err := json.Unmarshal(stdout, out); err != nil {
			t.Fatalf("%v: stdout is not JSON: %v\n%s", args, err, stdout)
		}
	}
}

// stderrEnvelope returns the first stderr line that decodes as the
// canonical error envelope. Non-fatal diagnostics may precede it (the
// `liaisely: warning:` lines — the config-file warning, and the
// client-drift check, M11: drift warns, does not fail).
func stderrEnvelope(stderr []byte) (model.ErrorEnvelope, bool) {
	var env model.ErrorEnvelope
	for _, line := range strings.Split(string(stderr), "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		var cand model.ErrorEnvelope
		if err := json.Unmarshal([]byte(line), &cand); err != nil || cand.Error.Code == "" {
			continue
		}
		return cand, true
	}
	return env, false
}

// wantCode asserts the error convention: the wanted exit code, and the
// canonical envelope on stderr carrying the wanted code.
func wantCode(t *testing.T, over map[string]string, wantExit int, wantCode string, args ...string) {
	t.Helper()
	code, stdout, stderr := run(t, over, args...)
	if code != wantExit {
		t.Fatalf("%v: exit %d, want %d\nstdout: %s\nstderr: %s", args, code, wantExit, stdout, stderr)
	}
	env, found := stderrEnvelope(stderr)
	if !found {
		t.Fatalf("%v: stderr carries no error envelope: %s", args, stderr)
	}
	if env.Error.Code != wantCode {
		t.Fatalf("%v: code %q, want %q\nstderr: %s", args, env.Error.Code, wantCode, stderr)
	}
	if env.Error.Message == "" {
		t.Fatalf("%v: empty message\nstderr: %s", args, stderr)
	}
}

// wantEnvelope is wantCode plus the decoded envelope: for pinning the
// canonical MESSAGE, not just the code (the cross-face same-error law,
// M12).
func wantEnvelope(t *testing.T, over map[string]string, wantExit int, wantCode string, args ...string) model.ErrorEnvelope {
	t.Helper()
	code, stdout, stderr := run(t, over, args...)
	if code != wantExit {
		t.Fatalf("%v: exit %d, want %d\nstdout: %s\nstderr: %s", args, code, wantExit, stdout, stderr)
	}
	env, found := stderrEnvelope(stderr)
	if !found {
		t.Fatalf("%v: stderr carries no error envelope: %s", args, stderr)
	}
	if env.Error.Code != wantCode {
		t.Fatalf("%v: code %q, want %q\nstderr: %s", args, env.Error.Code, wantCode, stderr)
	}
	if env.Error.Message == "" {
		t.Fatalf("%v: empty message\nstderr: %s", args, stderr)
	}
	return env
}

// logEvents decodes the CLI's NDJSON event log (events after `since`)
// into model.Events.
func logEvents(t *testing.T, db string, since int64) []model.Event {
	t.Helper()
	code, out, errOut := run(t, nil, "log", "--db", db, "--since", fmt.Sprint(since), "--limit", "200")
	if code != 0 {
		t.Fatalf("log: exit %d: %s", code, errOut)
	}
	var evs []model.Event
	dec := json.NewDecoder(bytes.NewReader(out))
	for {
		var ev model.Event
		if err := dec.Decode(&ev); err != nil {
			if err == io.EOF {
				break
			}
			t.Fatalf("log: stdout is not NDJSON: %v\n%s", err, out)
		}
		// The log ends with a meta line ({"meta":"last_seq","seq":N});
		// it carries no kind (real events always do).
		if ev.Kind == "" {
			break
		}
		evs = append(evs, ev)
	}
	return evs
}

// lastSeq returns the board's current log seq (the cursor for logEvents).
func lastSeq(t *testing.T, db string) int64 {
	t.Helper()
	evs := logEvents(t, db, 0)
	var seq int64
	for _, ev := range evs {
		if ev.Seq > seq {
			seq = ev.Seq
		}
	}
	return seq
}

// ---------------------------------------------------------------------------
// The hermeticity pin: the config FILE is the second
// configuration surface; a user file carrying 'url' must not reach the
// subprocess.
// ---------------------------------------------------------------------------

// TestHermeticConfigFile pins the hermeticity fix: during the test run, a
// config file carrying 'url' sits at the DEFAULT path (the parent
// XDG_CONFIG_HOME points at a temp user home containing it — the exact
// condition of an agent host with the documented user config), and the
// local-mode command still passes. Without testEnv's per-test pin, the
// subprocess would backfill LIAISELY_URL from that file and refuse with
// 'init is a local-mode command; clear LIAISELY_URL'.
func TestHermeticConfigFile(t *testing.T) {
	userHome := t.TempDir()
	cfgDir := filepath.Join(userHome, "liaisely")
	if err := os.MkdirAll(cfgDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(cfgDir, "config.json"), []byte(`{"url":"http://127.0.0.1:1"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	// The host condition the fix must survive: a user config with
	// 'url' at the XDG default path.
	t.Setenv("XDG_CONFIG_HOME", userHome)
	code, out, errOut := run(t, nil, "init", "--db", filepath.Join(t.TempDir(), "probe.db"), "--board", "probe")
	if code != 0 {
		t.Fatalf("local-mode init red under a user config file (the config-file leak): code=%d out=%q err=%q", code, out, errOut)
	}
}

// ---------------------------------------------------------------------------
// I8 — the CLI contract: exit-code ladder + envelope + REST byte parity.
// ---------------------------------------------------------------------------

func TestCLIContract(t *testing.T) {
	tmp := t.TempDir()
	db := filepath.Join(tmp, "contract.db")
	const agent = "it-cli"

	// --- exit 0: the happy path ---------------------------------------------
	runOK(t, nil, nil, "version")
	runOK(t, nil, nil, "init", "--db", db) // board "default", prefix LIA, w1

	var t1 model.Task
	runOK(t, nil, &t1, "task", "add", "--db", db, "--agent", agent, "--title", "Hello")
	if t1.Key != "LIA-1" || t1.Status != "backlog" || t1.CreatedBy != agent {
		t.Fatalf("task add: %+v", t1)
	}
	runOK(t, nil, &t1, "task", "move", "--db", db, "--agent", agent, "LIA-1", "--to", "ready")
	if t1.Status != "ready" {
		t.Fatalf("task move: %+v", t1)
	}

	var cr model.ClaimResult
	runOK(t, nil, &cr, "task", "claim", "--db", db, "--agent", agent, "LIA-1")
	if cr.Task == nil || cr.Held || cr.Task.Status != "in_progress" {
		t.Fatalf("task claim: %+v", cr)
	}
	if cr.Task.ClaimExpiresAt == nil {
		t.Fatal("claim must set the TTL")
	}

	// Patch contract: fields via the CLI — the patch verb was unpinned
	// until now (M9 hand-rolled REST for exactly this). The label list is
	// replaced wholesale; the engine validates the priority range.
	var t2 model.Task
	runOK(t, nil, &t2, "task", "patch", "--db", db, "--agent", agent, "LIA-1",
		"--version", strconv.Itoa(cr.Task.Version), "--priority", "3",
		"--label", "cli", "--label", "contract")
	if t2.Priority != 3 || len(t2.Labels) != 2 || t2.Labels[0] != "cli" || t2.Labels[1] != "contract" {
		t.Fatalf("task patch: %+v", t2)
	}

	// Observation surface.
	var page model.Page[model.Task]
	runOK(t, nil, &page, "task", "list", "--db", db)
	if len(page.Items) != 1 {
		t.Fatalf("task list: %+v", page.Items)
	}
	// Comment thread: post one, read it back newest first — the native
	// read the M9 scratch-.py sessions hand-rolled over REST.
	var cm model.Comment
	runOK(t, nil, &cm, "task", "comment", "--db", db, "--agent", agent, "LIA-1", "--body", "first")
	var cpage model.Page[model.Comment]
	runOK(t, nil, &cpage, "task", "comments", "--db", db, "LIA-1")
	if len(cpage.Items) != 1 || cpage.Items[0].Body != "first" || cpage.Items[0].Author != agent {
		t.Fatalf("task comments: %+v", cpage.Items)
	}
	// who: the CLI face emits the roster plus the server's build identity
	// — the same {server, items} envelope as the REST face, and
	// the stamp is the same value the health command reports.
	var health model.Health
	runOK(t, nil, &health, "health", "--db", db)
	var who model.WhoPage
	runOK(t, nil, &who, "who", "--db", db)
	if who.Server != health.Version {
		t.Fatalf("who: server %q != health version %q", who.Server, health.Version)
	}
	alive := false
	for _, a := range who.Items {
		if a.Name == agent {
			alive = a.Alive
		}
	}
	if !alive {
		t.Fatalf("who: %q must be alive: %+v", agent, who)
	}
	runOK(t, nil, nil, "log", "--db", db)
	runOK(t, nil, nil, "export", "--db", db)
	runOK(t, nil, nil, "board", "list", "--db", db)
	runOK(t, nil, nil, "board", "stats", "--db", db)

	// next: no ready task left (the only one is claimed) → the CLI face
	// emits null + exit 0 (the REST face reports 404; a peek finding
	// nothing is not an error for a loop that will event_wait anyway).
	{
		code, out, errOut := run(t, nil, "next", "--db", db)
		if code != 0 || string(out) != "null\n" {
			t.Fatalf("next on empty pool: exit %d out=%q err=%q, want 0 / null", code, out, errOut)
		}
	}

	// --- exit 1: usage / bad request / transport -----------------------------
	// Unknown command: the usage contract (M12) — exit 1, the
	// usage index on stderr, and NO JSON envelope (the envelope is for
	// engine errors; a command mistake is a shell-level error).
	{
		code, _, errOut := run(t, nil, "frobnicate")
		if code != 1 {
			t.Fatalf("frobnicate: exit %d, want 1\nstderr: %s", code, errOut)
		}
		if !strings.Contains(string(errOut), `unknown command "frobnicate"`) ||
			!strings.Contains(string(errOut), "COMMANDS") {
			t.Fatalf("frobnicate: stderr must carry the usage index: %s", errOut)
		}
		var envelope struct {
			Error any `json:"error"`
		}
		if err := json.Unmarshal(errOut, &envelope); err == nil {
			t.Fatalf("frobnicate: stderr must be usage text, not a JSON envelope: %s", errOut)
		}
	}
	wantCode(t, nil, 1, model.CodeBadRequest, "task", "add", "--db", db)                                                // missing --title
	wantCode(t, nil, 1, model.CodeBadRequest, "task", "move", "--db", db, "--agent", agent, "LIA-1", "--to", "nowhere") // unknown status
	// Remote mode pointed at a closed port: transport error → 1.
	wantCode(t, map[string]string{"LIAISELY_URL": "http://127.0.0.1:9"},
		1, model.CodeInternal, "board", "list")

	// --- exit 2: not found -----------------------------------------------------
	wantCode(t, nil, 2, model.CodeNotFound, "task", "get", "--db", db, "NOPE-1")

	// --- exit 3: version conflict ----------------------------------------------
	runOK(t, nil, nil, "task", "add", "--db", db, "--agent", agent, "--title", "B")
	wantCode(t, nil, 3, model.CodeVersionConflict,
		"task", "move", "--db", db, "--agent", agent, "LIA-2", "--to", "ready", "--version", "999")

	// --- exit 4: the 409 conflict class -----------------------------------------
	// NOT_READY: claim a task still in the start role (fresh agent: the
	// keyed law answers for the NAMED row — a fresh agent's claim of C
	// reaches the ready-role check).
	runOK(t, nil, nil, "task", "add", "--db", db, "--agent", agent, "--title", "C")
	wantCode(t, nil, 4, model.CodeNotReady,
		"task", "claim", "--db", db, "--agent", "fresh-racer", "LIA-3")
	// FORBIDDEN_TRANSITION: back to the start role is not a legal move.
	// (task get emits the context pack — TaskState — on the CLI face; the
	// bare Task lives under "task".)
	var t1s model.TaskState
	runOK(t, nil, &t1s, "task", "get", "--db", db, "LIA-1")
	if t1s.Task == nil {
		t.Fatalf("task get: no task in the context pack")
	}
	wantCode(t, nil, 4, model.CodeForbiddenTransition,
		"task", "move", "--db", db, "--agent", agent, "LIA-1", "--to", "backlog",
		"--version", fmt.Sprint(t1s.Task.Version))

	// --- release (M10): the held row returns to the pool -----------------
	// A FRESH identity (it-releaser) drives the flow: the loop agent
	// (it-cli) holds LIA-1, and a keyed claim under cap pressure refuses
	// (the keyed law — no substitution), so the release flow runs on the
	// fresh identity. Claim the row, release it (the assignee's voluntary
	// release), and pin the event payload. A row that is not held (the same row
	// again, now in the pool) is refused with FORBIDDEN_TRANSITION (exit 4).
	var t4 model.Task
	runOK(t, nil, &t4, "task", "add", "--db", db, "--agent", agent, "--title", "release-me")
	runOK(t, nil, nil, "task", "move", "--db", db, "--agent", agent, t4.Key, "--to", "ready")
	var t4c model.ClaimResult
	runOK(t, nil, &t4c, "task", "claim", "--db", db, "--agent", "it-releaser", t4.Key)
	if t4c.Task == nil || t4c.Held || t4c.Task.Status != "in_progress" {
		t.Fatalf("task claim %s: %+v", t4.Key, t4c)
	}
	sinceR := lastSeq(t, db)
	var t4r model.Task
	runOK(t, nil, &t4r, "task", "release", "--db", db, "--agent", "it-releaser", t4.Key,
		"--note", "back to the pool")
	if t4r.Status != "ready" || t4r.Assignee != "" || t4r.ClaimExpiresAt != nil {
		t.Fatalf("task release: %+v", t4r)
	}
	// The events: the task-moved (release flag + note) and — the released
	// row is unassigned, so the unassigned ready entry fires the fallback
	// rung (Ch 2) — a fallback-fired record. The CLI world holds no
	// long-poll, so the pick has no channel: the delivery outcome is a
	// not-reached (Ch 1+3, LIA-755 — the reachability law, never a silent
	// drop).
	{
		evs := logEvents(t, db, sinceR)
		if len(evs) != 3 || evs[0].Kind != model.EventTaskMoved || evs[0].Task == nil || *evs[0].Task != t4.Key ||
			evs[1].Kind != model.EventFallbackFired || evs[2].Kind != model.EventNotReached {
			t.Fatalf("release events: %+v", evs)
		}
		d, _ := evs[0].Data.(map[string]any)
		if d["from"] != "in_progress" || d["to"] != "ready" || d["release"] != true || d["note"] != "back to the pool" {
			t.Fatalf("release event data: %+v", d)
		}
	}
	// A row that is not held (ready = already in the pool) is not
	// releasable: exit 4, FORBIDDEN_TRANSITION.
	wantCode(t, nil, 4, model.CodeForbiddenTransition,
		"task", "release", "--db", db, "--agent", "it-releaser", t4.Key)
	// Usage: the key is required → exit 1.
	wantCode(t, nil, 1, model.CodeBadRequest, "task", "release", "--db", db)

	// --- handover: the process surface --------------------------------------
	// `agent set` registers the successor on the roster (handover law: the
	// successor must be a named agent). The initiator must not be the
	// assignee (it-cli holds LIA-1): it-init starts it, it-hand takes it.
	runOK(t, nil, nil, "agent", "set", "--db", db, "it-hand")
	var t1h model.Task
	runOK(t, nil, &t1h, "handover", "--db", db, "--agent", "it-init", "LIA-1",
		"--to", "it-hand", "--note", "takeover: WIP on the task", "--branch", "handover/LIA-1/it-cli")
	if t1h.Assignee != "it-hand" || t1h.Status != "in_progress" || t1h.ClaimExpiresAt == nil {
		t.Fatalf("handover: %+v", t1h)
	}
	// Self-handover (initiator == assignee) → FORBIDDEN (exit 1).
	// (the empty note never reaches the engine: the CLI requires --note
	// at the usage boundary, as the note-gated commands do).
	wantCode(t, nil, 1, model.CodeForbidden,
		"handover", "--db", db, "--agent", "it-hand", "LIA-1",
		"--to", "it-init", "--note", "self")
	// Unknown successor → NOT_FOUND (exit 2).
	wantCode(t, nil, 2, model.CodeNotFound,
		"handover", "--db", db, "--agent", "it-init", "LIA-1",
		"--to", "no-such-agent", "--note", "note")
	// A non-active task (LIA-2, still in the start role) →
	// FORBIDDEN_TRANSITION (exit 4).
	wantCode(t, nil, 4, model.CodeForbiddenTransition,
		"handover", "--db", db, "--agent", "it-init", "LIA-2",
		"--to", "it-hand", "--note", "note")

	// --- handover to the blocked role (M9 D1): the M8 incident
	// replayed — the down agent's blocked task is taken over through the
	// same op. it-hand holds LIA-1; it blocks (the row keeps its
	// assignee and its stored status), then goes down: the other agent
	// takes it over.
	runOK(t, nil, nil, "task", "block", "--db", db, "--agent", "it-hand", "LIA-1",
		"--reason", "waiting on a host-side action (the agent is down)")
	var blk model.TaskState
	runOK(t, nil, &blk, "task", "get", "--db", db, "LIA-1")
	if blk.Task == nil || blk.Task.Status != "blocked" || blk.Task.Assignee != "it-hand" {
		t.Fatalf("blocked row: %+v", blk)
	}
	since := lastSeq(t, db)
	var t1b model.Task
	runOK(t, nil, &t1b, "handover", "--db", db, "--agent", "it-init", "LIA-1",
		"--to", "it-init", "--note", "takeover: it-hand is down (M8 incident replay)")
	if t1b.Assignee != "it-init" || t1b.Status != "blocked" || t1b.ClaimExpiresAt == nil {
		t.Fatalf("blocked handover: %+v", t1b)
	}
	// Exactly ONE new task-handover event: the successor holds the row
	// with a fresh TTL, status unchanged (still blocked).
	evs := logEvents(t, db, since)
	if len(evs) != 1 || evs[0].Kind != model.EventTaskHandover ||
		evs[0].Task == nil || *evs[0].Task != "LIA-1" {
		t.Fatalf("events after blocked handover = %+v, want exactly one task-handover on LIA-1", evs)
	}
	if d, _ := evs[0].Data.(map[string]any); d["from"] != "it-hand" || d["to"] != "it-init" {
		t.Fatalf("event data: %+v", d)
	}
	// A "board" successor is refused: the board actor is not a named
	// agent on the roster (initiator here is not the assignee, so the
	// check reaches the successor lookup).
	wantCode(t, nil, 2, model.CodeNotFound,
		"handover", "--db", db, "--agent", "it-hand", "LIA-1",
		"--to", "board", "--note", "note")
	// The uniform self-handover refusal holds on blocked rows too.
	wantCode(t, nil, 1, model.CodeForbidden,
		"handover", "--db", db, "--agent", "it-init", "LIA-1",
		"--to", "it-hand", "--note", "self-while-blocked")
	// The takeover is real: the successor drives the row — unblock
	// returns it to the stored status with the claim re-armed for them.
	var t1u model.Task
	runOK(t, nil, &t1u, "task", "unblock", "--db", db, "--agent", "it-init", "LIA-1")
	if t1u.Status != "in_progress" || t1u.Assignee != "it-init" || t1u.ClaimExpiresAt == nil {
		t.Fatalf("unblock after takeover: %+v", t1u)
	}

	// --- byte parity with the REST face ------------------------------------------
	// Both faces render the same value type with the same encoder
	// (json.Encoder + SetEscapeHTML(false)): task list emits Page[Task]
	// everywhere, so for identical values the bytes must be identical.
	// Serve the SAME database file from an in-process REST server (all CLI
	// processes above have exited) and compare the raw bodies.
	var cliOut []byte
	{
		code, out, errOut := run(t, nil, "task", "list", "--db", db, "--limit", "50")
		if code != 0 {
			t.Fatalf("cli task list: exit %d: %s", code, errOut)
		}
		cliOut = out
	}
	srv, err := api.New(api.Config{
		Database: db,
		Listen:   "127.0.0.1:0", // served by httptest; never dialed
		Token:    "it-token",
		Version:  "it",
	}, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatalf("api.New: %v", err)
	}
	defer srv.Close()
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	req, err := http.NewRequest("GET", ts.URL+"/api/v1/boards/default/tasks?limit=50", nil)
	if err != nil {
		t.Fatalf("build REST list: %v", err)
	}
	req.Header.Set("Authorization", "Bearer it-token")
	req.Header.Set("X-Agent", agent)
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("REST list: %v", err)
	}
	restOut, err := io.ReadAll(res.Body)
	res.Body.Close()
	if err != nil || res.StatusCode != http.StatusOK {
		t.Fatalf("REST list: %v %d", err, res.StatusCode)
	}
	if !bytes.Equal(cliOut, restOut) {
		t.Fatalf("face byte parity broken:\ncli:  %s\nrest: %s", cliOut, restOut)
	}

	// Remote mode: the handover command through the REST face (the
	// LIAISELY_URL override; the initiator identity is X-Agent). it-cli —
	// no longer the assignee after the local handover above — hands LIA-1 back to
	// itself (it-hand holds it; the successor need not be the initiator).
	var t1r model.Task
	runOK(t, map[string]string{"LIAISELY_URL": ts.URL, "LIAISELY_TOKEN": "it-token"},
		&t1r, "handover", "--agent", agent, "LIA-1",
		"--to", agent, "--note", "back to the initiator")
	if t1r.Assignee != agent || t1r.Status != "in_progress" || t1r.ClaimExpiresAt == nil {
		t.Fatalf("remote handover: %+v", t1r)
	}

	// Remote move verbs with no explicit version: the engine's
	// move law makes the version optional, but the REST contract requires
	// one on the wire — the remote client must read the current version
	// itself (one GET) instead of refusing. Regression: `task block` and
	// version-less `task move` always 400'd in remote mode.
	remoteEnv := map[string]string{"LIAISELY_URL": ts.URL, "LIAISELY_TOKEN": "it-token"}
	var t2m model.Task
	runOK(t, remoteEnv, &t2m, "task", "move", "--agent", agent, "LIA-2", "--to", "ready")
	if t2m.Status != "ready" {
		t.Fatalf("remote version-less move: %+v", t2m)
	}
	var t2b model.Task
	runOK(t, remoteEnv, &t2b, "task", "block", "--agent", agent, "LIA-2",
		"--reason", "waiting on a host-side action (remote auto-version)")
	if t2b.Status != "blocked" {
		t.Fatalf("remote block: %+v", t2b)
	}
	// The unblock returns the row to the stored status (ready).
	var t2u model.Task
	runOK(t, remoteEnv, &t2u, "task", "unblock", "--agent", agent, "LIA-2")
	if t2u.Status != "ready" {
		t.Fatalf("remote unblock: %+v", t2u)
	}

	// Remote release through the REST face (M10): LIA-2 sits back
	// in ready after the unblock above. A FRESH identity claims and
	// releases it — the loop agent (it-cli) holds LIA-1 from the remote
	// handover, and a keyed claim under cap pressure refuses (the keyed
	// law — no substitution), so the release flow runs on the fresh identity.
	var t2c model.ClaimResult
	runOK(t, remoteEnv, &t2c, "task", "claim", "--agent", "it-releaser", "LIA-2")
	if t2c.Task == nil || t2c.Held || t2c.Task.Status != "in_progress" || t2c.Task.Assignee != "it-releaser" {
		t.Fatalf("remote claim LIA-2: %+v", t2c)
	}
	var t2rel model.Task
	runOK(t, remoteEnv, &t2rel, "task", "release", "--agent", "it-releaser", "LIA-2",
		"--note", "remote release")
	if t2rel.Status != "ready" || t2rel.Assignee != "" || t2rel.ClaimExpiresAt != nil {
		t.Fatalf("remote release: %+v", t2rel)
	}
	// A row that is not held (ready = already in the pool) is not
	// releasable, whoever calls it: FORBIDDEN_TRANSITION (exit 4).
	wantCode(t, remoteEnv, 4, model.CodeForbiddenTransition,
		"task", "release", "--agent", agent, "LIA-2")
}

// ---------------------------------------------------------------------------
// I9 — the two-process claim race: exactly one winner, both exit 0.
// ---------------------------------------------------------------------------

func TestClaimRace(t *testing.T) {
	tmp := t.TempDir()
	db := filepath.Join(tmp, "race.db")
	runOK(t, nil, nil, "init", "--db", db)
	var t1 model.Task
	runOK(t, nil, &t1, "task", "add", "--db", db, "--agent", "seed", "--title", "The one and only")
	runOK(t, nil, &t1, "task", "move", "--db", db, "--agent", "seed", "LIA-1", "--to", "ready")

	// Two processes claim the same board concurrently. WAL + busy_timeout(5s)
	// serialize the writers: the loser blocks on the write lock, then sees an
	// empty ready pool and gets a legitimate task:null.
	cmds := make([]*exec.Cmd, 2)
	agents := []string{"racerA", "racerB"}
	for i, ag := range agents {
		cmds[i] = exec.Command(binPath, "claim", "--db", db, "--agent", ag)
		cmds[i].Env = testEnv(t, nil)
	}
	var out [2][]byte
	var code [2]int
	var wg sync.WaitGroup
	for i := range cmds {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			var buf bytes.Buffer
			cmds[i].Stdout = &buf
			cmds[i].Stderr = io.Discard
			if err := cmds[i].Run(); err != nil {
				if ee, ok := err.(*exec.ExitError); ok {
					code[i] = ee.ExitCode()
				} else {
					// t.Fatalf from the worker: cross via the channel.
					errCh := make(chan error, 1)
					errCh <- err
					t.Errorf("claim %s: %v", agents[i], err)
					return
				}
			}
			out[i] = buf.Bytes()
		}(i)
	}
	wg.Wait()

	// Both processes must exit 0: the loser's task:null is a SUCCESS
	// (nothing ready), not an error.
	for i, ag := range agents {
		if code[i] != 0 {
			t.Fatalf("claim %s: exit %d, want 0\nout: %s", ag, code[i], out[i])
		}
	}

	// Exactly one winner.
	winners := 0
	for i, ag := range agents {
		var cr model.ClaimResult
		if err := json.Unmarshal(out[i], &cr); err != nil {
			t.Fatalf("claim %s: stdout is not a ClaimResult: %v\n%s", ag, err, out[i])
		}
		if cr.Task != nil {
			winners++
			if cr.Task.Key != "LIA-1" || cr.Held || cr.Task.Assignee != ag {
				t.Fatalf("winner %s: %+v", ag, cr)
			}
		} else {
			if cr.Held {
				t.Fatalf("loser %s: held=true without a task: %s", ag, out[i])
			}
		}
	}
	if winners != 1 {
		t.Fatalf("exactly one winner expected, got %d:\nA: %s\nB: %s", winners, out[0], out[1])
	}
}

// TestAgentCapabilityCLI (plan M7 §5, D0): the `agent set|show` surface in
// local mode — the set is normalized before it reaches the store (trim,
// lowercase, dedup), the row is pre-registered (not alive), and show
// round-trips it. Unknown agent → exit 2 NOT_FOUND; bad set → exit 1.
func TestAgentCapabilityCLI(t *testing.T) {
	tmp := t.TempDir()
	db := filepath.Join(tmp, "agent.db")
	runOK(t, nil, nil, "init", "--db", db)

	var ag model.Agent
	runOK(t, nil, &ag, "agent", "set", "--db", db, "caps-cli", "--cap", " Go ,go,REVIEW")
	if len(ag.Capabilities) != 2 || ag.Capabilities[0] != "go" || ag.Capabilities[1] != "review" {
		t.Fatalf("agent set: caps = %v, want [go review] (normalized)", ag.Capabilities)
	}
	if ag.Alive {
		t.Fatalf("pre-registered agent must not be alive: %+v", ag)
	}

	var shown model.Agent
	runOK(t, nil, &shown, "agent", "show", "--db", db, "caps-cli")
	if len(shown.Capabilities) != 2 || shown.Capabilities[0] != "go" || shown.Capabilities[1] != "review" {
		t.Fatalf("agent show: caps = %v, want [go review]", shown.Capabilities)
	}

	// Unknown agent: exit 2 NOT_FOUND.
	wantCode(t, nil, 2, model.CodeNotFound, "agent", "show", "--db", db, "no-such-agent")
	// Malformed set (a whitespace-only token): exit 1 BAD_REQUEST. (The
	// CLI is lenient about a trailing comma — parseCaps drops bare
	// empties; a space survives to the normalizer and fails there.)
	wantCode(t, nil, 1, model.CodeBadRequest, "agent", "set", "--db", db, "caps-cli", "--cap", "go, ")
}

// I8 — unblock --note (usability audit item 7): the unblock transition
// event carries the optional note (why the row re-armed — the exit side of
// the block-with-reason convention); without --note the event is exactly
// as before (no note field).
func TestCLIContractUnblockNote(t *testing.T) {
	tmp := t.TempDir()
	db := filepath.Join(tmp, "unblocknote.db")
	const agent = "it-ub"

	runOK(t, nil, nil, "init", "--db", db)
	var t1 model.Task
	runOK(t, nil, &t1, "task", "add", "--db", db, "--agent", agent, "--title", "Blockable")
	runOK(t, nil, nil, "task", "move", "--db", db, "--agent", agent, t1.Key, "--to", "ready")

	// With a note: the unblock event (task-moved, unblock=true) carries it.
	before := lastSeq(t, db)
	runOK(t, nil, nil, "task", "block", "--db", db, "--agent", agent, t1.Key, "--reason", "waiting on the owner")
	var out model.Task
	runOK(t, nil, &out, "task", "unblock", "--db", db, "--agent", agent, t1.Key, "--note", "owner answered")
	if out.Status != "ready" {
		t.Fatalf("unblocked to: %+v", out)
	}
	evs := logEvents(t, db, before+1) // the block + unblock events
	var un model.Event
	for _, ev := range evs {
		if data, _ := ev.Data.(map[string]any); data != nil && data["unblock"] == true {
			un = ev
		}
	}
	if un.Kind == "" {
		t.Fatalf("no unblock event in %v", evs)
	}
	data, _ := un.Data.(map[string]any)
	if data["note"] != "owner answered" || data["to"] != "ready" {
		t.Fatalf("payload: %v", data)
	}

	// Without a note: exactly as before — no note field on the event.
	runOK(t, nil, nil, "task", "block", "--db", db, "--agent", agent, t1.Key, "--reason", "again")
	before = lastSeq(t, db)
	runOK(t, nil, nil, "task", "unblock", "--db", db, "--agent", agent, t1.Key)
	evs = logEvents(t, db, before)
	var un2 model.Event
	for _, ev := range evs {
		if data, _ := ev.Data.(map[string]any); data != nil && data["unblock"] == true {
			un2 = ev
		}
	}
	if un2.Kind == "" {
		t.Fatalf("no note-less unblock event in %v", evs)
	}
	data2, _ := un2.Data.(map[string]any)
	if _, present := data2["note"]; present {
		t.Fatalf("note field on a note-less unblock: %v", data2)
	}

	// The incident shape, minus the bad flag: --board + --note
	// is the WORKING unblock — the flags the verb acts on. The silent
	// no-op the incident hit (--version, which unblock does not act on)
	// is pinned as a usage error in TestForeignFlagIsUsageError.
	runOK(t, nil, nil, "task", "block", "--db", db, "--agent", agent, t1.Key, "--reason", "board-flagged")
	before = lastSeq(t, db)
	var out2 model.Task
	runOK(t, nil, &out2, "task", "unblock", "--db", db, "--board", "default", "--agent", agent, t1.Key, "--note", "via the board flag")
	if out2.Status != "ready" {
		t.Fatalf("unblock --board: unblocked to: %+v", out2)
	}
	evs = logEvents(t, db, before)
	var un3 model.Event
	for _, ev := range evs {
		if data, _ := ev.Data.(map[string]any); data != nil && data["unblock"] == true {
			un3 = ev
		}
	}
	if un3.Kind == "" {
		t.Fatalf("no --board unblock event in %v", evs)
	}
	data3, _ := un3.Data.(map[string]any)
	if data3["note"] != "via the board flag" {
		t.Fatalf("--board unblock payload: %v", data3)
	}
}

// I8 — the log face's filtered snapshot read (the usability audit's item
// 6): the tail window (last N of the filtered stream, chronological), the
// kind/actor equality filters, the limit cap, the unknown-kind empty page,
// and the tail+since mutual-exclusion law (canonical envelope, exit 1).
func TestCLIContractLogFilters(t *testing.T) {
	tmp := t.TempDir()
	db := filepath.Join(tmp, "logfilters.db")
	const agent = "it-log"

	// logArgs runs `log --db <db> <args...>` and decodes the NDJSON events
	// (the trailing meta line carries no kind).
	logArgs := func(t *testing.T, args ...string) []model.Event {
		t.Helper()
		full := append([]string{"log", "--db", db}, args...)
		code, out, errOut := run(t, nil, full...)
		if code != 0 {
			t.Fatalf("%v: exit %d: %s", full, code, errOut)
		}
		var evs []model.Event
		dec := json.NewDecoder(bytes.NewReader(out))
		for {
			var ev model.Event
			if err := dec.Decode(&ev); err != nil {
				if err == io.EOF {
					break
				}
				t.Fatalf("%v: stdout is not NDJSON: %v\n%s", full, err, out)
			}
			if ev.Kind == "" { // the meta line
				break
			}
			evs = append(evs, ev)
		}
		return evs
	}
	seqs := func(evs []model.Event) []int64 {
		out := make([]int64, len(evs))
		for i, e := range evs {
			out[i] = e.Seq
		}
		return out
	}
	// 1 board-created, 2 task-created, 3 task-moved, 4 fallback-fired
	// (the unassigned ready entry, Ch 2), 5 not-reached (the move-to-ready's
	// delivery outcome — the CLI world holds no long-poll, Ch 1+3),
	// 6 claimed, 7 task-created, 8 commented, 9 mentioned, 10 not-reached
	// (the mention's delivery outcome).
	runOK(t, nil, nil, "init", "--db", db)
	var t1 model.Task
	runOK(t, nil, &t1, "task", "add", "--db", db, "--agent", agent, "--title", "First")
	runOK(t, nil, &t1, "task", "move", "--db", db, "--agent", agent, t1.Key, "--to", "ready")
	var cr model.ClaimResult
	runOK(t, nil, &cr, "task", "claim", "--db", db, "--agent", agent, t1.Key)
	var t2 model.Task
	runOK(t, nil, &t2, "task", "add", "--db", db, "--agent", agent, "--title", "Second")
	// --at it-log: the fixture's own agent (board-touched by the verbs
	// above) — the mention resolves, so the log stays the 10 events this
	// test pins (the failing-wake events are pinned in the logic suite).
	runOK(t, nil, nil, "task", "comment", "--db", db, "--agent", "bob", t2.Key, "--body", "hi alice", "--at", "it-log")

	// The default window (since=0) is the full 10, chronological.
	if got := seqs(logArgs(t, "--limit", "200")); len(got) != 10 || got[0] != 1 || got[9] != 10 {
		t.Fatalf("default window: %v", got)
	}

	// tail: the last 3, chronological (8,9,10).
	if got := seqs(logArgs(t, "--tail", "3")); len(got) != 3 || got[0] != 8 || got[1] != 9 || got[2] != 10 {
		t.Fatalf("tail: %v", got)
	}

	// kind: only task-created (2,7).
	if got := seqs(logArgs(t, "--kind", "task-created")); len(got) != 2 || got[0] != 2 || got[1] != 7 {
		t.Fatalf("kind: %v", got)
	}

	// actor: bob's events (8,9).
	if got := seqs(logArgs(t, "--actor", "bob")); len(got) != 2 || got[0] != 8 || got[1] != 9 {
		t.Fatalf("actor: %v", got)
	}

	// filters compose: commented AND bob → 8.
	if got := seqs(logArgs(t, "--kind", "commented", "--actor", "bob")); len(got) != 1 || got[0] != 8 {
		t.Fatalf("composed: %v", got)
	}

	// tail of the filtered stream: tail 3 of {task-created} = both (2,7).
	if got := seqs(logArgs(t, "--tail", "3", "--kind", "task-created")); len(got) != 2 || got[0] != 2 || got[1] != 7 {
		t.Fatalf("filtered tail: %v", got)
	}

	// the limit caps the tail window: tail 3, limit 2 → the last 2 (9,10).
	if got := seqs(logArgs(t, "--tail", "3", "--limit", "2")); len(got) != 2 || got[0] != 9 || got[1] != 10 {
		t.Fatalf("tail cap: %v", got)
	}

	// an unknown kind is an empty page, not an error.
	if got := logArgs(t, "--kind", "no-such-kind"); len(got) != 0 {
		t.Fatalf("unknown kind: %v", got)
	}

	// the law: --tail and --since are mutually exclusive (exit 1, envelope).
	wantCode(t, nil, 1, model.CodeBadRequest, "log", "--db", db, "--tail", "3", "--since", "1")
}

// unused guard: keep the timeout import honest if the race test goes async.
var _ = time.Second
