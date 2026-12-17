// SPDX-License-Identifier: AGPL-3.0-only

// toolsets.go — the client surfaces' tool lists (M13, LIA-346): what
// each client surface ships, for the doctor verb to diff against the
// server's live manifest (GET /api/v1/manifest).
//
// The two surfaces that consume the board's tool face:
//   - hermes — the hermes plugin (hermes/provider.py): a thin REST
//     client whose tools are the build_tools list in that file.
//   - opencode — the opencode surface works through the CLI itself
//     (the opencode-plugin, opencode-plugin/index.ts, is a context
//     plugin — it registers no tools), so its tool list is the CLI's
//     own registered board-verb set (the 1:1 verb map below).
//
// These lists are baked in at build time — that is the point: a client
// built from an old commit keeps the old list, and doctor names exactly
// what it cannot call on a server that has since grown (the observed
// failure class: a handover that could not be called from an installed
// plugin and had to be requested through a comment).
//
// They are mirrors, not sources: the plugin's list is
// hermes/provider.py's, the CLI's list is commands.go's verbs. The
// mirrors are pinned by tests keep them honest:
// TestHermesToolsMirror reads hermes/provider.py from the repo and
// extracts the registered names.
package cli

// hermesTools — the hermes plugin's registered tools (mirrors the
// build_tools list in hermes/provider.py; TestHermesToolsMirror keeps
// the two in lockstep with the file).
var hermesTools = []string{
	"task_claim", "task_release", "task_done", "task_create", "task_get",
	"task_brief", "task_list", "task_search", "task_move", "task_patch",
	"task_subtree_move", "task_unblock", "task_comment", "task_comments",
	"task_approve", "task_reject", "board_list", "board_export",
	"board_workflow", "board_stats", "attention", "summary", "ask", "event_wait", "who",
}

// cliTools — the CLI's own registered board-verb set (the opencode
// surface: opencode works through the CLI, so its installed tool list
// is this binary's). Each entry names the MCP tool the verb expresses;
// the map is 1:1 (commands.go).
var cliTools = []string{
	"task_claim",        // claim / task claim
	"task_done",         // done
	"task_handover",     // handover
	"task_create",       // task add
	"task_get",          // task get
	"task_brief",        // task get --briefing
	"task_list",         // task list
	"task_search",       // task search
	"task_move",         // task move
	"task_subtree_move", // task move --subtree
	"task_patch",        // task patch
	"task_unblock",      // task unblock
	"task_release",      // task release
	"task_comment",      // task comment
	"task_comments",     // task comments
	"task_approve",      // task approve
	"task_reject",       // task reject
	"task_pr_report",    // task pr
	"board_list",        // board list
	"board_export",      // export
	"board_workflow",    // board workflow get
	"board_stats",       // board stats
	"event_wait",        // wait
	"attention",         // attention
	"summary",           // summary
	"ask",               // ask
	"who",               // who
	"health",            // health
	"doc_create",        // doc create
	"doc_get",           // doc get
	"doc_list",          // doc list
	"doc_update",        // doc update
	"doc_transfer",      // doc transfer
	"doc_delete",        // doc delete
	"doc_search",        // doc search
	"note_list",         // note list
	"note_get",          // note get
}

// hermesExempt — the tools the hermes plugin face deliberately does
// not register, each with the rationale it carries (mirrors the module
// header of hermes/provider.py). The hermes side reaches these through
// the board's web page and the CLI (liaisely-board). They are the
// doctor's blind spot (LIA-986): a manifest tool in this map is an
// intentional plugin-less choice, not drift. TestHermesExemptionsAreHonest
// keeps the map honest — every entry has a reason, and none names a
// tool the face actually ships.
var hermesExempt = map[string]string{
	"doc_create":     "the hermes side reads documents through the board's web page and the CLI",
	"doc_delete":     "the hermes side reads documents through the board's web page and the CLI",
	"doc_get":        "the hermes side reads documents through the board's web page and the CLI",
	"doc_list":       "the hermes side reads documents through the board's web page and the CLI",
	"doc_search":     "the hermes side reads documents through the board's web page and the CLI",
	"doc_transfer":   "the hermes side reads documents through the board's web page and the CLI",
	"doc_update":     "the hermes side reads documents through the board's web page and the CLI",
	"note_get":       "the hermes side reads notes through the board's web page and the CLI",
	"note_list":      "the hermes side reads notes through the board's web page and the CLI",
	"task_handover":  "the human-decided transfer has no Hermes-side workflow",
	"task_pr_report": "the board's poller and the CLI carry the PR facts on the hermes side",
	"health":         "the server build state reaches the hermes side through the CLI (liaisely health) and the public /healthz; the plugin tool is a tracked follow-up",
}

// surface is one client surface: its name (the --surface selector),
// the tool list it ships, and the tools it deliberately does not ship
// (name → the documented reason; the doctor subtracts them from the
// drift diff and counts them in the report).
type surface struct {
	name   string
	tools  []string
	exempt map[string]string
}

// clientSurfaces — the two surfaces doctor diffs. Order is the report
// order.
var clientSurfaces = []surface{
	{"hermes", hermesTools, hermesExempt},
	{"opencode", cliTools, nil},
}
