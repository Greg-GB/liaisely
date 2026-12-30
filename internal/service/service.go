// SPDX-License-Identifier: AGPL-3.0-only

// Package service is the transport-neutral contract the CLI (and, later,
// the MCP tools) drive. One interface, two implementations:
//
//   - Core (this package): the engine in-process — local CLI mode, the
//     stdio MCP host, and the A2A executor all use it directly.
//   - Remote (internal/api, M2): a REST client over LIAISELY_URL — remote
//     CLI mode.
//
// The interface speaks in canonical model types only, so a switch from
// local to remote changes no caller code.
package service

import (
	"context"
	"strconv"
	"time"

	"github.com/Greg-GB/liaisely/internal/briefing"
	"github.com/Greg-GB/liaisely/internal/logic"
	"github.com/Greg-GB/liaisely/internal/model"
	"github.com/Greg-GB/liaisely/internal/summary"
	"github.com/Greg-GB/liaisely/internal/why"
)

// briefingNoteWindow is the Related work section's candidate window
// (docs/engine-features.md, LIA-748 PR 2): the board's notes from the
// last 30 days. The window is the service's read — the composer stays
// pure (it never sees a clock).
const briefingNoteWindow = 30 * 24 * time.Hour

// Service is the board surface. Every method takes the caller's identity
// (actor) explicitly: local mode passes LIAISELY_AGENT, remote mode the
// X-Agent header value — same rule either way.
type Service interface {
	// ---- identity / observation
	Who(ctx context.Context) ([]model.Agent, error)
	// WhoBoard is the board-scoped roster (M11, LIA-129): the agents that
	// have touched board, liveness derived from the per-board touch. The
	// dispatcher's cross-board refusal reads it (R4 wakes one board's live
	// agents only).
	WhoBoard(ctx context.Context, board string) ([]model.Agent, error)
	// WhoPage is the roster WITH the server's build identity (the who
	// face's Server field). On a remote bridge the Server field is the
	// SERVER's identity (its /who response answers it), never the bridge's
	// own — the tool description promises the server's identity, and a
	// bridge reporting its own build would mislead every LIA-181 comparison
	// (LIA-1065). board "" is the global roster. An embedded
	// implementation leaves Server empty: the local build stamp is the
	// caller's to fill (the mcp handler falls back to its own version).
	WhoPage(ctx context.Context, board string) (model.WhoPage, error)
	// BoardHealth is the board health probe (LIA-465,
	// docs/engine-features.md): one read with a verdict (healthy |
	// degraded) and the five per-check details. Read-only.
	BoardHealth(ctx context.Context, board string) (*model.HealthReport, error)
	// Roster is the board's read-only token roster (M13, LIA-324): the
	// union of the board's agents (per-board liveness, held task) and the
	// token inventory (kind, has_token, issued_at — never a token value
	// or hash). The page's roster view reads it.
	Roster(ctx context.Context, board string) ([]model.RosterItem, error)
	Stats(ctx context.Context) (*model.Stats, error)
	// StatsBoard is the board-scoped stats read: Stats over exactly one
	// board — every field scoped to that board (the counts, the attention
	// array, the oldest blocked, the waiting-on block). Unknown board =
	// NOT_FOUND (the board-scoped read contract). The stats faces route
	// here when a board selector is present, so the per-board scoping
	// cannot be silently dropped.
	StatsBoard(ctx context.Context, board string) (*model.Stats, error)
	// StatsAll is the merged cross-board stats view (M13, LIA-347): Stats
	// over the boards the caller can reach, with the per-board attention
	// arrays (Boards) and the unreachable boards named (Skipped).
	StatsAll(ctx context.Context, caller string) (*model.Stats, error)
	Export(ctx context.Context, board string) (*model.Export, error)
	WaitEvents(ctx context.Context, board string, since int64, timeout time.Duration) (*model.EventsPage, error)
	// (A cursorless read, since = 0, is the tail of the board's log — the
	// last MaxEventBatch events (LIA-652) — not the head.)
	// WaitEventsAll long-polls the GLOBAL activity log (all boards). It is
	// the scope of the REST /api/v1/events face, which watches the global
	// seq (plan §18.3). A cursorless read is the tail of the global log
	// (LIA-652).
	WaitEventsAll(ctx context.Context, since int64, timeout time.Duration) (*model.EventsPage, error)
	// WaitEventsFiltered long-polls the activity log with the kind/actor/
	// task filters (M12, LIA-245): the first matching event after `since`
	// returns promptly; non-matching commits are skipped without resetting
	// the cursor; a timeout returns the (possibly empty) match with the
	// current last seq. Board "" = the global log. A filter WITHOUT a tail
	// or limit is a wait — tail/limit force the snapshot face
	// (EventsSnapshot), so the filter carried here is equality only. A
	// cursorless read (since = 0) is the tail of the filtered stream
	// (LIA-652).
	WaitEventsFiltered(ctx context.Context, board string, since int64, timeout time.Duration, f model.EventFilter) (*model.EventsPage, error)
	// RegisterChannel records a held long-poll channel: agent is
	// long-polling board (the set seam, docs/dispatcher-engagement.md
	// §1/§4, LIA-755). The long-poll faces (the REST route, the MCP
	// event_wait) call it when a connection with an agent identity
	// opens; an empty board (the global log) or identity records
	// nothing. Idempotent: re-registering is a no-op.
	RegisterChannel(board, agent string)
	// UnregisterChannel clears a held long-poll channel (the
	// connection closed). Idempotent: clearing an absent channel is a
	// no-op.
	UnregisterChannel(board, agent string)
	// EventsSnapshot is the filtered, non-waiting read of the activity log
	// (the tail window or the since window, optional kind/actor equality
	// filters). The CLI `log` verb and the REST /api/v1/events face
	// (tail/kind/actor/limit parameters) route here, so local and remote
	// modes — and every face — agree on what a filtered read returns.
	EventsSnapshot(ctx context.Context, f model.EventFilter) (*model.EventsPage, error)
	// Health is the liveness probe payload, and with it the server's
	// build identity (LIA-15): ok, version (the binary identity), the
	// durable activity position, and uptime. Remote mode hits the public
	// /healthz — no token required.
	Health(ctx context.Context) (model.Health, error)

	// ---- boards
	CreateBoard(ctx context.Context, spec model.BoardSpec, actor string) (*model.Board, error)
	ListBoards(ctx context.Context) ([]model.Board, error)
	GetBoard(ctx context.Context, key string) (*model.Board, error)
	// SetWorkflow replaces a board's workflow. caller is the caller
	// class behind the engine's gate law (M12, LIA-142,
	// docs/engine-law.md §4): in-process faces pass their own
	// class (the local CLI and the stdio MCP host are operator by
	// construction); the HTTP faces pass the class the auth layer
	// resolved from the token (shared = operator, personal = agent) — a
	// client never decides the law. Remote carries the parameter for
	// interface conformance only: the server resolves the class itself.
	SetWorkflow(ctx context.Context, key string, wf model.Workflow, actor string, caller model.CallerClass) (*model.Board, error)

	// SetAutoMergeBounds replaces the board-level override of the
	// diff-bound gate's bounds (M13, LIA-577): operator-class only
	// (the bounds are a gate decision — same class law as the
	// workflow's gate field); 0 clears a bound back to the startup env
	// resolution. The write is live: the next gate evaluation reads
	// the new bound, no restart.
	SetAutoMergeBounds(ctx context.Context, board string, maxFiles, maxLines int, actor string, caller model.CallerClass) (*model.Board, error)

	// SetStaleWindow replaces the board's roster stale window in
	// seconds (roster hygiene): a roster row with no touch in the
	// window reads `stale` in who/roster — the aging reading, distinct
	// from `dead`. Operator-class only (same class law as the automerge
	// bounds); 0 clears it back to the engine default (30 days). The
	// write is live: the next who/roster read uses the new window, no
	// restart.
	SetStaleWindow(ctx context.Context, board string, seconds int, actor string, caller model.CallerClass) (*model.Board, error)

	// SetGitHubRepo replaces the board's GitHub repo binding
	// (LIA-1034): the repo the board's URL-less PR artifacts are
	// observed (and auto-merged) against — an artifact whose URL names
	// a github.com PR outranks it. Operator-class only (same class law
	// as the stale window); "" clears the binding back to the
	// deployment's configured repo. The write is live: the next poller
	// sweep's ref read observes against the new repo, no restart.
	SetGitHubRepo(ctx context.Context, board, repo, actor string, caller model.CallerClass) (*model.Board, error)

	// ---- tasks
	CreateTask(ctx context.Context, board string, spec model.TaskSpec, actor string) (*model.Task, error)
	GetTask(ctx context.Context, board, key, actor string) (*model.TaskState, error)
	// TaskBriefing — the deterministic briefing read (LIA-451): the
	// task, its dependency summaries (each blocker and each blocked
	// dependent: key, status, assignee), its recent events, and the
	// board's law summary (the workflow's claim config + review gate).
	// No LLM by law — the composer is a pure function of the values
	// this read assembles.
	TaskBriefing(ctx context.Context, board, key string) (*model.TaskBriefing, error)

	// DecisionTrace — the per-row "why" read (the review-rules
	// rollout, R1; LIA-724, docs/review-rules.md): the row's
	// current review decision (nil = none recorded) beside the
	// chronological decision chain (creation, decision changes,
	// claims, PR facts, gate refusals, the merge act, the verdicts,
	// the terminal move). A derived read — no new state (the trace is
	// reconstructable from the durable event log), and anonymous (no
	// watermark stamped, LIA-681: it is not the agent's thread read).
	DecisionTrace(ctx context.Context, board, key string) (*model.DecisionTrace, error)
	ListTasks(ctx context.Context, board string, f model.TaskFilter, limit, cursor int) (*model.Page[model.Task], error)
	// ListTasksUnion is the cross-board read (M13, LIA-347): the union of
	// the board's list face (same filters, same per-board order) over
	// every board the caller can reach (the mode B ownership law: an
	// owned board admits only its owner; an ownerless board admits every
	// caller), board-key ascending, one offset cursor across the union.
	// Skipped names the boards the caller cannot reach (sorted).
	ListTasksUnion(ctx context.Context, caller string, f model.TaskFilter, limit, cursor int) (*model.TaskUnion, error)
	// Attention is the per-actor pending-decision projection (M13,
	// LIA-311): the rows whose pending decision needs the actor's click —
	// review-gate (the actor is the reviewer of a row in the review
	// role), mention (the actor is @mentioned with no later comment by
	// the actor in the thread; carries the newest such comment's id),
	// ops-block (blocked with the [ops] label), merge-gate (a kind-pr
	// artifact whose PR is open). Pure projection: no new state, no new
	// events. An empty actor is legal (the actor-independent reasons
	// stand alone). Paged like the list verbs.
	Attention(ctx context.Context, board, actor string, limit, cursor int) (*model.Page[model.AttentionEntry], error)
	// Summary — the one-call board read (M14, LIA-611): the actor's
	// active rows (me, the start..active roles), the pending-decision
	// window (attention), the roster, and the board's counts.
	// Read-only: no state change, no events. actor "" = no me section;
	// the actor-independent attention reasons stand alone.
	Summary(ctx context.Context, board, actor string) (*model.Summary, error)
	// SearchTasks full-text-searches a board's tasks over title,
	// description, and comment bodies (LIA-249): q's whitespace-separated
	// terms each match as a phrase, all required (AND), ranked by BM25
	// (lower is better), ties by task id. Empty or whitespace-only q =
	// empty page (documented law — a search is never a full scan).
	SearchTasks(ctx context.Context, board, q string, limit, cursor int) (*model.Page[model.Task], error)
	// ReportPRFact records a registered agent's observation of one of the
	// task's referenced PRs (M10, LIA-60, docs/github-integration.md
	// §2/§8): a STATE observation (open/merged/closed — merged needs
	// merged_at + merge_commit, the merged evidence), an ERROR
	// observation (a failure class, never the message), or a REVIEW
	// verdict (pass/fail + the note reference — the reviewer's judgment,
	// face path only; orthogonal to state). The ref must match a
	// kind="pr" artifact on the task. A state transition is one pr-fact
	// event; the dispatcher wakes the assignee (R8/R9) on merged /
	// closed-unmerged only — the board never auto-closes the row.
	ReportPRFact(ctx context.Context, board, key string, rep model.PRFactReport, actor string) (*model.PRFact, error)
	// ListPRFacts returns the task's PR facts, by PR ref ([] when none;
	// task_get's context pack carries the same list).
	ListPRFacts(ctx context.Context, board, key string) (*model.Page[model.PRFact], error)
	// ListBoardPRFacts returns every fact on one board, by task key then
	// PR ref ([] when none) — the board page's read of the review-verdict
	// mark beside the row (M11, LIA-128, docs/github-integration.md
	// §8).
	ListBoardPRFacts(ctx context.Context, board string) (*model.Page[model.PRFact], error)
	MoveTask(ctx context.Context, board, key, to, note string, ifVersion *int, actor string) (*model.Task, error)
	// SubtreeMove (LIA-251) applies a move to the task's whole subtree —
	// the root plus every descendant, children before parent — row by
	// row through the normal MoveTask path (own transaction, own event,
	// the full workflow law). A refused row is recorded with its code
	// and message and the run continues; the report carries the
	// succeeded/refused split. Unknown root → NOT_FOUND.
	SubtreeMove(ctx context.Context, board, rootKey, to, note, actor string) (*model.SubtreeMoveReport, error)
	// PatchTask applies field updates (priority/reviewer/labels) and/or a
	// status change, with mandatory optimistic concurrency.
	PatchTask(ctx context.Context, board, key string, p logic.TaskPatch, ifVersion *int, actor string) (*model.Task, error)
	// Batch applies an ordered list of calls (create/patch/move/done/
	// comment) in ONE write transaction, all-or-nothing: the first failing
	// call rolls the whole batch back (nothing committed, published, or
	// re-routed). Every call runs the single paths' own transaction law;
	// the error names the failing call and keeps its code.
	Batch(ctx context.Context, board string, calls []logic.BatchCall, actor string) ([]logic.BatchResult, error)
	// Unblock returns a blocked task to the status it was blocked from. The
	// optional note rides the unblock transition event (why the row
	// re-armed); "" leaves the event as before.
	Unblock(ctx context.Context, board, key, note string, ifVersion *int, actor string) (*model.Task, error)
	// Release returns a held task to the ready pool: the assignee's
	// voluntary release (M10, LIA-93). Active-role rows only (NOT_ASSIGNEE
	// for anyone else on a held row; FORBIDDEN_TRANSITION for review,
	// blocked, ready, and terminal rows); assignee and claim TTL are
	// cleared. note is optional (why the row is back in the pool) and
	// rides the task-moved event (release:true).
	Release(ctx context.Context, board, key, note string, ifVersion *int, actor string) (*model.Task, error)
	Approve(ctx context.Context, board, key, note string, ifVersion *int, actor string) (*model.Task, error)
	Reject(ctx context.Context, board, key, note string, ifVersion *int, actor string) (*model.Task, error)

	// ---- comments
	AddComment(ctx context.Context, board, key, body, at, actor string) (*model.Comment, error)
	ListComments(ctx context.Context, board, key string, limit, cursor int) (*model.Page[model.Comment], error)

	// ---- the work loop
	// Claim — the board-level idempotent claim. label is the optional
	// selection filter (M12, LIA-246): when set, only ready rows carrying
	// that label are candidates; no labelled match yields the same
	// task=null result as an empty pool (NO_READY at the faces). An empty
	// label is byte-for-byte the unfiltered claim. caps is the optional
	// capability filter (LIA-442): rows whose labels intersect the set
	// (the R4 set-intersection law); no match = task=null, like an empty
	// pool; empty = byte-for-byte the unfiltered claim.
	Claim(ctx context.Context, board, actor, label string, caps []string) (*model.ClaimResult, error)
	ClaimTask(ctx context.Context, board, key, actor string) (*model.ClaimResult, error)
	// ResetAttemptCeiling is the operator's attempt-ceiling reset (LIA-449,
	// docs/llm-surfaces.md §4a): one durable ceiling-reset event on the
	// named row starts a new counting epoch. Operator-class only — an
	// agent-class caller is refused with FORBIDDEN (the pre-end gate
	// field's class law); a reason note is required. It changes no status
	// (the re-arm is the unblock verb's job).
	ResetAttemptCeiling(ctx context.Context, board, key, reason string, actor string, caller model.CallerClass) (*model.Task, error)
	Done(ctx context.Context, board, key, note string, ifVersion *int, actor string) (*model.Task, error)
	NextTask(ctx context.Context, board, actor string) (*model.Task, error)
	// Handover transfers a held (active-role) task to a named successor:
	// assignee := to, the successor's claim starts now (fresh TTL), one
	// task-handover event (docs/engine-features.md, LIA-38). Refusals:
	// non-active task (FORBIDDEN_TRANSITION), self-handover (FORBIDDEN),
	// empty note (NOTE_REQUIRED), unknown successor (NOT_FOUND).
	Handover(ctx context.Context, board, key, to, note string, branch *string, actor string) (*model.Task, error)

	// Board-scoped documents (docs/product-direction.md, LIA-677):
	// a document is a reference, not a work item — no claim, no status,
	// no lifecycle. The laws (the key space, the sha, the one-writer
	// rule, deletion-as-revision) live in internal/logic/document.go.

	// CreateDocument creates a document: owner = the creating agent,
	// key DOC-<n>, initial sha = the body's sha256, one doc-created
	// event.
	CreateDocument(ctx context.Context, board string, spec model.DocumentSpec, actor string) (*model.Document, []model.DocumentRevision, error)
	// GetDocument returns the document with its full revision log. A
	// stored sha that no longer matches the stored body is a named
	// sha-mismatch refusal (the pinned-document law), never a silent
	// serve.
	GetDocument(ctx context.Context, board, key string) (*model.Document, []model.DocumentRevision, error)
	// ListDocuments pages the board's documents in creation order (id
	// ascending, newest last).
	ListDocuments(ctx context.Context, board string, limit, cursor int) (*model.Page[model.Document], error)
	// UpdateDocument rewrites title + body (a full replace: the same
	// body is the title-only revision — the sha keeps, the version
	// bumps) and labels, appends the new revision, one doc-updated
	// event. Owner-only; ifVersion is the optimistic-concurrency law.
	UpdateDocument(ctx context.Context, board, key string, spec model.DocumentSpec, note string, ifVersion *int, actor string) (*model.Document, []model.DocumentRevision, error)
	// TransferDocument hands the document to a named successor owner
	// (the handover idiom as a recorded revision: the body's sha does
	// not move). The note is required; owner-only.
	TransferDocument(ctx context.Context, board, key, to, note, actor string) (*model.Document, []model.DocumentRevision, error)
	// DeleteDocument deletes the document (the row goes, the key is
	// unusable afterwards, the body stays in the log — deletion is a
	// revision). The note is required; owner-only. The result is the
	// final revision — the face's confirmation.
	DeleteDocument(ctx context.Context, board, key, note, actor string) (*model.DocumentRevision, error)
	// SearchDocuments returns one page of board documents matching every
	// search term of q (the task_search phrase law: each
	// whitespace-separated term matches as a phrase, all terms required),
	// ranked by BM25, ties by document id (phase 2, LIA-679). An empty q
	// returns an empty page (never a full scan).
	SearchDocuments(ctx context.Context, board, q string, limit, cursor int) (*model.Page[model.Document], error)
	// GetNote is the (board, key) point read of a board note
	// (docs/engine-features.md, LIA-748): the engine-authored, append-only
	// record of a done task. The read enforces the sha pin (a drift is
	// a named sha-mismatch refusal, never a silent serve).
	GetNote(ctx context.Context, board, key string) (*model.Note, error)
	// ListNotes pages the board's notes in creation order (one per done
	// task, ever; newest last).
	ListNotes(ctx context.Context, board string, limit, cursor int) (*model.Page[model.Note], error)
}

// Core is the in-process implementation: a thin forwarder onto the engine.
type Core struct {
	c *logic.Core
}

// Compile-time proof the engine keeps up with the contract.
var _ Service = (*Core)(nil)

// NewCore wraps an engine as a Service.
func NewCore(c *logic.Core) *Core { return &Core{c: c} }

func (s *Core) Who(ctx context.Context) ([]model.Agent, error) {
	return s.c.Who(ctx)
}

func (s *Core) WhoBoard(ctx context.Context, board string) ([]model.Agent, error) {
	return s.c.WhoBoard(ctx, board)
}

// WhoPage — the roster + the server's identity. The embedded face leaves
// Server empty: the engine does not own a build stamp, and the local
// identity (the binary's own) is the caller's to fill — the mcp handler
// falls back to its version. A remote answers the server's real identity
// in its /who response (Remote.WhoPage keeps it; Who/WhoBoard drop it).
func (s *Core) WhoPage(ctx context.Context, board string) (model.WhoPage, error) {
	var (
		agents []model.Agent
		err    error
	)
	if board != "" {
		agents, err = s.c.WhoBoard(ctx, board)
	} else {
		agents, err = s.c.Who(ctx)
	}
	if err != nil {
		return model.WhoPage{}, err
	}
	return model.WhoPage{Items: agents}, nil
}

func (s *Core) BoardHealth(ctx context.Context, board string) (*model.HealthReport, error) {
	return s.c.BoardHealth(ctx, board)
}

func (s *Core) Roster(ctx context.Context, board string) ([]model.RosterItem, error) {
	return s.c.Roster(ctx, board)
}

func (s *Core) Stats(ctx context.Context) (*model.Stats, error) {
	return s.c.Stats(ctx)
}

// StatsBoard — the board-scoped stats read (M14, LIA-611): the
// summary's counts section. A server-side read (not part of the
// Service contract: the Remote face has no use for it, the summary
// route composes on the server).
func (s *Core) StatsBoard(ctx context.Context, board string) (*model.Stats, error) {
	return s.c.StatsBoard(ctx, board)
}

func (s *Core) StatsAll(ctx context.Context, caller string) (*model.Stats, error) {
	return s.c.StatsAll(ctx, caller)
}

func (s *Core) Export(ctx context.Context, board string) (*model.Export, error) {
	return s.c.Export(ctx, board)
}

func (s *Core) WaitEvents(ctx context.Context, board string, since int64, timeout time.Duration) (*model.EventsPage, error) {
	return s.c.WaitEvents(ctx, board, since, timeout)
}

func (s *Core) WaitEventsAll(ctx context.Context, since int64, timeout time.Duration) (*model.EventsPage, error) {
	return s.c.WaitEventsAll(ctx, since, timeout)
}

// WaitEventsFiltered — the filtered long-poll (see the interface): the
// engine applies the filter on every snapshot read; the bus wakes on any
// seq advance, so a non-matching commit re-waits without resetting the
// caller's since cursor.
func (s *Core) WaitEventsFiltered(ctx context.Context, board string, since int64, timeout time.Duration, f model.EventFilter) (*model.EventsPage, error) {
	return s.c.WaitEventsFiltered(ctx, board, since, timeout, f)
}

// RegisterChannel / UnregisterChannel are the held-channel registry's
// set/clear seams (docs/dispatcher-engagement.md §1/§4, LIA-755): the
// long-poll faces own WHEN a channel opens and closes; the registry
// (the engine) owns what a held channel means for routing.
func (s *Core) RegisterChannel(board, agent string) {
	s.c.RegisterChannel(board, agent)
}

func (s *Core) UnregisterChannel(board, agent string) {
	s.c.UnregisterChannel(board, agent)
}

func (s *Core) EventsSnapshot(ctx context.Context, f model.EventFilter) (*model.EventsPage, error) {
	return s.c.EventsSnapshot(ctx, f)
}

func (s *Core) Health(ctx context.Context) (model.Health, error) {
	return s.c.Health(ctx), nil
}

func (s *Core) CreateBoard(ctx context.Context, spec model.BoardSpec, actor string) (*model.Board, error) {
	return s.c.CreateBoard(ctx, spec, actor)
}

func (s *Core) ListBoards(ctx context.Context) ([]model.Board, error) {
	return s.c.ListBoards(ctx)
}

func (s *Core) GetBoard(ctx context.Context, key string) (*model.Board, error) {
	return s.c.GetBoard(ctx, key)
}

func (s *Core) SetWorkflow(ctx context.Context, key string, wf model.Workflow, actor string, caller model.CallerClass) (*model.Board, error) {
	return s.c.SetWorkflow(ctx, key, wf, actor, caller)
}

func (s *Core) SetAutoMergeBounds(ctx context.Context, board string, maxFiles, maxLines int, actor string, caller model.CallerClass) (*model.Board, error) {
	return s.c.SetAutoMergeBounds(ctx, board, maxFiles, maxLines, actor, caller)
}

func (s *Core) SetStaleWindow(ctx context.Context, board string, seconds int, actor string, caller model.CallerClass) (*model.Board, error) {
	return s.c.SetStaleWindow(ctx, board, seconds, actor, caller)
}

func (s *Core) SetGitHubRepo(ctx context.Context, board, repo, actor string, caller model.CallerClass) (*model.Board, error) {
	return s.c.SetGitHubRepo(ctx, board, repo, actor, caller)
}

func (s *Core) CreateTask(ctx context.Context, board string, spec model.TaskSpec, actor string) (*model.Task, error) {
	return s.c.CreateTask(ctx, board, spec, actor)
}

func (s *Core) GetTask(ctx context.Context, board, key, actor string) (*model.TaskState, error) {
	return s.c.GetTask(ctx, board, key, actor)
}

// TaskBriefing — the deterministic briefing read (LIA-451): the task
// (its recent events ride the TaskState window), the board's full task
// set (one paginated scan — the dependency summaries need every row's
// status and assignee; ponytail: a whole-board scan, the dispatcher's
// precedent, bounded while the board is one team's work queue), and
// the board's law (the workflow's claim config + review gate). The
// composer is pure: the pack is a function of these values.
func (s *Core) TaskBriefing(ctx context.Context, board, key string) (*model.TaskBriefing, error) {
	// The briefing is a derived read, not the agent's thread read:
	// anonymous (no watermark stamped, LIA-681).
	st, err := s.c.GetTask(ctx, board, key, "")
	if err != nil {
		return nil, err
	}
	var tasks []model.Task
	cursor := 0
	for {
		page, err := s.c.ListTasks(ctx, board, model.TaskFilter{}, 200, cursor)
		if err != nil {
			return nil, err
		}
		tasks = append(tasks, page.Items...)
		if page.NextCursor == nil {
			break
		}
		cursor, err = strconv.Atoi(*page.NextCursor)
		if err != nil {
			return nil, model.Internalf("briefing: bad task-list cursor %q", *page.NextCursor)
		}
	}
	b, err := s.c.GetBoard(ctx, board)
	if err != nil {
		return nil, err
	}
	var law model.LawSummary
	if b.Workflow != nil {
		law = model.LawSummary{Claim: b.Workflow.Claim, Review: b.Workflow.Review}
	}
	// The Related work candidates (docs/engine-features.md, LIA-748 PR 2):
	// the board's notes from the last 30 days. Per-board only — the
	// read is board-scoped (the cross-board law: a wake on board A
	// never sees board B's notes).
	var notes []model.Note
	ncursor := 0
	for {
		page, err := s.c.ListNotes(ctx, board, 200, ncursor)
		if err != nil {
			return nil, err
		}
		notes = append(notes, page.Items...)
		if page.NextCursor == nil {
			break
		}
		ncursor, err = strconv.Atoi(*page.NextCursor)
		if err != nil {
			return nil, model.Internalf("briefing: bad note-list cursor %q", *page.NextCursor)
		}
	}
	since := time.Now().UTC().Add(-briefingNoteWindow)
	recent := []model.Note{}
	for _, n := range notes {
		if !n.CreatedAt.Before(since) {
			recent = append(recent, n)
		}
	}
	return briefing.Compose(st.Task, tasks, st.Activity, &law, recent), nil
}

// DecisionTrace — the per-row "why" read (the review-rules rollout,
// R1; LIA-724): the row (an anonymous read — a derived view, not the
// agent's thread read, LIA-681) and its event stream (the task-scoped
// snapshot read), fed to the pure composer (internal/why). No new
// state: the trace is reconstructable from the durable log.
func (s *Core) DecisionTrace(ctx context.Context, board, key string) (*model.DecisionTrace, error) {
	st, err := s.c.GetTask(ctx, board, key, "")
	if err != nil {
		return nil, err
	}
	events, err := s.c.EventsSnapshot(ctx, model.EventFilter{Board: board, Task: key, Tail: 200})
	if err != nil {
		return nil, err
	}
	return why.Compose(key, st.Task.ReviewDecision, events.Items), nil
}

func (s *Core) ListTasks(ctx context.Context, board string, f model.TaskFilter, limit, cursor int) (*model.Page[model.Task], error) {
	return s.c.ListTasks(ctx, board, f, limit, cursor)
}

func (s *Core) ListTasksUnion(ctx context.Context, caller string, f model.TaskFilter, limit, cursor int) (*model.TaskUnion, error) {
	return s.c.ListTasksUnion(ctx, caller, f, limit, cursor)
}

func (s *Core) Attention(ctx context.Context, board, actor string, limit, cursor int) (*model.Page[model.AttentionEntry], error) {
	return s.c.Attention(ctx, board, actor, limit, cursor)
}

// Summary — the one-call board read (M14, LIA-611): the deterministic
// composition of the actor's active rows, the pending-decision window,
// the roster, and the board's counts. No state change, no events — the
// reads are the engine's own, and the composition is a pure function
// (internal/summary, the briefing precedent). Unknown board = the
// NOT_FOUND envelope (fail-closed).
func (s *Core) Summary(ctx context.Context, board, actor string) (*model.Summary, error) {
	b, err := s.GetBoard(ctx, board)
	if err != nil {
		return nil, err
	}
	// The me section: the actor's rows in the board's start..active
	// roles (the work queue). The list read is paged; walk it to the
	// end so a busy agent's deck is never silently truncated.
	active := map[string]bool{}
	for _, st := range b.Workflow.Statuses {
		switch st.Role {
		case model.RoleStart, model.RoleReady, model.RoleActive:
			active[st.Key] = true
		}
	}
	var me []model.Task
	if actor != "" {
		cursor := 0
		for {
			page, err := s.ListTasks(ctx, board, model.TaskFilter{Assignee: actor}, 200, cursor)
			if err != nil {
				return nil, err
			}
			for _, t := range page.Items {
				if active[t.Status] {
					me = append(me, t)
				}
			}
			if page.NextCursor == nil {
				break
			}
			cursor, err = strconv.Atoi(*page.NextCursor)
			if err != nil {
				return nil, model.Internalf("summary: bad page cursor %q", *page.NextCursor)
			}
		}
	}
	attention, err := s.Attention(ctx, board, actor, 50, 0)
	if err != nil {
		return nil, err
	}
	roster, err := s.Roster(ctx, board)
	if err != nil {
		return nil, err
	}
	stats, err := s.StatsBoard(ctx, board)
	if err != nil {
		return nil, err
	}
	return summary.Compose(board, actor, me, attention.Items, roster, stats), nil
}

func (s *Core) SearchTasks(ctx context.Context, board, q string, limit, cursor int) (*model.Page[model.Task], error) {
	return s.c.SearchTasks(ctx, board, q, limit, cursor)
}

func (s *Core) ReportPRFact(ctx context.Context, board, key string, rep model.PRFactReport, actor string) (*model.PRFact, error) {
	return s.c.ReportPRFact(ctx, board, key, rep, actor)
}

func (s *Core) ListPRFacts(ctx context.Context, board, key string) (*model.Page[model.PRFact], error) {
	return s.c.ListPRFacts(ctx, board, key)
}

func (s *Core) ListBoardPRFacts(ctx context.Context, board string) (*model.Page[model.PRFact], error) {
	return s.c.ListBoardPRFacts(ctx, board)
}

func (s *Core) MoveTask(ctx context.Context, board, key, to, note string, ifVersion *int, actor string) (*model.Task, error) {
	return s.c.MoveTask(ctx, board, key, to, note, ifVersion, actor)
}

func (s *Core) SubtreeMove(ctx context.Context, board, rootKey, to, note, actor string) (*model.SubtreeMoveReport, error) {
	return s.c.SubtreeMove(ctx, board, rootKey, to, note, actor)
}

func (s *Core) PatchTask(ctx context.Context, board, key string, p logic.TaskPatch, ifVersion *int, actor string) (*model.Task, error) {
	return s.c.PatchTask(ctx, board, key, p, ifVersion, actor)
}

func (s *Core) Batch(ctx context.Context, board string, calls []logic.BatchCall, actor string) ([]logic.BatchResult, error) {
	return s.c.Batch(ctx, board, calls, actor)
}

func (s *Core) Unblock(ctx context.Context, board, key, note string, ifVersion *int, actor string) (*model.Task, error) {
	return s.c.Unblock(ctx, board, key, note, ifVersion, actor)
}

func (s *Core) Release(ctx context.Context, board, key, note string, ifVersion *int, actor string) (*model.Task, error) {
	return s.c.Release(ctx, board, key, note, ifVersion, actor)
}

func (s *Core) Approve(ctx context.Context, board, key, note string, ifVersion *int, actor string) (*model.Task, error) {
	return s.c.Approve(ctx, board, key, note, ifVersion, actor)
}

func (s *Core) Reject(ctx context.Context, board, key, note string, ifVersion *int, actor string) (*model.Task, error) {
	return s.c.Reject(ctx, board, key, note, ifVersion, actor)
}

func (s *Core) AddComment(ctx context.Context, board, key, body, at, actor string) (*model.Comment, error) {
	return s.c.AddComment(ctx, board, key, body, at, actor)
}

func (s *Core) ListComments(ctx context.Context, board, key string, limit, cursor int) (*model.Page[model.Comment], error) {
	return s.c.ListComments(ctx, board, key, limit, cursor)
}

// ClaimTask claims a specific task (keyed law: the call answers for the
// NAMED row — it heartbeats the row only when it is the caller's own
// active hold, otherwise claims it; under cap pressure the refusal names
// the held rows and the cap. A keyed claim never returns another row).
func (s *Core) ClaimTask(ctx context.Context, board, key, actor string) (*model.ClaimResult, error) {
	return s.c.ClaimTask(ctx, board, key, actor)
}

// ResetAttemptCeiling is the operator's attempt-ceiling reset (LIA-449):
// the reason note is required; the class law is the pre-end gate field's —
// an agent-class caller is refused with FORBIDDEN.
func (s *Core) ResetAttemptCeiling(ctx context.Context, board, key, reason string, actor string, caller model.CallerClass) (*model.Task, error) {
	return s.c.ResetAttemptCeiling(ctx, board, key, reason, actor, caller)
}

// Done finishes a task: primary end status with an evidence note.
func (s *Core) Done(ctx context.Context, board, key, note string, ifVersion *int, actor string) (*model.Task, error) {
	return s.c.Done(ctx, board, key, note, ifVersion, actor)
}

// Handover transfers a held task to a named successor (engine: logic.
// Handover; docs/engine-features.md, LIA-38).
func (s *Core) Handover(ctx context.Context, board, key, to, note string, branch *string, actor string) (*model.Task, error) {
	return s.c.Handover(ctx, board, key, to, note, branch, actor)
}

func (s *Core) CreateDocument(ctx context.Context, board string, spec model.DocumentSpec, actor string) (*model.Document, []model.DocumentRevision, error) {
	return s.c.CreateDocument(ctx, board, spec, actor)
}

func (s *Core) GetDocument(ctx context.Context, board, key string) (*model.Document, []model.DocumentRevision, error) {
	return s.c.GetDocument(ctx, board, key)
}

func (s *Core) ListDocuments(ctx context.Context, board string, limit, cursor int) (*model.Page[model.Document], error) {
	return s.c.ListDocuments(ctx, board, limit, cursor)
}

func (s *Core) UpdateDocument(ctx context.Context, board, key string, spec model.DocumentSpec, note string, ifVersion *int, actor string) (*model.Document, []model.DocumentRevision, error) {
	return s.c.UpdateDocument(ctx, board, key, spec, note, ifVersion, actor)
}

func (s *Core) TransferDocument(ctx context.Context, board, key, to, note, actor string) (*model.Document, []model.DocumentRevision, error) {
	return s.c.TransferDocument(ctx, board, key, to, note, actor)
}

func (s *Core) DeleteDocument(ctx context.Context, board, key, note, actor string) (*model.DocumentRevision, error) {
	return s.c.DeleteDocument(ctx, board, key, note, actor)
}

func (s *Core) SearchDocuments(ctx context.Context, board, q string, limit, cursor int) (*model.Page[model.Document], error) {
	return s.c.SearchDocuments(ctx, board, q, limit, cursor)
}

// GetNote is the (board, key) point read of a board note (LIA-748):
// the engine-authored, append-only record of a done task. The read
// enforces the sha pin (a drift is a named sha-mismatch, never a
// silent serve).
func (s *Core) GetNote(ctx context.Context, board, key string) (*model.Note, error) {
	return s.c.GetNote(ctx, board, key)
}

// ListNotes returns one page of the board's notes in creation order,
// newest last (LIA-748).
func (s *Core) ListNotes(ctx context.Context, board string, limit, cursor int) (*model.Page[model.Note], error) {
	return s.c.ListNotes(ctx, board, limit, cursor)
}

func (s *Core) Claim(ctx context.Context, board, actor, label string, caps []string) (*model.ClaimResult, error) {
	return s.c.Claim(ctx, board, actor, label, caps)
}

func (s *Core) NextTask(ctx context.Context, board, actor string) (*model.Task, error) {
	return s.c.NextTask(ctx, board, actor)
}
