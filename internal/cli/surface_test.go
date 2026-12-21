// SPDX-License-Identifier: AGPL-3.0-only

// surface_test.go — the surface-parity drift gate (LIA-444, architect
// review 2026-11-21 finding #1: surface/doc drift is the recurring
// failure mode — the docs say 20 tools while the face registers 22; the
// face lags the contract; the installed copy drifts from the repo).
//
// The doctor verb (M13, LIA-346) gates client-vs-server drift. This
// gate extends the same idea one level down — the contract-vs-faces and
// docs-vs-engine drifts the doctor cannot see (it diffs installed
// surfaces against a live server; it cannot diff the contract against
// the faces, or the docs against the manifest):
//
//   - every verb of the service.Service contract is reachable on at
//     least one agent face (MCP or CLI), or carries a recorded
//     exemption in surface_allowlist.txt (the allowlist is the law: a
//     line there is a reviewed decision, not a default);
//   - the tool counts stated in README.md and docs/quickstart.md match
//     the server's manifest (derived from the registration — the
//     manifest cannot drift from the face, so pinning the docs against
//     it pins them against the face).
//
// Red on a deliberate mutation: a verb removed from every face (and not
// exempted), a mapped tool renamed out of existence, a count edited in
// a doc. Green on main.

package cli

import (
	"bufio"
	"bytes"
	"io"
	"log/slog"
	"os"
	"reflect"
	"regexp"
	"strings"
	"sync"
	"testing"

	"github.com/Greg-GB/liaisely/internal/mcp"
	"github.com/Greg-GB/liaisely/internal/service"
)

// contractFace maps every service.Service verb to the face(s) that
// express it. A reference is "mcp:<tool>" (the tool name in the MCP
// namespace — both agent faces speak it: the MCP face registers it, the
// CLI face mirrors it 1:1 in cliTools) or "cli:<command>" (a top-level
// CLI command the agent runs directly: the opencode surface works
// through this binary). This table is the law under test: a new
// contract verb without an entry is drift, and an entry naming a face
// that no longer registers the tool is drift.
var contractFace = map[string][]string{
	// ---- identity / observation
	"Who":      {"mcp:who"},
	"WhoBoard": {"mcp:who"}, // the who tool's board parameter
	// WhoPage — the roster WITH the server's build identity (LIA-1065):
	// the who tool's backing read (the handler calls WhoPage; the bridge
	// reports the SERVER's identity from it, never its own). Same face as
	// Who/WhoBoard — the who tool's board parameter selects the scope.
	"WhoPage": {"mcp:who"},
	// BoardHealth — the board health probe (LIA-465): the top-level CLI
	// probe (no MCP tool; the page renders the verdict in a later web
	// row). The REST route is the agent's remote face.
	"BoardHealth": {"cli:board-health"},
	"Roster":      {}, // allowlist: the human page's operator view
	// The stats reads: Stats is the global view, StatsBoard
	// the board-scoped read (the board_stats tool's board parameter;
	// absent = the global view).
	"Stats":              {"mcp:board_stats"},
	"StatsBoard":         {"mcp:board_stats"},
	"StatsAll":           {}, // allowlist: the mode B merged view, the page's
	"Export":             {"mcp:board_export"},
	"WaitEvents":         {"mcp:event_wait"},
	"WaitEventsAll":      {"mcp:event_wait"}, // no board parameter = the global log
	"WaitEventsFiltered": {"mcp:event_wait"}, // the kind/actor/task parameters
	// The held-channel registry (Ch 1+3, LIA-755): the long-poll's
	// set/clear seams. Internal lifecycle plumbing — the faces invoke
	// them as a side effect of a long-poll connection opening/closing;
	// no agent face calls them directly, so they are allowlisted.
	"RegisterChannel":   {}, // allowlist: the long-poll's set seam
	"UnregisterChannel": {}, // allowlist: the long-poll's clear seam
	"EventsSnapshot":    {"cli:log"},
	// The Health verb: the CLI's health command (local: the engine's
	// liveness probe; remote: the public /healthz) and the MCP health
	// tool — the /healthz payload on the wire, the agent's deployed-build
	// probe (no shell needed; the version is the server's build identity).
	"Health": {"cli:health", "mcp:health"},

	// ---- boards
	"CreateBoard":        {"cli:board"},
	"ListBoards":         {"mcp:board_list"},
	"GetBoard":           {"cli:board"},
	"SetWorkflow":        {"cli:board"},
	"SetAutoMergeBounds": {"cli:board"},
	"SetStaleWindow":     {"cli:board"}, // board stale set (the REST route is the agent's remote face)
	"SetGitHubRepo":      {"cli:board"}, // board github-repo set (the REST route is the agent's remote face)

	// ---- tasks
	"CreateTask":       {"mcp:task_create"},
	"GetTask":          {"mcp:task_get"},
	"TaskBriefing":     {"mcp:task_brief", "cli:task"}, // task get --briefing (LIA-451)
	"DecisionTrace":    {"cli:task"},                   // task why (the review-rules rollout, R1; LIA-724) — the CLI face only: the human why surface (the MCP face arrives with the routing, R2)
	"ListTasks":        {"mcp:task_list"},
	"ListTasksUnion":   {"cli:task"}, // task list with the wildcard board
	"Attention":        {"mcp:attention"},
	"Summary":          {"mcp:summary", "cli:summary"}, // the one-call board read (M14, LIA-611)
	"SearchTasks":      {"mcp:task_search"},
	"ReportPRFact":     {"mcp:task_pr_report"},
	"ListPRFacts":      {}, // allowlist: folded into task_get's context pack
	"ListBoardPRFacts": {}, // allowlist: the human page's review-verdict view
	"MoveTask":         {"mcp:task_move"},
	"SubtreeMove":      {"mcp:task_subtree_move"},
	"PatchTask":        {"mcp:task_patch"},
	"Unblock":          {"mcp:task_unblock"},
	"Release":          {"mcp:task_release"},
	"Approve":          {"mcp:task_approve"},
	"Reject":           {"mcp:task_reject"},
	// The all-or-nothing batch write face: the task batch CLI verb
	// (the REST route POST /boards/{key}/batch is the agent's remote
	// face). No MCP tool — the manifest's tool set is a separate pin.
	"Batch": {"cli:task"},

	// ---- comments
	"AddComment":   {"mcp:task_comment"},
	"ListComments": {"mcp:task_comments"},

	// ---- the work loop
	"Claim":     {"mcp:task_claim"},
	"ClaimTask": {"cli:task"}, // task claim <key>
	"Done":      {"mcp:task_done"},
	"NextTask":  {"cli:next"},
	"Handover":  {"mcp:task_handover"},
	// The operator's attempt-ceiling reset (LIA-449): the operator
	// surface only — local CLI with the operator caller class (remote
	// mode: the server applies the class law to the caller's token). No
	// MCP face: an agent must not reach the human "resume" decision.
	"ResetAttemptCeiling": {"cli:ceiling-reset"},

	// ---- documents (docs/product-direction.md, LIA-677)
	//
	// Phase 1 (the entity PR) exposes the document entity on the REST
	// face only (the remote CLI works it as its face). The agent-facing
	// doc_* MCP tools and doc CLI verbs land in phase 2 (references +
	// faces, LIA-679) — until then these verbs are deliberately
	// faceless on the MCP/CLI surface: allowlisted below, with this
	// reason.
	// The document entity (docs/product-direction.md): the doc_*
	// MCP face (phase 2, LIA-679) with the CLI mirror (doc.go).
	"CreateDocument":   {"mcp:doc_create"},
	"GetDocument":      {"mcp:doc_get"},
	"ListDocuments":    {"mcp:doc_list"},
	"UpdateDocument":   {"mcp:doc_update"},
	"TransferDocument": {"mcp:doc_transfer"},
	"DeleteDocument":   {"mcp:doc_delete"},
	"SearchDocuments":  {"mcp:doc_search"},

	// ---- notes (docs/engine-features.md, LIA-748)
	//
	// The note entity: the face is the two reads (the note is written
	// by the board actor inside the done move's transaction — there is
	// no write face). The note_* MCP tools with the note CLI mirror.
	"GetNote":   {"mcp:note_get", "cli:note"},
	"ListNotes": {"mcp:note_list", "cli:note"},
}

// mcpFaceNames is the server manifest (derived from the registration —
// the single source of truth, M13 LIA-346) plus the CLI's own 1:1 verb
// mirror (the opencode surface). The union is what the agent faces can
// reach.
func mcpFaceNames(t *testing.T) map[string]bool {
	t.Helper()
	// A nil service is fine: ToolNames builds the server (registration
	// only — no handler runs), and the gate cares about the names, not
	// a live engine.
	names := mcp.New(nil, "gate", "gate", "test",
		slog.New(slog.NewTextHandler(io.Discard, nil))).ToolNames()
	set := map[string]bool{}
	for _, n := range names {
		set[n] = true
	}
	for _, n := range cliTools {
		set[n] = true
	}
	return set
}

// topLevelCommands is the CLI's top-level command index, parsed from
// usage() (the COMMANDS block: one line per command, 2-space indent;
// continuation lines are more deeply indented). The same index the
// agents parse off a usage error — pinning it as the CLI face's
// registry.
func topLevelCommands(t *testing.T) map[string]bool {
	t.Helper()
	old := os.Stderr
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatalf("stderr pipe: %v", err)
	}
	// Concurrent drain (the LIA-205 pattern, as runCaptured in
	// verbmatrix_test.go): the write-then-read design below deadlocked
	// whenever the usage text exceeded the pipe buffer (shrinkable
	// under host load — 8KB on the deployment host, where the ~12.6KB
	// usage blocks the write before any read starts; LIA-416).
	var buf bytes.Buffer
	var wg sync.WaitGroup
	wg.Add(1)
	go func() { defer wg.Done(); io.Copy(&buf, r) }()
	os.Stderr = w
	(&App{Version: "test"}).usage()
	os.Stderr = old
	w.Close()
	wg.Wait()
	cmds := map[string]bool{}
	sc := bufio.NewScanner(&buf)
	inCmds := false
	for sc.Scan() {
		line := sc.Text()
		if line == "COMMANDS" {
			inCmds = true
			continue
		}
		if !inCmds {
			continue
		}
		if line != "" && !strings.HasPrefix(line, " ") {
			break // the next section header (column 0): the COMMANDS block ended
		}
		if strings.HasPrefix(line, "  ") && !strings.HasPrefix(line, "    ") {
			cmds[strings.Fields(line)[0]] = true
		}
	}
	if len(cmds) < 10 {
		t.Fatalf("usage parse: only %d top-level commands (parser drift?)", len(cmds))
	}
	return cmds
}

// readAllowlist loads surface_allowlist.txt (one verb per line, #
// comments). The file is the law: its absence is a gate failure, not a
// green pass.
func readAllowlist(t *testing.T) map[string]bool {
	t.Helper()
	data, err := os.ReadFile("surface_allowlist.txt")
	if err != nil {
		t.Fatalf("allowlist missing (the gate needs its law file): %v", err)
	}
	set := map[string]bool{}
	for _, line := range strings.Split(string(data), "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		set[strings.Fields(line)[0]] = true
	}
	return set
}

// serviceVerbs enumerates the contract (reflect over the interface —
// no hand list to drift from the contract it guards).
func serviceVerbs(t *testing.T) []string {
	t.Helper()
	typ := reflect.TypeOf((*service.Service)(nil)).Elem()
	verbs := make([]string, 0, typ.NumMethod())
	for i := 0; i < typ.NumMethod(); i++ {
		verbs = append(verbs, typ.Method(i).Name)
	}
	return verbs
}

// TestSurfaceParityContractReachable — every contract verb is on at
// least one agent face, or exempted in the allowlist. A verb with no
// mapping at all (a new contract verb nobody wired) is drift by
// itself: it cannot be reachable, and it is not exempted.
func TestSurfaceParityContractReachable(t *testing.T) {
	faces := mcpFaceNames(t)
	commands := topLevelCommands(t)
	exempt := readAllowlist(t)

	// The allowlist itself is checked against the contract: an
	// exemption for a verb the contract no longer has is stale law
	// (the face gap it excused is gone — delete the line).
	verbs := serviceVerbs(t)
	for name := range exempt {
		if !inList(verbs, name) {
			t.Errorf("allowlist names %q, which is no longer a contract verb — stale exemption", name)
		}
	}

	for _, verb := range verbs {
		refs, mapped := contractFace[verb]
		if !mapped {
			t.Errorf("contract verb %q has no face mapping — drift (map it, or exempt it in the allowlist with the reason)", verb)
			continue
		}
		if len(refs) == 0 && !exempt[verb] {
			t.Errorf("contract verb %q maps to no face and is not in the allowlist — drift", verb)
			continue
		}
		reachable := false
		for _, ref := range refs {
			kind, name, ok := strings.Cut(ref, ":")
			if !ok {
				t.Errorf("contract verb %q: bad face reference %q (want mcp:<tool> or cli:<command>)", verb, ref)
				continue
			}
			switch kind {
			case "mcp":
				if faces[name] {
					reachable = true
				}
			case "cli":
				if commands[name] {
					reachable = true
				}
			default:
				t.Errorf("contract verb %q: unknown face kind %q in %q", verb, kind, ref)
			}
		}
		if reachable {
			continue
		}
		// No face reached it: only the allowlist excuses the gap — and
		// only when the verb is mapped to nothing (refs empty). A
		// mapped verb whose named faces all vanished is drift: the
		// mapping says a face has it; the face says otherwise.
		if len(refs) > 0 {
			t.Errorf("contract verb %q's mapped face(s) %v register no such tool/command — drift (renamed or removed from the face)", verb, refs)
		} else if !exempt[verb] {
			t.Errorf("contract verb %q is on no face and not in the allowlist — drift", verb)
		}
	}
}

var toolsRe = regexp.MustCompile(`(\d+) tools`)

// TestSurfaceParityDocCounts — every "N tools" statement in README.md
// and docs/quickstart.md matches the manifest's count. The manifest is
// derived from the registration, so the docs are pinned to the face.
func TestSurfaceParityDocCounts(t *testing.T) {
	h := mcp.New(nil, "gate", "gate", "test", slog.New(slog.NewTextHandler(io.Discard, nil)))
	want := len(h.ToolNames())
	for _, path := range []string{"../../README.md", "../../docs/quickstart.md"} {
		data, err := os.ReadFile(path)
		if err != nil {
			t.Fatalf("read %s: %v", path, err)
		}
		for i, line := range strings.Split(string(data), "\n") {
			for _, m := range toolsRe.FindAllStringSubmatchIndex(line, -1) {
				stated := line[m[2]:m[3]]
				if stated != itoa(want) {
					t.Errorf("surface-parity drift: %s line %d states %s tools, the manifest registers %d — the doc and the face have drifted (the recurring failure mode, LIA-444)", path, i+1, stated, want)
				}
			}
		}
	}
}

func inList(list []string, s string) bool {
	for _, x := range list {
		if x == s {
			return true
		}
	}
	return false
}

func itoa(n int) string {
	if n == 0 {
		return "0"
	}
	var b [20]byte
	i := len(b)
	for n > 0 {
		i--
		b[i] = byte('0' + n%10)
		n /= 10
	}
	return string(b[i:])
}
