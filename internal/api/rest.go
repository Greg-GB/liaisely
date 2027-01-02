// SPDX-License-Identifier: AGPL-3.0-only

// rest.go — the REST endpoints of plan §18.3, plus the documented superset
// (see package doc) that the remote CLI's work loop needs.
//
// Every handler follows the same shape: decode canonical JSON (or query
// params) → call service.Service with the authenticated actor → write the
// canonical response. Errors go through Server.writeError, which maps the
// canonical model.Error codes to HTTP statuses (§18.2). This layer owns no
// board logic: the engine is the law.
//
// Identity: mutations require X-Agent (enforced in auth.go); the actor is
// read from the context. Reads may omit it. Board-scoped routes take the
// board as a path segment (Go 1.22 method patterns).
package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/Greg-GB/liaisely/internal/digest"
	"github.com/Greg-GB/liaisely/internal/exportview"
	"github.com/Greg-GB/liaisely/internal/intent"
	"github.com/Greg-GB/liaisely/internal/logic"
	"github.com/Greg-GB/liaisely/internal/model"
	"github.com/Greg-GB/liaisely/internal/query"
	"github.com/Greg-GB/liaisely/internal/report"
)

// registerREST mounts the REST routes on the server mux.
//
// Route note: GET .../tasks/next and GET .../tasks/search are more
// specific than GET .../tasks/{taskkey} (a literal segment beats a
// wildcard), so all three coexist.
func registerREST(mux *http.ServeMux, s *Server) {
	mux.HandleFunc("GET /api/v1/boards", s.listBoards)
	mux.HandleFunc("POST /api/v1/boards", s.createBoard)
	// The board-scoped routes sit on a sub-mux wrapped in the
	// membership gate (LIA-446): the mode B board admits the member per
	// the route class; a mode A board (no member rows) is ungated.
	boardMux := http.NewServeMux()
	boardMux.HandleFunc("GET /api/v1/boards/{key}", s.getBoard)
	boardMux.HandleFunc("GET /api/v1/boards/{key}/health", s.boardHealth) // LIA-465 (read class)
	boardMux.HandleFunc("PUT /api/v1/boards/{key}/workflow", s.setWorkflow)
	boardMux.HandleFunc("PUT /api/v1/boards/{key}/automerge", s.setAutoMerge)
	boardMux.HandleFunc("PUT /api/v1/boards/{key}/stale-window", s.setStaleWindow)
	boardMux.HandleFunc("PUT /api/v1/boards/{key}/github-repo", s.setGitHubRepo)
	boardMux.HandleFunc("POST /api/v1/boards/{key}/claim", s.claim) // superset
	boardMux.HandleFunc("GET /api/v1/boards/{key}/tasks", s.listTasks)
	boardMux.HandleFunc("POST /api/v1/boards/{key}/tasks", s.createTask)
	boardMux.HandleFunc("GET /api/v1/boards/{key}/tasks/next", s.nextTask)      // superset
	boardMux.HandleFunc("GET /api/v1/boards/{key}/tasks/search", s.searchTasks) // superset (LIA-249)
	boardMux.HandleFunc("GET /api/v1/boards/{key}/tasks/{taskkey}", s.getTask)
	boardMux.HandleFunc("GET /api/v1/boards/{key}/tasks/{taskkey}/briefing", s.taskBriefing)        // LIA-451 (read class)
	boardMux.HandleFunc("GET /api/v1/boards/{key}/tasks/{taskkey}/decision-trace", s.decisionTrace) // LIA-724 (read class)
	boardMux.HandleFunc("PATCH /api/v1/boards/{key}/tasks/{taskkey}", s.patchTask)
	boardMux.HandleFunc("POST /api/v1/boards/{key}/tasks/{taskkey}/claim", s.claimTask)
	boardMux.HandleFunc("POST /api/v1/boards/{key}/tasks/{taskkey}/unblock", s.unblock)            // superset
	boardMux.HandleFunc("POST /api/v1/boards/{key}/tasks/{taskkey}/ceiling-reset", s.ceilingReset) // LIA-449 (operator-class)
	boardMux.HandleFunc("POST /api/v1/boards/{key}/tasks/{taskkey}/release", s.release)            // superset
	boardMux.HandleFunc("POST /api/v1/boards/{key}/tasks/{taskkey}/done", s.done)                  // superset
	boardMux.HandleFunc("POST /api/v1/boards/{key}/tasks/{taskkey}/handover", s.handover)          // LIA-38
	boardMux.HandleFunc("POST /api/v1/boards/{key}/tasks/{taskkey}/subtree/move", s.subtreeMove)   // LIA-251
	boardMux.HandleFunc("POST /api/v1/boards/{key}/tasks/{taskkey}/approve", s.approve)
	boardMux.HandleFunc("POST /api/v1/boards/{key}/tasks/{taskkey}/reject", s.reject)
	boardMux.HandleFunc("POST /api/v1/boards/{key}/tasks/{taskkey}/comments", s.addComment)
	boardMux.HandleFunc("GET /api/v1/boards/{key}/tasks/{taskkey}/comments", s.listComments)
	boardMux.HandleFunc("POST /api/v1/boards/{key}/tasks/{taskkey}/pr-facts", s.reportPRFact)
	boardMux.HandleFunc("GET /api/v1/boards/{key}/tasks/{taskkey}/pr-facts", s.listPRFacts)
	boardMux.HandleFunc("GET /api/v1/boards/{key}/tasks/{taskkey}/artifacts/{index}/render", s.renderArtifact) // M13, LIA-312
	boardMux.HandleFunc("GET /api/v1/boards/{key}/pr-facts", s.listBoardPRFacts)                               // superset (M11, LIA-128)
	boardMux.HandleFunc("GET /api/v1/boards/{key}/roster", s.roster)                                           // M13, LIA-324
	boardMux.HandleFunc("GET /api/v1/boards/{key}/attention", s.attention)                                     // M13, LIA-311
	boardMux.HandleFunc("GET /api/v1/boards/{key}/summary", s.summary)                                         // M14, LIA-611
	boardMux.HandleFunc("GET /api/v1/boards/{key}/digest", s.boardDigest)                                      // LIA-262
	boardMux.HandleFunc("GET /api/v1/boards/{key}/report", s.boardReport)                                      // LIA-247
	// The board-scoped document entity (docs/product-direction.md,
	// LIA-677): a reference, not a work item (no claim, no status, no
	// lifecycle).
	boardMux.HandleFunc("POST /api/v1/boards/{key}/documents", s.createDocument)
	boardMux.HandleFunc("GET /api/v1/boards/{key}/documents", s.listDocuments)
	boardMux.HandleFunc("GET /api/v1/boards/{key}/documents/search", s.searchDocuments) // LIA-679 (phase 2)
	// The batch write face: an ordered call list in ONE write transaction
	// (all-or-nothing) — the multi-step submission surface.
	boardMux.HandleFunc("POST /api/v1/boards/{key}/batch", s.batch)
	boardMux.HandleFunc("GET /api/v1/boards/{key}/documents/{dockey}", s.getDocument)
	boardMux.HandleFunc("PATCH /api/v1/boards/{key}/documents/{dockey}", s.updateDocument)
	boardMux.HandleFunc("POST /api/v1/boards/{key}/documents/{dockey}/transfer", s.transferDocument)
	boardMux.HandleFunc("POST /api/v1/boards/{key}/documents/{dockey}/delete", s.deleteDocument)
	boardMux.HandleFunc("GET /api/v1/boards/{key}/notes", s.listNotes)
	boardMux.HandleFunc("GET /api/v1/boards/{key}/notes/{notekey}", s.getNote)
	// Natural-language query (plan M8 D3, E5): the LLM translates the
	// question into the closed AskQuery vocabulary and the deterministic
	// executor runs it. Env-gated: an unconfigured server answers the
	// NotFound envelope — the board page probes that to hide its box.
	boardMux.HandleFunc("GET /api/v1/boards/{key}/ask", s.handleAsk)
	// The membership surface (LIA-446): list (any member) + the
	// upsert/remove (the owner class).
	boardMux.HandleFunc("GET /api/v1/boards/{key}/members", s.listBoardMembers)
	boardMux.HandleFunc("PUT /api/v1/boards/{key}/members/{name}", s.putBoardMember)
	boardMux.HandleFunc("DELETE /api/v1/boards/{key}/members/{name}", s.deleteBoardMember)
	// Delete surface (M7 D5): operator verbs, shared-token only, event
	// log untouched (deletes.go) — on a tiered board the owner class
	// (boardACLClass: the board/task-delete and the board delete).
	boardMux.HandleFunc("DELETE /api/v1/boards/{key}", s.deleteBoard)
	boardMux.HandleFunc("DELETE /api/v1/boards/{key}/tasks/{taskkey}", s.deleteTask)
	mux.Handle("/api/v1/boards/", s.boardGuard(boardMux))
	mux.HandleFunc("GET /api/v1/events", s.events)
	mux.HandleFunc("GET /api/v1/who", s.who)
	mux.HandleFunc("GET /api/v1/me", s.me)                          // M13, LIA-387
	mux.HandleFunc("POST /api/v1/sessions", s.createSession)        // LIA-401
	mux.HandleFunc("GET /api/v1/sessions", s.listSessions)          // LIA-401
	mux.HandleFunc("DELETE /api/v1/sessions/{id}", s.revokeSession) // LIA-401
	mux.HandleFunc("GET /api/v1/stats", s.stats)
	mux.HandleFunc("GET /api/v1/export", s.export)
	// The consistent online backup (LIA-252): an admin route (auth.go),
	// the octet-stream snapshot of the whole DB — the stop-copy path's
	// no-stop successor (docs/operations.md).
	mux.HandleFunc("GET /api/v1/backup", s.handleBackup)
	// The deployment-config read (M13, LIA-373): the effective
	// deployment layer — the admin surface (auth.go isAdminRoute):
	// the shared token or an operator-kind token; read-only (there is
	// no runtime mutation of deployment settings).
	mux.HandleFunc("GET /api/v1/info", s.info)
	// Per-agent tokens (M6 D3): server configuration, shared-token only.
	mux.HandleFunc("POST /api/v1/agents/{agent}/token", s.addAgentToken)
	mux.HandleFunc("GET /api/v1/agents/tokens", s.listAgentTokens)
	mux.HandleFunc("DELETE /api/v1/agents/{agent}/token", s.revokeAgentToken)
	// The mode B account surface (M12 #3, LIA-153): the operator's
	// bootstrap routes — create/list the owner accounts, revoke or
	// delete one (admin surface, like the token routes above).
	mux.HandleFunc("POST /api/v1/accounts", s.createAccount)
	mux.HandleFunc("GET /api/v1/accounts", s.listAccounts)
	mux.HandleFunc("DELETE /api/v1/accounts/{name}/token", s.revokeAccountToken)
	mux.HandleFunc("DELETE /api/v1/accounts/{name}", s.deleteAccount)
	// Agent configuration (M7 D0/D5): shared-token only (agents.go).
	mux.HandleFunc("PATCH /api/v1/agents/{agent}", s.patchAgent)
	mux.HandleFunc("DELETE /api/v1/agents/{agent}", s.deleteAgent)
}

// ---- request bodies ----------------------------------------------------------
//
// Shapes mirror §18.3. Unknown fields are rejected: a client sending fields
// the server does not know is a version mismatch and deserves a 400, not a
// silent ignore.

type createBoardBody struct {
	Name     string          `json:"name"`
	Key      string          `json:"key,omitempty"`
	Workflow *model.Workflow `json:"workflow,omitempty"`
	// InputCap is the board's free-text byte cap (M13, LIA-339):
	// 0/absent = inherit the engine default, positive = the board's own.
	InputCap int64 `json:"input_cap,omitempty"`
	// Retention is the board's event retention window in seconds (M13,
	// LIA-338): 0/absent = inherit the server's --retention flag,
	// positive = the board's own window.
	Retention int64 `json:"retention,omitempty"`
	// Recurrence opts the board into the recurrence spawner (LIA-452):
	// creation-time only; absent/false = today, byte-for-byte.
	Recurrence bool `json:"recurrence,omitempty"`
}

type workflowBody struct {
	Workflow model.Workflow `json:"workflow"`
}

type createTaskBody struct {
	Title       string   `json:"title"`
	Description string   `json:"description,omitempty"`
	Priority    *int     `json:"priority,omitempty"`
	Reviewer    string   `json:"reviewer,omitempty"`
	Labels      []string `json:"labels,omitempty"`
	// Paths — the declared scope (M11, LIA-127, autonomy §2 fear 3):
	// repo-relative path globs; empty = the default scope.
	Paths []string `json:"paths,omitempty"`
	// Artifacts — the deliverables declared at creation (LIA-504): a
	// kind="pr" artifact makes the row immune to the auto-link's
	// create-only upsert (the review row declares the PR it reviews).
	Artifacts []model.Artifact `json:"artifacts,omitempty"`
	Parent    string           `json:"parent,omitempty"`
	BlockedBy []string         `json:"blocked_by,omitempty"`
	Status    string           `json:"status,omitempty"`
	// Due — the task's own schedule (LIA-248): an ISO-8601 (RFC3339)
	// string; empty = unscheduled.
	Due *string `json:"due,omitempty"`
	// Template — the task template name (M13, LIA-457): the engine
	// resolves it (the CLI's lookup order) and the skeleton fills the
	// fields the body leaves empty; an explicit field wins over the
	// template.
	Template string `json:"template,omitempty"`
	// Recurrence — the engine-native recurrence declaration (LIA-452):
	// the object {period, until|count}; omitted = no declaration
	// (byte-for-byte today). Validated on write; creation-time only.
	Recurrence *model.Recurrence `json:"recurrence,omitempty"`
	// ScheduledWake — the engine-native scheduled-wake declaration:
	// the object {schedule, wake, skip_if_open_child, until|count};
	// omitted = no declaration (byte-for-byte today). Validated on
	// write; creation-time only.
	ScheduledWake *model.ScheduledWake `json:"scheduled_wake,omitempty"`
	// Risk — the risk level declared at creation (M13, LIA-575): "",
	// "low", "medium", or "high"; absent = the low behavior. The
	// engine validates it (anything else = the create is refused).
	Risk string `json:"risk,omitempty"`
	// Steps — the checklist declared at creation (the steps feature,
	// PR 1): an ordered list of {text, state} steps (pending | done |
	// cancelled) — agent-declared data, exactly like the risk level;
	// the engine validates the shape (a malformed step = the create is
	// refused), empty = no checklist (byte-for-byte today's row).
	Steps []model.Step `json:"steps,omitempty"`
	// Ordered — the ordered-container flag: when true, a child created
	// under this row is auto-blocked on the newest existing sibling, so
	// the children run one at a time in creation order. absent/false =
	// unordered (byte-for-byte today). Creation-time only.
	Ordered bool `json:"ordered,omitempty"`
	// Children (LIA-450): the atomic multi-row create — a tree of child
	// rows created in the SAME transaction as the root (all-or-nothing).
	// A child's parent is its CONTAINING NODE (the tree position is the
	// parent; a child naming a different parent is a refusal). Keys are
	// assigned depth-first (the root, then each node's children in array
	// order). blocked_by is validated unchanged — the key must exist on
	// this board; a sibling's row exists in the create transaction, so
	// an in-tree blocker is legal (the tree can express its own run
	// order); a missing out-of-tree key is the usual refusal. Omitted =
	// today's single create, byte-for-byte.
	Children []createTaskBody `json:"children,omitempty"`
}

// patchTaskBody — §18.3 plus the documented superset field `note`
// (evidence for a done move to an end status, reason for a block).
type patchTaskBody struct {
	Status   string    `json:"status,omitempty"`
	Note     string    `json:"note,omitempty"`
	Priority *int      `json:"priority,omitempty"`
	Reviewer *string   `json:"reviewer,omitempty"`
	Labels   *[]string `json:"labels,omitempty"`
	// Paths — the declared scope (M11, LIA-127): replaced whole; absent =
	// unchanged, empty list = clear (back to the default scope).
	// Assignee only.
	Paths     *[]string         `json:"paths,omitempty"`
	Artifacts *[]model.Artifact `json:"artifacts,omitempty"`
	// Due — the schedule (LIA-248): ISO-8601 (RFC3339) string; absent =
	// unchanged, empty string = clear.
	Due *string `json:"due,omitempty"`
	// Title / Description — the text amend (M13, LIA-345): absent =
	// unchanged. Amendable only while the row is unclaimed and carries no
	// artifacts (otherwise AMEND_FORBIDDEN, 409). An empty title is
	// BAD_REQUEST; an empty description clears the text.
	Title       *string `json:"title,omitempty"`
	Description *string `json:"description,omitempty"`
	// Risk — the risk is settable by the assignee only: the assignee
	// declares the row, the paths and the risk are one class — claims
	// about one's own work.
	Risk *string `json:"risk,omitempty"`
	// Steps — the checklist (the steps feature, PR 1): replaced whole;
	// absent = unchanged, empty list = clear (back to no checklist).
	// Assignee only.
	Steps *[]model.Step `json:"steps,omitempty"`
	// WorkingMemory — the row's living current-state note:
	// absent = unchanged, empty string = clear (back to absent).
	// Assignee only.
	WorkingMemory *string `json:"working_memory,omitempty"`
	Version       *int    `json:"version"`
}

// actionBody is the shared body for the single-task actions. `note` is the
// evidence/reason (approve/reject/done); `version` is the documented
// superset giving --if-version parity with local mode.
type actionBody struct {
	Note    string `json:"note,omitempty"`
	Version *int   `json:"version,omitempty"`
}

// subtreeMoveBody is the subtree bulk move request (LIA-251): the target
// status (required — it is what every row moves to) and the optional note
// (the law for note-gated targets applies per row).
type subtreeMoveBody struct {
	Status string `json:"status"`
	Note   string `json:"note,omitempty"`
}

// handoverBody is the handover request (docs/engine-features.md §2,
// LIA-38): the successor, the required note, and the optional WIP branch.
type handoverBody struct {
	To     string `json:"to"`
	Note   string `json:"note"`
	Branch string `json:"branch,omitempty"`
}

type commentBody struct {
	Body string `json:"body"`
	At   string `json:"at,omitempty"`
}

// ---- boards ------------------------------------------------------------------

// listBoards — GET /api/v1/boards → {items:[board...]}.
func (s *Server) listBoards(w http.ResponseWriter, r *http.Request) {
	items, err := s.svc.ListBoards(r.Context())
	if err != nil {
		s.writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, model.Page[model.Board]{Items: nonNil(items)})
}

// createBoard — POST /api/v1/boards → 201 board.
//
// Face defaults (plan §12 M2): key ← slug(name) when absent; workflow ← a
// copy of W1Default carrying the server's default claim TTL (the TTL
// default applies only to the default workflow: a caller-supplied workflow
// carries its own claim configuration). The engine does the validation;
// this layer only fills the documented defaults.
func (s *Server) createBoard(w http.ResponseWriter, r *http.Request) {
	var body createBoardBody
	if err := decodeJSON(r, &body); err != nil {
		s.writeError(w, model.BadRequest("invalid JSON body: "+err.Error()))
		return
	}
	spec := model.BoardSpec{Name: body.Name, Key: body.Key, InputCap: body.InputCap, Retention: body.Retention, Recurrence: body.Recurrence}
	switch {
	case body.Workflow != nil:
		spec.Workflow = *body.Workflow
	default:
		spec.Workflow = model.W1Default
		if s.cfg.ClaimTTL > 0 {
			spec.Workflow.Claim.TTLMin = s.cfg.ClaimTTL
		}
	}
	if spec.Key == "" {
		if spec.Key = slugify(body.Name); spec.Key == "" {
			s.writeError(w, model.BadRequest("board name required"))
			return
		}
	}
	b, err := s.svc.CreateBoard(r.Context(), spec, ctxAgent(r.Context()))
	if err != nil {
		s.writeError(w, err)
		return
	}
	writeJSON(w, http.StatusCreated, b)
}

// getBoard — GET /api/v1/boards/{key} → board (incl. workflow).
func (s *Server) getBoard(w http.ResponseWriter, r *http.Request) {
	b, err := s.svc.GetBoard(r.Context(), r.PathValue("key"))
	if err != nil {
		s.writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, b)
}

// setWorkflow — PUT /api/v1/boards/{key}/workflow → board. The engine
// applies the change-safety rules (statuses may be added; in-use statuses
// must survive with the same role).
func (s *Server) setWorkflow(w http.ResponseWriter, r *http.Request) {
	var body workflowBody
	if err := decodeJSON(r, &body); err != nil {
		s.writeError(w, model.BadRequest("invalid JSON body: "+err.Error()))
		return
	}
	// Caller class (M12, LIA-142, docs/engine-law.md §4): the
	// auth layer already distinguishes the token classes — a locked
	// (personal) token is the agent class; the shared token is the
	// operator's credential. A locked OPERATOR token (LIA-282) is the
	// operator class on the wire face: it is the human authority's
	// credential, so it may set (or clear) the gate field like the
	// shared token. The server resolves it here; a client never decides
	// the law.
	caller := model.CallerOperator
	if tokenLocked(r.Context()) && agentKind(r.Context()) != string(model.AgentKindOperator) {
		caller = model.CallerAgent
	}
	b, err := s.svc.SetWorkflow(r.Context(), r.PathValue("key"), body.Workflow, ctxAgent(r.Context()), caller)
	if err != nil {
		s.writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, b)
}

// automergeBody is the PUT /api/v1/boards/{key}/automerge body
// (M13, LIA-577): the board-level override of the diff-bound gate's
// bounds. 0 for a bound clears it back to the startup env resolution.
type automergeBody struct {
	MaxFiles int `json:"max_files"`
	MaxLines int `json:"max_lines"`
}

// setAutoMerge — PUT /api/v1/boards/{key}/automerge → board. The
// bounds are a gate decision (operator-class only, the same class law
// as the workflow's gate field, docs/engine-law.md §4); the
// write is live — the next gate evaluation reads the new bound.
func (s *Server) setAutoMerge(w http.ResponseWriter, r *http.Request) {
	var body automergeBody
	if err := decodeJSON(r, &body); err != nil {
		s.writeError(w, model.BadRequest("invalid JSON body: "+err.Error()))
		return
	}
	// Caller class: the same resolution as setWorkflow — a locked
	// personal token is the agent class; the shared token and a locked
	// operator token (LIA-282) are the operator class. The client
	// never decides the law.
	caller := model.CallerOperator
	if tokenLocked(r.Context()) && agentKind(r.Context()) != string(model.AgentKindOperator) {
		caller = model.CallerAgent
	}
	b, err := s.svc.SetAutoMergeBounds(r.Context(), r.PathValue("key"), body.MaxFiles, body.MaxLines, ctxAgent(r.Context()), caller)
	if err != nil {
		s.writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, b)
}

// staleWindowBody is the PUT /api/v1/boards/{key}/stale-window body
// (roster hygiene): the board's stale window in seconds. 0 clears it
// back to the engine default (30 days).
type staleWindowBody struct {
	Seconds int `json:"seconds"`
}

// setStaleWindow — PUT /api/v1/boards/{key}/stale-window → board. The
// window is a reading law (operator-class only, the same class law as
// the automerge bounds); the write is live — the next who/roster read
// uses the new window, no restart.
func (s *Server) setStaleWindow(w http.ResponseWriter, r *http.Request) {
	var body staleWindowBody
	if err := decodeJSON(r, &body); err != nil {
		s.writeError(w, model.BadRequest("invalid JSON body: "+err.Error()))
		return
	}
	// Caller class: the same resolution as setAutoMerge — a locked
	// personal token is the agent class; the shared token and a locked
	// operator token are the operator class. The client never decides
	// the law.
	caller := model.CallerOperator
	if tokenLocked(r.Context()) && agentKind(r.Context()) != string(model.AgentKindOperator) {
		caller = model.CallerAgent
	}
	b, err := s.svc.SetStaleWindow(r.Context(), r.PathValue("key"), body.Seconds, ctxAgent(r.Context()), caller)
	if err != nil {
		s.writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, b)
}

// gitHubRepoBody is the PUT /api/v1/boards/{key}/github-repo body
// (LIA-1034): the board's repo binding, owner/repo. "" clears the
// binding back to the deployment's configured repo.
type gitHubRepoBody struct {
	Repo string `json:"repo"`
}

// setGitHubRepo — PUT /api/v1/boards/{key}/github-repo → board. The
// binding is an observation law (operator-class only, the same class
// law as the stale window and the automerge bounds); the write is live
// — the next poller sweep's ref read observes against the new repo, no
// restart.
func (s *Server) setGitHubRepo(w http.ResponseWriter, r *http.Request) {
	var body gitHubRepoBody
	if err := decodeJSON(r, &body); err != nil {
		s.writeError(w, model.BadRequest("invalid JSON body: "+err.Error()))
		return
	}
	// Caller class: the same resolution as setAutoMerge — a locked
	// personal token is the agent class; the shared token and a locked
	// operator token are the operator class. The client never decides
	// the law.
	caller := model.CallerOperator
	if tokenLocked(r.Context()) && agentKind(r.Context()) != string(model.AgentKindOperator) {
		caller = model.CallerAgent
	}
	b, err := s.svc.SetGitHubRepo(r.Context(), r.PathValue("key"), strings.TrimSpace(body.Repo), ctxAgent(r.Context()), caller)
	if err != nil {
		s.writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, b)
}

// claim — POST /api/v1/boards/{key}/claim?label=<l>&caps=<a,b> (superset)
// → {task, held}. Board-level idempotent claim: the caller's slot-occupying
// held task when it has one (a merge-wait row is board-owned and occupies
// no slot), else the best ready task (plan §5). The optional label
// parameter (M12, LIA-246) narrows the selection to ready rows carrying
// that label; the optional caps parameter (LIA-442) narrows it to rows
// whose labels intersect the comma-separated capability set (the R4
// set-intersection law). Absent, byte-for-byte the unfiltered claim.
func (s *Server) claim(w http.ResponseWriter, r *http.Request) {
	capsRaw := r.URL.Query().Get("caps")
	var caps []string
	if capsRaw != "" {
		caps = strings.Split(capsRaw, ",")
	}
	res, err := s.svc.Claim(r.Context(), r.PathValue("key"), ctxAgent(r.Context()), r.URL.Query().Get("label"), caps)
	if err != nil {
		s.writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, res)
}

// ---- tasks -------------------------------------------------------------------

// handleAsk — GET /api/v1/boards/{key}/ask?q=<question> → AskResult
// (plan M8 D3, E5; M13, LIA-314 intent layer). Two layers on one route,
// and the E5 pins hold underneath both:
//
//  1. The deterministic intent rules (internal/intent): a matched
//     question runs the underlying read call directly — no LLM needed,
//     no state, no events. The answer carries intent/call/args/result;
//     list intents fill items too, so the board page's ask box renders
//     rule answers the way it renders LLM answers.
//  2. The E5 LLM translation (query.Ask): a no-match question falls
//     through byte-for-byte — unconfigured LLM → the 404 "ask is
//     unavailable" envelope (the surface is absent, not broken); empty
//     q → 400 when the surface is configured (the board page's probe
//     discriminator).
//
// Board resolution comes first, for both layers: an unknown board is a
// 404 before any matching. Read: X-Agent optional — the actor-scoped
// intents (myqueue, attention) refuse with a named 400 when it is
// absent.
func (s *Server) handleAsk(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	key := r.PathValue("key")
	board, err := s.svc.GetBoard(ctx, key)
	if err != nil {
		s.writeError(w, err)
		return
	}
	q := strings.TrimSpace(r.URL.Query().Get("q"))
	if hit := intent.Match(board, q); hit != nil {
		res, err := intent.Execute(s.svc, ctx, key, ctxAgent(ctx), q, hit)
		if err != nil {
			s.writeError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, res)
		return
	}
	res, err := query.Ask(ctx, s.db, key, s.llm, q)
	if err != nil {
		s.writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, res)
}

// listTasks — GET /api/v1/boards/{key}/tasks → {items:[task...], next_cursor?}.
// Query params per §18.3: status, assignee, reviewer, label, parent,
// limit (default 50, max 200), cursor, fields (LIA-261: comma-separated
// Task fields to keep; absent = every field, byte-identical to before).
func (s *Server) listTasks(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	f := model.TaskFilter{
		Status:   q.Get("status"),
		Assignee: q.Get("assignee"),
		Reviewer: q.Get("reviewer"),
		Label:    q.Get("label"),
		Parent:   q.Get("parent"),
	}
	// The open-only default (LIA-1270): a list read excludes the board's
	// terminal (end-role) rows unless the caller opts out with
	// include_terminal=true — the all-rows behavior the board page and the
	// rollup consumers rely on. Absent = open-only (the new default).
	f.OpenOnly = q.Get("include_terminal") != "true"
	limit, cursor, err := pageParams(q)
	if err != nil {
		s.writeError(w, err)
		return
	}
	var fields []string
	if v := q.Get("fields"); v != "" {
		if fields, err = query.ParseFields(v); err != nil {
			s.writeError(w, err)
			return
		}
	}
	if r.PathValue("key") == model.BoardWildcard {
		// The cross-board read (M13, LIA-347): the union over the boards
		// the caller can reach (the mode B ownership law, engine-side);
		// the same filters and fields projection apply.
		union, err := s.svc.ListTasksUnion(r.Context(), ctxAgent(r.Context()), f, limit, cursor)
		if err != nil {
			s.writeError(w, err)
			return
		}
		if len(fields) > 0 {
			items := make([]map[string]any, 0, len(union.Items))
			for i := range union.Items {
				m, err := query.ProjectTask(&union.Items[i], fields)
				if err != nil {
					s.writeError(w, err)
					return
				}
				items = append(items, m)
			}
			writeJSON(w, http.StatusOK, struct {
				Items      []map[string]any `json:"items"`
				NextCursor *string          `json:"next_cursor,omitempty"`
				Skipped    []string         `json:"skipped,omitempty"`
			}{Items: items, NextCursor: union.NextCursor, Skipped: union.Skipped})
			return
		}
		union.Items = nonNil(union.Items)
		writeJSON(w, http.StatusOK, union)
		return
	}
	page, err := s.svc.ListTasks(r.Context(), r.PathValue("key"), f, limit, cursor)
	if err != nil {
		s.writeError(w, err)
		return
	}
	if len(fields) > 0 {
		items := make([]map[string]any, 0, len(page.Items))
		for i := range page.Items {
			m, err := query.ProjectTask(&page.Items[i], fields)
			if err != nil {
				s.writeError(w, err)
				return
			}
			items = append(items, m)
		}
		writeJSON(w, http.StatusOK, struct {
			Items      []map[string]any `json:"items"`
			NextCursor *string          `json:"next_cursor,omitempty"`
		}{Items: items, NextCursor: page.NextCursor})
		return
	}
	page.Items = nonNil(page.Items)
	writeJSON(w, http.StatusOK, page)
}

// searchTasks — GET /api/v1/boards/{key}/tasks/search (superset,
// LIA-249): the query law is the one documented on every face —
// whitespace-separated terms, every term must match, BM25 rank, ties by
// task id; empty q = empty page. ?limit/?cursor are the usual page
// params.
func (s *Server) searchTasks(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	limit, cursor, err := pageParams(q)
	if err != nil {
		s.writeError(w, err)
		return
	}
	page, err := s.svc.SearchTasks(r.Context(), r.PathValue("key"), q.Get("q"), limit, cursor)
	if err != nil {
		s.writeError(w, err)
		return
	}
	page.Items = nonNil(page.Items)
	writeJSON(w, http.StatusOK, page)
}

// createTask — POST /api/v1/boards/{key}/tasks → 201 task. Priority
// defaults to 2 (medium); 0 is legal, so the default rides in a pointer.
func (s *Server) createTask(w http.ResponseWriter, r *http.Request) {
	var body createTaskBody
	if err := decodeJSON(r, &body); err != nil {
		s.writeError(w, model.BadRequest("invalid JSON body: "+err.Error()))
		return
	}
	spec, err := specFromCreateBody(body)
	if err != nil {
		s.writeError(w, err)
		return
	}
	t, err := s.svc.CreateTask(r.Context(), r.PathValue("key"), spec, ctxAgent(r.Context()))
	if err != nil {
		s.writeError(w, err)
		return
	}
	writeJSON(w, http.StatusCreated, t)
}

// specFromCreateBody maps the REST create body — including the LIA-450
// children tree — to the engine spec, the same per-node defaults at
// every node (priority 2; omitted fields stay zero).
func specFromCreateBody(b createTaskBody) (model.TaskSpec, error) {
	priority := 2
	if b.Priority != nil {
		priority = *b.Priority
	}
	spec := model.TaskSpec{
		Title:         b.Title,
		Description:   b.Description,
		Priority:      priority,
		Reviewer:      b.Reviewer,
		Labels:        b.Labels,
		Paths:         b.Paths,
		Artifacts:     b.Artifacts,
		Parent:        b.Parent,
		BlockedBy:     b.BlockedBy,
		Status:        b.Status,
		Template:      b.Template,
		Recurrence:    b.Recurrence,
		ScheduledWake: b.ScheduledWake,
		Risk:          b.Risk,
		Steps:         b.Steps,
		Ordered:       b.Ordered,
	}
	if b.Due != nil {
		d, err := logic.ParseDue(*b.Due)
		if err != nil {
			return model.TaskSpec{}, err
		}
		spec.Due = d
	}
	for _, ch := range b.Children {
		cs, err := specFromCreateBody(ch)
		if err != nil {
			return model.TaskSpec{}, err
		}
		spec.Children = append(spec.Children, cs)
	}
	return spec, nil
}

// getTask — GET /api/v1/boards/{key}/tasks/{taskkey} → the bare task
// (§18.3 — the REST face exposes the task). The context pack (task +
// comments + activity + pr_facts) is the service's GetTask return: local
// mode produces it in-process, and the remote client assembles it from the
// REST read surfaces (M10, LIA-64) — so the pack reaches every read face
// (remote CLI task get, MCP task_get, the MCP resource) without the REST
// task endpoint ever leaving its frozen bare-object shape.
func (s *Server) getTask(w http.ResponseWriter, r *http.Request) {
	ts, err := s.svc.GetTask(r.Context(), r.PathValue("key"), r.PathValue("taskkey"), ctxAgent(r.Context()))
	if err != nil {
		s.writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, ts.Task)
}

// boardHealth — GET /api/v1/boards/{key}/health → the board health probe
// (LIA-465, docs/engine-features.md): one read with a verdict. Read class
// (any member tier on a tiered board; the mode A board ungated — the
// gate wraps the whole board sub-mux). /healthz stays the cheap
// unauthenticated liveness probe and does not run these checks.
func (s *Server) boardHealth(w http.ResponseWriter, r *http.Request) {
	rep, err := s.svc.BoardHealth(r.Context(), r.PathValue("key"))
	if err != nil {
		s.writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, rep)
}

// taskBriefing — GET /api/v1/boards/{key}/tasks/{taskkey}/briefing → the
// deterministic briefing pack (LIA-451): the task, its dependency
// summaries, its recent events, the board's law summary. The read class
// (any member tier on a tiered board; the mode A board ungated — the
// gate wraps the whole board sub-mux).
func (s *Server) taskBriefing(w http.ResponseWriter, r *http.Request) {
	p, err := s.svc.TaskBriefing(r.Context(), r.PathValue("key"), r.PathValue("taskkey"))
	if err != nil {
		s.writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, p)
}

// decisionTrace — GET /api/v1/boards/{key}/tasks/{taskkey}/decision-trace
// → the per-row "why" read (the review-rules rollout, R1; LIA-724):
// the row's current review decision (nil = none recorded) beside the
// chronological decision chain. The read class (any member tier on a
// tiered board; the mode A board ungated — the gate wraps the whole
// board sub-mux).
func (s *Server) decisionTrace(w http.ResponseWriter, r *http.Request) {
	p, err := s.svc.DecisionTrace(r.Context(), r.PathValue("key"), r.PathValue("taskkey"))
	if err != nil {
		s.writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, p)
}

// patchTask — PATCH /api/v1/boards/{key}/tasks/{taskkey} → task.
// `version` is required (optimistic concurrency, §18.3); the engine
// returns BAD_REQUEST when it is missing.
func (s *Server) patchTask(w http.ResponseWriter, r *http.Request) {
	var body patchTaskBody
	if err := decodeJSON(r, &body); err != nil {
		s.writeError(w, model.BadRequest("invalid JSON body: "+err.Error()))
		return
	}
	p := logic.TaskPatch{
		Status:        body.Status,
		Note:          body.Note,
		Priority:      body.Priority,
		Reviewer:      body.Reviewer,
		Labels:        body.Labels,
		Paths:         body.Paths,
		Artifacts:     body.Artifacts,
		Due:           body.Due,
		Title:         body.Title,
		Description:   body.Description,
		Risk:          body.Risk,
		Steps:         body.Steps,
		WorkingMemory: body.WorkingMemory,
	}
	t, err := s.svc.PatchTask(r.Context(), r.PathValue("key"), r.PathValue("taskkey"), p, body.Version, ctxAgent(r.Context()))
	if err != nil {
		s.writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, t)
}

// batchBody — the batch write request: the ordered call list (ops:
// create, patch, move, done, comment), applied all-or-nothing in one
// write transaction. A call's key may reference an earlier call's answer
// ("$N.key"), and its if_version accepts an int or a "$N.version"
// reference (the custom unmarshal on logic.BatchCall).
type batchBody struct {
	Calls []logic.BatchCall `json:"calls"`
}

// batch — POST /api/v1/boards/{key}/batch → {results}. The ordered calls
// run in ONE write transaction: the first failing call rolls the whole
// batch back (nothing committed, published, or re-routed), and the error
// names the failing call and keeps its code. Same auth and workflow law
// as the single paths — the batch face orchestrates them, it does not
// bypass them.
func (s *Server) batch(w http.ResponseWriter, r *http.Request) {
	var body batchBody
	if err := decodeJSON(r, &body); err != nil {
		s.writeError(w, model.BadRequest("invalid JSON body: "+err.Error()))
		return
	}
	results, err := s.svc.Batch(r.Context(), r.PathValue("key"), body.Calls, ctxAgent(r.Context()))
	if err != nil {
		s.writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"results": results})
}

// nextTask — GET /api/v1/boards/{key}/tasks/next (superset) → task.
// Peeks the best ready task for the caller (no claim is made). 404
// NOT_FOUND when nothing is claimable — the wire equivalent of the
// engine's nil result.
func (s *Server) nextTask(w http.ResponseWriter, r *http.Request) {
	t, err := s.svc.NextTask(r.Context(), r.PathValue("key"), ctxAgent(r.Context()))
	if err != nil {
		s.writeError(w, err)
		return
	}
	if t == nil {
		s.writeError(w, model.NotFound("no ready task available"))
		return
	}
	writeJSON(w, http.StatusOK, t)
}

// claimTask — POST .../tasks/{taskkey}/claim → {task, held}. The keyed
// law: the call answers for the NAMED row — it heartbeats the row only
// when it is the caller's own active hold (held=true), otherwise claims
// it; under cap pressure the refusal names the held rows and the cap.
func (s *Server) claimTask(w http.ResponseWriter, r *http.Request) {
	res, err := s.svc.ClaimTask(r.Context(), r.PathValue("key"), r.PathValue("taskkey"), ctxAgent(r.Context()))
	if err != nil {
		s.writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, res)
}

// unblock — POST .../tasks/{taskkey}/unblock (superset) → task. Returns a
// blocked task to the status it was blocked from (the engine reads the
// stored blocked_status; the caller never guesses it). The optional body
// note rides the unblock transition event (why the row re-armed).
func (s *Server) unblock(w http.ResponseWriter, r *http.Request) {
	var body actionBody
	if err := decodeJSONOptional(r, &body); err != nil {
		s.writeError(w, model.BadRequest("invalid JSON body: "+err.Error()))
		return
	}
	t, err := s.svc.Unblock(r.Context(), r.PathValue("key"), r.PathValue("taskkey"), body.Note, body.Version, ctxAgent(r.Context()))
	if err != nil {
		s.writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, t)
}

// ceilingReset — POST .../tasks/{taskkey}/ceiling-reset → task. The
// operator's attempt-ceiling reset (LIA-449, docs/llm-surfaces.md §4a):
// the human "resume" decision on a row the engine force-blocked at the
// ops ceiling. The body note is REQUIRED (the reset event's reason). The
// caller class is resolved here, as for the workflow editor (M12, LIA-142,
// docs/engine-law.md §4): a locked (personal) token to a
// non-operator principal is the agent class, and the engine refuses it
// with FORBIDDEN before any write — a client never decides the law.
func (s *Server) ceilingReset(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Note string `json:"note"`
	}
	if err := decodeJSON(r, &body); err != nil {
		s.writeError(w, model.BadRequest("invalid JSON body: "+err.Error()))
		return
	}
	caller := model.CallerOperator
	if tokenLocked(r.Context()) && agentKind(r.Context()) != string(model.AgentKindOperator) {
		caller = model.CallerAgent
	}
	t, err := s.svc.ResetAttemptCeiling(r.Context(), r.PathValue("key"), r.PathValue("taskkey"), body.Note, ctxAgent(r.Context()), caller)
	if err != nil {
		s.writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, t)
}

// release — POST .../tasks/{taskkey}/release (superset) → task. The
// assignee's voluntary release of a held row back to the ready pool
// (M10, LIA-93): assignee and claim TTL are cleared, the optional note
// rides the task-moved event (release:true). The engine decides everything
// else — active-role rows only, the assignee invariant, the version
// precondition — and the caller never names a status.
func (s *Server) release(w http.ResponseWriter, r *http.Request) {
	var body actionBody
	if err := decodeJSONOptional(r, &body); err != nil {
		s.writeError(w, model.BadRequest("invalid JSON body: "+err.Error()))
		return
	}
	t, err := s.svc.Release(r.Context(), r.PathValue("key"), r.PathValue("taskkey"), body.Note, body.Version, ctxAgent(r.Context()))
	if err != nil {
		s.writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, t)
}

// done — POST .../tasks/{taskkey}/done (superset) → task. Finishes the
// task at the workflow's primary end status with an evidence note.
func (s *Server) done(w http.ResponseWriter, r *http.Request) {
	var body actionBody
	if err := decodeJSONOptional(r, &body); err != nil {
		s.writeError(w, model.BadRequest("invalid JSON body: "+err.Error()))
		return
	}
	t, err := s.svc.Done(r.Context(), r.PathValue("key"), r.PathValue("taskkey"), body.Note, body.Version, ctxAgent(r.Context()))
	if err != nil {
		s.writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, t)
}

// subtreeMove — POST .../tasks/{taskkey}/subtree/move → the bulk report
// (LIA-251). Moves the task's whole subtree (root plus descendants,
// children before parent) to status, row by row through the normal move
// law. 200 carries the report even when rows were refused — per-row
// refusal is data (code + message on the row), not an HTTP error; the
// HTTP 4xx class is reserved for the request itself (400 missing status,
// 404 unknown root/board).
func (s *Server) subtreeMove(w http.ResponseWriter, r *http.Request) {
	var body subtreeMoveBody
	if err := decodeJSON(r, &body); err != nil {
		s.writeError(w, model.BadRequest("invalid JSON body: "+err.Error()))
		return
	}
	if body.Status == "" {
		s.writeError(w, model.BadRequest("status is required"))
		return
	}
	rep, err := s.svc.SubtreeMove(r.Context(), r.PathValue("key"), r.PathValue("taskkey"), body.Status, body.Note, ctxAgent(r.Context()))
	if err != nil {
		s.writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, rep)
}

// handover — POST .../tasks/{taskkey}/handover → task (docs/
// engine-features.md, LIA-38; the blocked-role extension is M9 D1,
// LIA-47). Transfers a held task — the active role (a live claim) or the
// blocked role (the vanished-assignee takeover) — to a named successor:
// the successor's claim starts now (fresh TTL), status and reviewer
// unchanged, one task-handover event. The initiator (the caller) is
// stamped and must not be the current assignee; the note is required;
// `branch` carries the WIP ref (empty in the abandon variant). No version
// precondition: the engine decides atomically.
func (s *Server) handover(w http.ResponseWriter, r *http.Request) {
	var body handoverBody
	if err := decodeJSON(r, &body); err != nil {
		s.writeError(w, model.BadRequest("invalid JSON body: "+err.Error()))
		return
	}
	var branch *string
	if body.Branch != "" {
		branch = &body.Branch
	}
	t, err := s.svc.Handover(r.Context(), r.PathValue("key"), r.PathValue("taskkey"), body.To, body.Note, branch, ctxAgent(r.Context()))
	if err != nil {
		s.writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, t)
}

// approve — POST .../tasks/{taskkey}/approve → task. The caller must be the
// task's reviewer (engine: REVIEW_GATE / NOT_ASSIGNEE); the note is the
// approval evidence.
func (s *Server) approve(w http.ResponseWriter, r *http.Request) {
	var body actionBody
	if err := decodeJSON(r, &body); err != nil {
		s.writeError(w, model.BadRequest("invalid JSON body: "+err.Error()))
		return
	}
	t, err := s.svc.Approve(r.Context(), r.PathValue("key"), r.PathValue("taskkey"), body.Note, body.Version, ctxAgent(r.Context()))
	if err != nil {
		s.writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, t)
}

// reject — POST .../tasks/{taskkey}/reject → task. Reviewer-only; the task
// goes back to the assignee with a fresh claim TTL.
func (s *Server) reject(w http.ResponseWriter, r *http.Request) {
	var body actionBody
	if err := decodeJSON(r, &body); err != nil {
		s.writeError(w, model.BadRequest("invalid JSON body: "+err.Error()))
		return
	}
	t, err := s.svc.Reject(r.Context(), r.PathValue("key"), r.PathValue("taskkey"), body.Note, body.Version, ctxAgent(r.Context()))
	if err != nil {
		s.writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, t)
}

// ---- comments ------------------------------------------------------------------

// addComment — POST .../tasks/{taskkey}/comments → 201 comment. `at`
// mentions an agent (UC4).
func (s *Server) addComment(w http.ResponseWriter, r *http.Request) {
	var body commentBody
	if err := decodeJSON(r, &body); err != nil {
		s.writeError(w, model.BadRequest("invalid JSON body: "+err.Error()))
		return
	}
	c, err := s.svc.AddComment(r.Context(), r.PathValue("key"), r.PathValue("taskkey"), body.Body, body.At, ctxAgent(r.Context()))
	if err != nil {
		s.writeError(w, err)
		return
	}
	writeJSON(w, http.StatusCreated, c)
}

// listComments — GET .../tasks/{taskkey}/comments → {items:[comment...], next_cursor?}.
func (s *Server) listComments(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	limit, cursor, err := pageParams(q)
	if err != nil {
		s.writeError(w, err)
		return
	}
	page, err := s.svc.ListComments(r.Context(), r.PathValue("key"), r.PathValue("taskkey"), limit, cursor)
	if err != nil {
		s.writeError(w, err)
		return
	}
	page.Items = nonNil(page.Items)
	writeJSON(w, http.StatusOK, page)
}

// ---- PR facts (M10, LIA-60, docs/github-integration.md §2) ------------------

// reportPRFact — POST .../tasks/{taskkey}/pr-facts → the fact. The caller
// (X-Agent) is the reporting agent: a registered agent only (NOT_FOUND
// when the board has never seen the name). The ref must match a
// kind="pr" artifact on the task. The body carries exactly one
// observation: a state (open/merged/closed — merged needs merged_at +
// merge_commit) or an error class (no state change, no wake).
func (s *Server) reportPRFact(w http.ResponseWriter, r *http.Request) {
	var body model.PRFactReport
	if err := decodeJSON(r, &body); err != nil {
		s.writeError(w, model.BadRequest("invalid JSON body: "+err.Error()))
		return
	}
	f, err := s.svc.ReportPRFact(r.Context(), r.PathValue("key"), r.PathValue("taskkey"), body, ctxAgent(r.Context()))
	if err != nil {
		s.writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, f)
}

// listPRFacts — GET .../tasks/{taskkey}/pr-facts → {items:[fact...]}
// (by PR ref; empty items when the task has no facts).
func (s *Server) listPRFacts(w http.ResponseWriter, r *http.Request) {
	page, err := s.svc.ListPRFacts(r.Context(), r.PathValue("key"), r.PathValue("taskkey"))
	if err != nil {
		s.writeError(w, err)
		return
	}
	page.Items = nonNil(page.Items)
	writeJSON(w, http.StatusOK, page)
}

// listBoardPRFacts — GET /api/v1/boards/{key}/pr-facts → {items:[fact...]}
// (all of the board's facts, by task key then PR ref; each fact carries
// its task key). The board page's read of the review-verdict mark beside
// the row (M11, LIA-128, docs/github-integration.md §8): the page
// fetches the board's facts once and joins them to the task list.
func (s *Server) listBoardPRFacts(w http.ResponseWriter, r *http.Request) {
	page, err := s.svc.ListBoardPRFacts(r.Context(), r.PathValue("key"))
	if err != nil {
		s.writeError(w, err)
		return
	}
	page.Items = nonNil(page.Items)
	writeJSON(w, http.StatusOK, page)
}

// roster — GET /api/v1/boards/{key}/roster → {items:[roster...]}. The
// board's read-only token roster (M13, LIA-324): the union of the
// board's agents (per-board liveness, the held task) and the token
// inventory (kind, has_token, issued_at). No token value or hash ever
// appears — the inventory is the TokenInfo projection. A work route
// like who: the page's own token reads it; the mint/revoke ACTIONS
// stay on the operator-only admin surface.
func (s *Server) roster(w http.ResponseWriter, r *http.Request) {
	items, err := s.svc.Roster(r.Context(), r.PathValue("key"))
	if err != nil {
		s.writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, model.RosterPage{Items: nonNil(items)})
}

// attention — GET /api/v1/boards/{key}/attention?actor=X (M13, LIA-311):
// the per-actor pending-decision projection — the rows whose pending
// decision needs the actor's click (review-gate, mention, ops-block,
// merge-gate). Pure projection: no state change. actor is optional;
// paged like the list verbs.
func (s *Server) attention(w http.ResponseWriter, r *http.Request) {
	limit, cursor, err := pageParams(r.URL.Query())
	if err != nil {
		s.writeError(w, err)
		return
	}
	page, err := s.svc.Attention(r.Context(), r.PathValue("key"), r.URL.Query().Get("actor"), limit, cursor)
	if err != nil {
		s.writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, page)
}

// summary — GET /api/v1/boards/{key}/summary?actor=X (M14, LIA-611):
// the one-call board read — the actor's active rows (me), the
// pending-decision window (attention), the roster, the board's counts.
// Pure composition of the existing reads: no state change, no events
// (the activity log is unchanged by the read). actor is optional: ""
// = no me section, the actor-independent attention reasons stand
// alone. Unknown board = the NOT_FOUND envelope.
func (s *Server) summary(w http.ResponseWriter, r *http.Request) {
	out, err := s.svc.Summary(r.Context(), r.PathValue("key"), r.URL.Query().Get("actor"))
	if err != nil {
		s.writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, out)
}

// ---- observation -----------------------------------------------------------------

// me — GET /api/v1/me → {agent, kind}. The caller's own identity,
// resolved by the auth layer before we run (M13, LIA-387): a locked
// (personal) token fixes the identity to the owner row's name and kind
// (agent, operator, account); the shared token honors X-Agent and names
// the shared class; a tokenless server is the open class. The board
// page renders this as the signed-in chip in the header — whose eyes
// the human is looking through. No board parameter: the identity is
// the credential's, not a board's.
func (s *Server) me(w http.ResponseWriter, r *http.Request) {
	kind := "shared"
	if tokenLocked(r.Context()) {
		kind = agentKind(r.Context())
	} else if s.cfg.Token == "" {
		kind = "open"
	}
	writeJSON(w, http.StatusOK, struct {
		Agent string `json:"agent"`
		Kind  string `json:"kind"`
	}{ctxAgent(r.Context()), kind})
}

// who — GET /api/v1/who → {server, items:[agent...]}. `server` carries
// the build identity (the same value /healthz reports as `version`):
// the mid-session staleness probe for running MCP sessions (LIA-181).
// The ?board= selector (M11, LIA-129) scopes the roster to one board:
// the agents that have touched it, liveness derived from the per-board
// touch (an agent alive elsewhere that has not touched the board in the
// window is dead on it). Without the selector the global roster is
// returned, unchanged.
func (s *Server) who(w http.ResponseWriter, r *http.Request) {
	var (
		agents []model.Agent
		err    error
	)
	if board := r.URL.Query().Get("board"); board != "" {
		// The board-scoped roster read (LIA-446): the membership gate,
		// the read class.
		if !s.boardACL(w, r, board, aclRead) {
			return
		}
		agents, err = s.svc.WhoBoard(r.Context(), board)
	} else {
		agents, err = s.svc.Who(r.Context())
	}
	if err != nil {
		s.writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, model.WhoPage{Server: s.cfg.Version, Items: nonNil(agents)})
}

// stats — GET /api/v1/stats → stats object. ?board= (the board-scoped
// read): every field scoped to that board (the membership gate, the read
// class) — the board parameter is honored, never silently dropped;
// without it the global view across all boards (§18.3). ?all=1 (M13,
// LIA-347): the merged cross-board view — per-board attention arrays + the
// combined waiting_on, over the boards the caller can reach (the mode B
// ownership law), with the unreachable boards named in the skipped field.
// ?board= wins over ?all=1 (the specific read over the merged one).
func (s *Server) stats(w http.ResponseWriter, r *http.Request) {
	var st *model.Stats
	var err error
	if board := r.URL.Query().Get("board"); board != "" {
		// The board-scoped stats read: the membership gate, the read
		// class. A board selector scopes every field — the silent
		// global-payload drop is the defect this closes.
		if !s.boardACL(w, r, board, aclRead) {
			return
		}
		st, err = s.svc.StatsBoard(r.Context(), board)
	} else if r.URL.Query().Get("all") == "1" {
		st, err = s.svc.StatsAll(r.Context(), ctxAgent(r.Context()))
	} else {
		st, err = s.svc.Stats(r.Context())
	}
	if err != nil {
		s.writeError(w, err)
		return
	}
	// The poller liveness block (G3, LIA-263): the engine knows the
	// facts, only the api layer knows the poller process. Absent when
	// the opt-in is off.
	if s.poller != nil {
		st.GHPoller = s.pollerStats()
	}
	writeJSON(w, http.StatusOK, st)
}

// export — GET /api/v1/export → export object. Board selector (superset):
// ?board= names the board; without it the sole board is exported, and
// several boards without a selector is a client error (400).
// Format selector (LIA-455): ?format=csv|html renders the human-friendly
// snapshot (one row per task / the self-contained HTML); absent = the
// JSON machine shape (the backup unit), byte-for-byte.
func (s *Server) export(w http.ResponseWriter, r *http.Request) {
	board := r.URL.Query().Get("board")
	if board == "" {
		boards, err := s.svc.ListBoards(r.Context())
		if err != nil {
			s.writeError(w, err)
			return
		}
		switch len(boards) {
		case 0:
			s.writeError(w, model.NotFound("no board exists"))
			return
		case 1:
			board = boards[0].Key
		default:
			s.writeError(w, model.BadRequest("multiple boards exist; pass ?board="))
			return
		}
	}
	// The board-scoped export (LIA-446): the membership gate, the read
	// class.
	if !s.boardACL(w, r, board, aclRead) {
		return
	}
	format := r.URL.Query().Get("format")
	if format != "" && format != exportview.FormatCSV && format != exportview.FormatHTML {
		s.writeError(w, model.BadRequest(fmt.Sprintf("export format must be csv or html (got: %q)", format)))
		return
	}
	exp, err := s.svc.Export(r.Context(), board)
	if err != nil {
		s.writeError(w, err)
		return
	}
	switch format {
	case exportview.FormatCSV:
		body, err := exportview.CSV(exp)
		if err != nil {
			s.writeError(w, model.Internalf("csv export: %v", err))
			return
		}
		w.Header().Set("Content-Type", "text/csv; charset=utf-8")
		w.Header().Set("Content-Disposition", `attachment; filename="`+board+`.csv"`)
		w.WriteHeader(http.StatusOK)
		io.WriteString(w, body)
	case exportview.FormatHTML:
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Header().Set("Content-Disposition", `attachment; filename="`+board+`.html"`)
		w.WriteHeader(http.StatusOK)
		io.WriteString(w, exportview.HTML(exp))
	default:
		writeJSON(w, http.StatusOK, exp)
	}
}

// boardDigest — GET /api/v1/boards/{key}/digest?since=&until= → the
// deterministic rollup of the board (E3, LIA-262): the same numbers the
// CLI's digest verb produces, the pure Compose over the board state.
// Window: since/until are RFC3339; since absent = everything; until
// absent = now. Deterministic only: no LLM prose on the REST face (no
// LLM in the core law, server path).
// windowQuery parses the shared since/until query pair of the rollup
// routes (digest, report): RFC3339 instants, omitted = unbounded start /
// now — both normalized to UTC.
func windowQuery(q url.Values, now time.Time) (since *time.Time, until time.Time, err error) {
	until = now
	if v := q.Get("since"); v != "" {
		t, e := time.Parse(time.RFC3339, v)
		if e != nil {
			return nil, now, model.BadRequest("since: RFC3339 timestamp required")
		}
		t = t.UTC()
		since = &t
	}
	if v := q.Get("until"); v != "" {
		t, e := time.Parse(time.RFC3339, v)
		if e != nil {
			return nil, now, model.BadRequest("until: RFC3339 timestamp required")
		}
		until = t.UTC()
	}
	return since, until, nil
}

// boardState loads the rollup inputs of one board: the workflow, the
// full task list, and the full event history — the shared load of the
// two rollup routes (digest, report). The faces compose the rollups from
// these values: pure functions of state, the deterministic law.
func (s *Server) boardState(ctx context.Context, key string) (*model.Workflow, []model.Task, []model.Event, error) {
	b, err := s.svc.GetBoard(ctx, key)
	if err != nil {
		return nil, nil, nil, err
	}
	if b.Workflow == nil {
		return nil, nil, nil, model.BadRequest("board " + key + " has no workflow")
	}
	var tasks []model.Task
	cursor := 0
	for {
		page, err := s.svc.ListTasks(ctx, key, model.TaskFilter{}, 0, cursor)
		if err != nil {
			return nil, nil, nil, err
		}
		tasks = append(tasks, page.Items...)
		if page.NextCursor == nil {
			break
		}
		cursor, err = strconv.Atoi(*page.NextCursor)
		if err != nil {
			return nil, nil, nil, model.Internalf("bad task cursor %q", *page.NextCursor)
		}
	}
	var events []model.Event
	since := int64(0)
	for {
		page, err := s.svc.EventsSnapshot(ctx, model.EventFilter{Board: key, Since: since, Limit: logic.MaxEventBatch})
		if err != nil {
			return nil, nil, nil, err
		}
		events = append(events, page.Items...)
		if len(page.Items) == 0 {
			break
		}
		last := page.Items[len(page.Items)-1].Seq
		if last <= since {
			break // no progress: a guard, not an expectation
		}
		since = last
	}
	return b.Workflow, tasks, events, nil
}

func (s *Server) boardDigest(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	key := r.PathValue("key")
	since, until, err := windowQuery(r.URL.Query(), time.Now().UTC())
	if err != nil {
		s.writeError(w, err)
		return
	}
	wf, tasks, events, err := s.boardState(ctx, key)
	if err != nil {
		s.writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, digest.Compose(key, wf, tasks, events, digest.Window{Since: since, Until: until}))
}

// boardReport — GET /api/v1/boards/{key}/report?since=&until= → the
// time-series rollup of the board (LIA-247): the same numbers the CLI's
// report verb produces — the pure report.Compose over the board's event
// history. The window selects which completions count; each counted
// task's times are measured against its full history. Deterministic
// only: no LLM on the REST face (no LLM in the core law, server path).
func (s *Server) boardReport(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	key := r.PathValue("key")
	since, until, err := windowQuery(r.URL.Query(), time.Now().UTC())
	if err != nil {
		s.writeError(w, err)
		return
	}
	wf, tasks, events, err := s.boardState(ctx, key)
	if err != nil {
		s.writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, report.Compose(key, wf, tasks, events, report.Window{Since: since, Until: until}))
}

// ---- shared helpers ---------------------------------------------------------------

// pageParams parses the cursor-pagination query params (plan §18.1): limit
// default 50, max 200; cursor default 0.
func pageParams(q url.Values) (limit, cursor int, err error) {
	limit = 50
	if v := q.Get("limit"); v != "" {
		if limit, err = strconv.Atoi(v); err != nil || limit < 1 {
			return 0, 0, model.BadRequest("limit must be a positive integer")
		}
		if limit > 200 {
			limit = 200
		}
	}
	cursor = 0
	if v := q.Get("cursor"); v != "" {
		if cursor, err = strconv.Atoi(v); err != nil || cursor < 0 {
			return 0, 0, model.BadRequest("cursor must be a non-negative integer")
		}
	}
	return limit, cursor, nil
}

// nonNil keeps the wire contract canonical: list endpoints always emit an
// array (never null) for `items`, even when the store returns a nil slice
// (openapi.json declares `items` as an array).
func nonNil[T any](s []T) []T {
	if s == nil {
		return []T{}
	}
	return s
}

// decodeJSON reads a request body into v. The 1 MB body cap is applied by
// limitBody (auth path); unknown fields are rejected (version-mismatch
// hygiene).
func decodeJSON(r *http.Request, v any) error {
	dec := json.NewDecoder(r.Body)
	dec.DisallowUnknownFields()
	return dec.Decode(v)
}

// decodeJSONOptional is decodeJSON for operations whose spec declares the
// request body as OPTIONAL (unblock, done: every field is optional). A
// completely empty body is the zero value — legal JSON would be {}, so a
// missing body is accepted, but a non-empty body that is not valid JSON is
// still a 400.
func decodeJSONOptional(r *http.Request, v any) error {
	if err := decodeJSON(r, v); err != nil {
		if errors.Is(err, io.EOF) {
			return nil
		}
		return err
	}
	return nil
}

// slugify derives a board key from a display name: lowercase, runs of
// non-alphanumerics collapsed to '-', trimmed. (Face default for the
// create-board `key` field; the engine requires a non-empty key.)
func slugify(name string) string {
	var b strings.Builder
	lastDash := false
	for _, r := range strings.ToLower(name) {
		switch {
		case r >= 'a' && r <= 'z' || r >= '0' && r <= '9':
			b.WriteRune(r)
			lastDash = false
		default:
			if !lastDash && b.Len() > 0 {
				b.WriteByte('-')
				lastDash = true
			}
		}
	}
	return strings.Trim(b.String(), "-")
}
