// SPDX-License-Identifier: AGPL-3.0-only

// Package model holds the canonical wire types shared by every face of
// liaisely (REST, MCP, A2A artifacts, CLI). These structs ARE the wire
// contract: JSON field names are the API. Keep them in sync with
// openapi/openapi.json (checked by test I10).
package model

import (
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// Page is the canonical cursor-paginated list envelope:
// {"items": [...], "next_cursor": "..."}.
type Page[T any] struct {
	Items      []T     `json:"items"`
	NextCursor *string `json:"next_cursor,omitempty"`
}

// BoardWildcard is the cross-board read value (M13, LIA-347): the board
// key "*" means "every board the caller can reach" (the task list union
// and the merged stats view). It is not a valid board key — slugs are
// lowercase alphanumeric + dash — so the wildcard can never collide with
// a real board.
const BoardWildcard = "*"

// TaskUnion is the cross-board task list (M13, LIA-347): the union of
// the board's list face (same filters, same per-board order) over every
// board the caller can reach, board-key ascending, with one offset
// cursor across the union. Skipped names the boards the caller cannot
// reach (the mode B ownership law: an owned board admits only its
// owner), sorted — a locked-out board is visible, not silent.
type TaskUnion struct {
	Items      []Task   `json:"items"`
	NextCursor *string  `json:"next_cursor,omitempty"`
	Skipped    []string `json:"skipped,omitempty"`
}

// StatsBoard is one row of the merged cross-board stats view (M13,
// LIA-347): a reachable board's key + its attention array (the task keys
// carrying a needs-attention mark on that board, sorted; empty when the
// board is quiet).
type StatsBoard struct {
	Board     string   `json:"board"`
	Attention []string `json:"attention"`
	// CostTotal — the board's cost rollup (LIA-445): the sum of the
	// rows' reported costs, present only when the board's
	// attention.cost_bound is set (absent = OFF, byte-for-byte).
	CostTotal *float64 `json:"cost_total,omitempty"`
}

// WhoPage is the `who` response (REST /api/v1/who, the MCP who tool, the
// CLI who verb): the agent roster plus the server's build identity
// (`server` — the same value /healthz reports as `version`). A running
// MCP session compares it against the version from its own handshake to
// detect that its cached catalog predates the server (LIA-181).
type WhoPage struct {
	Server string  `json:"server"`
	Items  []Agent `json:"items"`
}

// RosterItem is one board-roster entry (M13, LIA-324): the token
// inventory's metadata (kind, has_token, issued_at — never the token
// VALUE: only its hash exists, in the store, and it never leaves the
// store) plus the per-board liveness (alive/last_seen from the
// board_agents touch, the held task where the agent holds one). The
// roster is the UNION of the agents that touched the board and the
// agents in the token inventory: a token holder that never touched the
// board appears with absent liveness (alive false, no last_seen) — the
// credential is the roster's point. Kinds: agent (the worker default)
// or operator (the human authority, LIA-282); mode-B accounts are a
// different table and never appear here (the engine's law: an account
// is never in the agents table).
type RosterItem struct {
	Name string `json:"name"`
	Kind string `json:"kind"`
	// Roles is the fixed-vocabulary workflow role set (LIA-441): the
	// page's roster view shows who can review beside who holds what.
	Roles []string `json:"roles,omitempty"`
	Alive bool     `json:"alive"`
	// Stale is the aging reading (roster hygiene): no touch in the stale
	// window (the board's own when set, else the 30-day default). Distinct
	// from the liveness reading (alive) — a stale row is dead, and more:
	// old. Rows are never deleted for it; the operator prunes.
	Stale    bool       `json:"stale,omitempty"`
	LastSeen *time.Time `json:"last_seen,omitempty"`
	HeldTask *string    `json:"held_task,omitempty"`
	HasToken bool       `json:"has_token"`
	IssuedAt *time.Time `json:"issued_at,omitempty"`
}

// RosterPage is the GET /api/v1/boards/{key}/roster response: the
// board's read-only roster, name-sorted (stable for the page).
type RosterPage struct {
	Items []RosterItem `json:"items"`
}

// InfoAgent is one row of Info's roster-kinds list: the agent name and
// its principal kind (agent | operator). The liveness metadata stays on
// /who — /info is the deployment-layer read, not the roster read.
type InfoAgent struct {
	Name string `json:"name"`
	Kind string `json:"kind"`
	// Capabilities and Roles are the agent's current configuration
	// (LIA-691): the admin roster editor reads them to pre-populate the
	// per-agent editor, so a save never silently clears what the operator
	// can see (the agent PATCH always overwrites the capability set). Both
	// are decoded to non-nil slices by the store, so the wire shape is
	// stable ([] when empty, never null).
	Capabilities []string `json:"capabilities"`
	Roles        []string `json:"roles"`
	// LastSeen and Alive are the per-agent liveness (LIA-707): when the
	// agent last touched the board, and whether that is within the
	// liveness window. The admin roster renders the age next to the name
	// so a dead agent is visible at a glance. /who carries the same data;
	// the info roster surfaces it too so the admin section shows it without
	// a second read. A never-seen agent (the zero time) reads as dead.
	LastSeen time.Time `json:"last_seen"`
	Alive    bool      `json:"alive"`
}

// InfoBackup is the scheduled snapshot job's effective configuration
// (the --backup-dir family): absent in Info (the pointer nil) when the
// job is off — zero behavior change without the flag, as in the Config.
type InfoBackup struct {
	Dir   string `json:"dir"`
	Every int64  `json:"every_s"` // the snapshot period, seconds
	Keep  int    `json:"keep"`    // snapshots retained; <= 0 prunes nothing
}

// InfoRate is one rate limiter's effective setting (M13, LIA-391) in
// the limiter's own units: the burst capacity (requests) and the
// refill rate (tokens per second — the config flags are per-minute and
// the limiter converts).
type InfoRate struct {
	Capacity   float64 `json:"capacity"`
	RefillPerS float64 `json:"refill_per_s"`
}

// InfoAutoMerge — the effective auto-merge bounds (M11, LIA-576):
// what the poller's gate chain actually reads.
type InfoAutoMerge struct {
	On          bool   `json:"on"`            // the posture: on = the merge act is enabled (default off, the perimeter law)
	MaxLines    int    `json:"max_lines"`     // the diff bound on total lines
	MaxFiles    int    `json:"max_files"`     // the diff bound on changed files
	Frozen      bool   `json:"frozen"`        // the operator's kill switch
	NoAutoLabel string `json:"no_auto_label"` // the row opt-out label
}

// InfoRateLimits is the two rate limiters' effective settings (M13,
// LIA-391): per-IP (M12, LIA-162) and per-token (LIA-254).
type InfoRateLimits struct {
	IP    InfoRate `json:"ip"`
	Token InfoRate `json:"token"`
}

// InfoAttention is the engine's attention-stale defaults (minutes,
// M13, LIA-391): the values a board's attention config resolves
// against (a zero board value = the engine default, the claim.max_held
// pattern).
type InfoAttention struct {
	ActiveStaleMin  int `json:"active_stale_min"`
	BlockedStaleMin int `json:"blocked_stale_min"`
	ReviewStaleMin  int `json:"review_stale_min"`
}

// Info is the GET /api/v1/info response (M13, LIA-373): the effective
// DEPLOYMENT configuration — the deployment layer of the three-layer
// law as the server runs it (docs/configuration.md). The admin read:
// the shared token or an operator-class token (an agent-class token is
// refused), and the portal's admin section reads the caller's class from
// `caller`. Never a secret value: the shared token is reported as
// set/unset only, and the token values of the agent roster do not exist
// on the wire (the store keeps hashes).
type Info struct {
	Server string `json:"server"` // the build identity (the /healthz version)
	DBPath string `json:"db_path"`
	Listen string `json:"listen"`
	// StrictTokens — the shared token is admin-surface-only (M11 D1).
	StrictTokens bool `json:"strict_tokens"`
	// TokenSet — the shared token is set or unset, never its value.
	TokenSet bool `json:"token_set"`
	// ClaimTTL — the default claim TTL in minutes (new boards' default
	// workflow); a per-board workflow's claim.ttl_min overrides it.
	ClaimTTL int `json:"claim_ttl_min"`
	// BaseURL — the published base URL (""); "" = derive from the request.
	BaseURL string `json:"base_url,omitempty"`
	// DefaultAgent — the default identity for faces without X-Agent.
	DefaultAgent string `json:"default_agent,omitempty"`
	TLS          bool   `json:"tls"` // HTTPS-only listen (both TLS fields set)
	// RetentionS — the archive compaction window, seconds (0/absent =
	// off: the job never starts).
	RetentionS int64 `json:"retention_s,omitempty"`
	// RetentionEveryS — the compaction job period, seconds (absent = the
	// 24h default of an ON job).
	RetentionEveryS int64 `json:"retention_every_s,omitempty"`
	// Backup — the snapshot job; nil = off.
	Backup       *InfoBackup `json:"backup,omitempty"`
	GitHubPoller bool        `json:"github_poller"` // the board-side PR poller is on
	// AutoMerge — the effective auto-merge policy the board-side
	// poller runs (M11, LIA-576): the bounds the gate chain reads
	// (zero config resolves to the documented defaults — the policy
	// law). nil = the poller's opt-in is off.
	AutoMerge *InfoAutoMerge `json:"auto_merge,omitempty"`
	OTLP      bool           `json:"otlp"` // the OTLP push is configured
	// Agents — the roster kinds (name + kind); the admin section shows
	// which principal class each registered agent carries.
	Agents []InfoAgent `json:"agents"`
	// Caller — the caller's class on this request: "shared" (the shared
	// token, or the tokenless local surface, which the auth layer treats
	// as the operator's credential), "operator" (a locked operator-kind
	// token) or "agent" (a locked agent-kind token — this value never
	// reaches the response: the route refuses agent-class callers).
	// Mode-B account tokens are refused too, before the class is read.
	Caller string `json:"caller"`
	// Rate — the two rate limiters' effective settings (M13, LIA-391):
	// the running values in the limiter's units (both limiters always
	// exist; New defaults them and Config.RateLimit only tunes them).
	Rate InfoRateLimits `json:"rate"`
	// AttentionDefaults — the engine's attention-stale defaults
	// (minutes, M13, LIA-391); a board's attention config resolves
	// against them (zero board value = default).
	AttentionDefaults InfoAttention `json:"attention_defaults"`
	// UptimeS — seconds since the engine process started (M13,
	// LIA-391): the running state alongside the fixed deployment layer.
	UptimeS int64 `json:"uptime_s"`
}

// ReviewDecision is a row's declared review decision (the
// review-rules rollout, R1; docs/review-rules.md): who must
// pass the row's gate, and why. Class is a closed vocabulary:
//
//   - "none"  — no review is required; the row completes through the
//     auto-merge path and the done gate (the default class).
//   - "agent" — a live, non-assignee agent carrying the reviewer role
//     must approve (Reviewer names it).
//   - "human" — a human (the operator/owner principal) must approve
//     through the attention window.
//
// Reason is mandatory — a decision without a why is refused at write
// time (the transparency law: every gated row answers why). Rule names
// the routing-table entry that fired ("" when set by hand — the
// reflexes and the owner's naming). Board-written (the write-class
// law, like AwaitingMergeSince and LastGateRefusal): no face sets it
// directly; the read surfaces (the why trace, the board page) render
// it.
type ReviewDecision struct {
	Class     string    `json:"class"`
	Reviewer  string    `json:"reviewer,omitempty"`
	Reason    string    `json:"reason"`
	Rule      string    `json:"rule,omitempty"`
	DecidedAt time.Time `json:"decided_at"`
	DecidedBy string    `json:"decided_by"`
}

// Task is the board task. Key is JIRA-style (board prefix + id, e.g. LIA-12)
// and is unique per board. Timestamps are UTC RFC3339 everywhere.
type Task struct {
	ID          int64    `json:"id"`
	Key         string   `json:"key"`
	Board       string   `json:"board"`
	Title       string   `json:"title"`
	Description string   `json:"description"`
	Status      string   `json:"status"` // status key in the board workflow
	Priority    int      `json:"priority"`
	Assignee    string   `json:"assignee"` // agent name, "" when unassigned
	Reviewer    string   `json:"reviewer"` // agent name, "" when none
	Labels      []string `json:"labels"`
	// Artifacts — structured deliverable references (M8 D5, LIA-10): the
	// PRs the task's work lands in. Settable by the assignee through the
	// patch surface only; the engine validates kind/ref on write.
	// Omitted from JSON when empty.
	Artifacts []Artifact `json:"artifacts,omitempty"`
	// Paths — the scope drift's declared scope (M11, LIA-127,
	// docs/llm-surfaces.md §2 fear 3): the repo-relative path globs
	// the task's work may touch. Settable at creation and by the
	// assignee through the patch surface only (the engine validates the
	// glob shape on write — internal/scope). Empty = the default scope:
	// the whole repo minus the protected trio. Omitted from JSON when
	// empty.
	Paths     []string `json:"paths,omitempty"`
	Parent    *string  `json:"parent"` // parent task key, null when none
	BlockedBy []string `json:"blocked_by"`
	// Ordered — the ordered-container flag (M13, LIA-342): when true,
	// CREATING a child of this task auto-sets the child's blocked_by to
	// the newest existing sibling (creation order becomes run order;
	// blocked_by is the engine's ordering primitive — a task with open
	// blockers is not claimable). Creation-time only: moving a parent
	// (subtree move) does not re-wire blockers.
	Ordered bool `json:"ordered,omitempty"`
	// ChildrenTotal / ChildrenClosed — the container read (M13, LIA-342):
	// the task's child-task count and the children in an end role (done
	// or cancelled — a cancelled child counts as closed). Carried by the
	// single-task read (task get) for a task that HAS children; nil for
	// a task with no children (byte-for-byte).
	ChildrenTotal  *int    `json:"children_total,omitempty"`
	ChildrenClosed *int    `json:"children_closed,omitempty"`
	BlockedStatus  *string `json:"blocked_status,omitempty"` // pre-block status, set while blocked
	BlockedReason  *string `json:"blocked_reason,omitempty"` // why it was blocked
	// Attention mark (M11, LIA-120, docs/llm-surfaces.md §4b): set by
	// the attention sweep while the row sits in a silent wait (class +
	// detail in the reason string); nil while unmarked. Engine-written
	// system data — never agent-set.
	AttentionReason *string    `json:"attention_reason,omitempty"`
	AttentionSince  *time.Time `json:"attention_since,omitempty"` // when this mark was set
	ClaimExpiresAt  *time.Time `json:"claim_expires_at"`
	// AwaitingMergeSince — the awaiting-merge mark (M12, LIA-218,
	// docs/llm-surfaces.md §5): set (to the moment the exemption
	// began) while the row's claim is exempt from the claim TTL — the row
	// is parked on the owner's merge (an active-status row whose kind "pr"
	// artifact's poller fact observes the open state). While set,
	// ClaimExpiresAt is rendered null: the claim does not expire.
	// Engine-written system data — never agent-set.
	AwaitingMergeSince *time.Time `json:"awaiting_merge_since,omitempty"`
	// LastGateRefusal — the last auto-merge gate-refusal reason (M13,
	// LIA-367): the auto-merge policy's sweep wrote it when the row's
	// last evaluation refused the merge (the refusing gate's reason
	// string); cleared by the merge act and by leaving the active role.
	// The board-visible trace of why the row waits in the owner's merge
	// queue (rendered beside awaiting_merge_since). The no-churn law:
	// an identical-value sweep writes nothing, so the version bumps only
	// when the reason actually changes. Board-written, read-only for
	// agents — the patch surface never carries it.
	LastGateRefusal *string `json:"last_gate_refusal,omitempty"`
	// ReviewDecision — the row's declared review decision (the
	// review-rules rollout, R1; docs/review-rules.md): who must
	// pass the row's gate and why. Board-written (the routing, the
	// reflexes, the owner's naming) — no face sets it directly (the
	// write-class law, like LastGateRefusal above). Nil = no decision
	// recorded: the pre-routing world, where the reviewer field alone
	// decides the gate (byte-for-byte today's behavior).
	ReviewDecision *ReviewDecision `json:"review_decision,omitempty"`
	// Risk — the task's risk level (LIA-575, agent-declared): "low",
	// "medium", or "high"; "" = absent (a pre-v30 row by
	// construction), which the auto-merge gate chain treats as low
	// (high forces human merge, medium requires a posted review
	// verdict, low runs the normal chain). Settable at creation and
	// by the assignee through the patch surface; the engine
	// validates the value on write (anything else = a named
	// refusal). Omitted from JSON when absent.
	Risk string `json:"risk,omitempty"`
	// Steps — the task's checklist (the steps feature, PR 1): an
	// ordered list of {text, state} steps (pending | done |
	// cancelled). Agent-declared data, exactly like the risk level —
	// the engine stores, returns, and validates the shape, and never
	// enforces order or completeness. Settable at creation and by the
	// assignee through the patch surface (replaced whole; an empty
	// list clears). Omitted from JSON when empty.
	Steps []Step `json:"steps,omitempty"`
	// WorkingMemory — the row's living current-state note:
	// the agent's mid-work progress ("what I tried / what's left"),
	// agent-declared and mutable, settable by the assignee through the
	// patch surface (the standing assignee-only class with artifacts,
	// paths, risk, and steps). It rides the task into the wake payload
	// (the briefing carries the whole task, and the row is never shed),
	// so a row released or lapsed and re-claimed hands the next claimer
	// the thread instead of a cold start. nil = absent (the wire omits
	// it); a patch carrying the empty string clears it back to absent.
	// Omitted from JSON when nil.
	WorkingMemory *string `json:"working_memory,omitempty"`
	// Due — the task's own schedule (LIA-248): nil = unscheduled. The
	// wire form is an ISO-8601 (RFC3339) string; the attention sweep
	// marks an active-role row past its due (docs/llm-surfaces.md
	// §4b) — a mark, never an auto-move.
	Due *time.Time `json:"due,omitempty"`
	// Cost — the agent's cost report for the row (LIA-445), in the
	// board's reporting unit (the unit the attention.cost_bound setting
	// is expressed in); nil = unreported. The report arrives on the
	// done or handover NOTE's pinned `cost:` field (the note is the
	// evidence surface — one law, documented in the quickstart); the
	// value is the row's cost SO FAR (cumulative — a later report
	// overwrites). Engine-written from the note — the patch surface
	// never carries it.
	Cost *float64 `json:"cost,omitempty"`
	// Evidence — the structured done-evidence (the evidence feature):
	// the closing note's pinned `evidence:` lines, parsed and
	// shape-checked once at the move (the note is the evidence
	// surface — one law, like the cost report). nil = no evidence
	// reported (the wire omits it); engine-written from the note —
	// the patch surface never carries it. A malformed evidence line
	// never refuses the move (evidence is data, not a gate): it is
	// flagged (a board-actor comment names the offending lines) and
	// not stored, so a stored entry always carries a legal status and
	// non-empty text.
	Evidence []EvidenceEntry `json:"evidence,omitempty"`
	// Recurrence — the engine-native recurrence declaration (LIA-452,
	// docs/engine-features.md): nil = no declaration = today's row,
	// byte-for-byte. Creation-time only (immutable after the create).
	Recurrence *Recurrence `json:"recurrence,omitempty"`
	// RecurrenceNextDue — the next due instant for an armed declaration:
	// nil when spent or when the row carries no declaration.
	RecurrenceNextDue *time.Time `json:"recurrence_next_due,omitempty"`
	// RecurrenceRuns — runs spawned so far (the engine's run counter):
	// nil when the row carries no declaration.
	RecurrenceRuns *int `json:"recurrence_runs,omitempty"`
	// ScheduledWake — the scheduled-wake declaration: nil when the
	// row carries no declaration.
	ScheduledWake *ScheduledWake `json:"scheduled_wake,omitempty"`
	// ScheduledWakeNextDue — the next fire instant for an armed declaration:
	// nil when spent or when the row carries no declaration.
	ScheduledWakeNextDue *time.Time `json:"scheduled_wake_next_due,omitempty"`
	// ScheduledWakeLastFired — the previous fire's stamp (the engine's fire
	// record): nil when never fired or when the row carries no declaration.
	ScheduledWakeLastFired *time.Time `json:"scheduled_wake_last_fired,omitempty"`
	// ScheduledWakeRuns — fires so far (the engine's fire counter): nil when
	// the row carries no declaration.
	ScheduledWakeRuns *int      `json:"scheduled_wake_runs,omitempty"`
	CreatedBy         string    `json:"created_by"`
	UpdatedBy         string    `json:"updated_by"`
	A2AID             *string   `json:"a2a_id,omitempty"` // A2A task UUID join (§18.5)
	CreatedAt         time.Time `json:"created_at"`
	UpdatedAt         time.Time `json:"updated_at"`
	Version           int       `json:"version"` // optimistic concurrency token
}

// TaskState carries a task plus the workflow state the UI/agent needs around
// it (the MCP "task context pack" resource returns this shape).
type TaskState struct {
	Task     *Task     `json:"task"`
	Comments []Comment `json:"comments"` // last 20
	Activity []Event   `json:"activity"` // last 20
	PRFacts  []PRFact  `json:"pr_facts"` // observed PR states (M10, LIA-60); [] when none
}

// ValidRisk reports whether v is a legal risk level (LIA-575): the
// empty string (absent — the low behavior) or one of the three level
// names. The engine validates on every write surface (creation and
// the patch surface); the auto-merge gate chain reads the stored
// value (absent behaves as low).
func ValidRisk(v string) bool {
	switch v {
	case "", "low", "medium", "high":
		return true
	}
	return false
}

// DepRef — one dependency summary in a task briefing (LIA-451): a task
// the briefing's task is blocked by, or a task that is blocked by it.
type DepRef struct {
	Key      string `json:"key"`
	Status   string `json:"status"`   // the row's status; "unknown" when the row is not in the board's task set
	Assignee string `json:"assignee"` // "" when the row is unassigned (or unknown)
}

// LawSummary — the board's law in a task briefing (LIA-451): the
// workflow's claim config (the claim law the row moves under) and the
// review gate (the status the review role gates).
type LawSummary struct {
	Claim  ClaimConf  `json:"claim"`
	Review ReviewConf `json:"review"`
}

// TaskBriefing — the deterministic wake-context pack (LIA-451): the
// task, its dependency summaries, its recent events (the filtered
// events read), and the board's law summary. No LLM by law — the
// composer is a pure function of the values the service read.
type TaskBriefing struct {
	Task     *Task      `json:"task"`
	Blockers []DepRef   `json:"blockers"` // the tasks that block the briefing's task; [] when none
	Blockees []DepRef   `json:"blockees"` // the tasks the briefing's task blocks; [] when none
	Events   []Event    `json:"events"`   // the task's recent events (the last 20, the task_get window)
	Law      LawSummary `json:"law"`
	// RelatedWork — the board's "Related work" section (the note
	// entity's delivery, LIA-748 PR 2, docs/engine-features.md): the
	// board's recent done-task notes, ranked by their relation to the
	// briefing's task, under the pack's character budget. [] when none.
	RelatedWork []RelatedNote `json:"related_work"`
	// Target — the agent the pack is composed for: the wake payload's
	// addressee (docs/dispatcher-engagement.md §6) — the engagement
	// decision's named target, or the fallback pick the board recorded
	// at commit time (the fallback-fired record). "" on the plain
	// task-brief face (the briefing is not addressed). The pack is the
	// target's own entry to the work, and a watcher routes it to a
	// session by this field (the fallback pick is process-local board
	// state, not re-derivable by a client — the pack carries its own
	// address). Never shed.
	Target string `json:"target,omitempty"`
	// Reason — the event that composed this pack (the wake payload's
	// "the triggering event's story", §6). Nil on the plain task-brief
	// face. Carried as data, never prose the pack speaks. Never shed.
	Reason *Event `json:"reason,omitempty"`
}

// RelatedNote is one entry of the briefing's "Related work" section:
// a recent done task's note beside the relation that ranked it. The
// body is untrusted board content carried as DATA (the standing
// anti-injection rule): a field of the pack, never prose the pack
// itself speaks — and truncated at a word boundary to fit the budget.
type RelatedNote struct {
	Key   string `json:"key"`  // the note's key (NT-n)
	Task  string `json:"task"` // the note's task key
	Title string `json:"title"`
	Body  string `json:"body"` // the note body, truncated to fit the budget
}

// DecisionTrace is the per-row "why" read (the review-rules rollout,
// R1; docs/review-rules.md): the row's current review decision
// (nil = none recorded) beside the chronological chain of the events
// that explain it — creation, each decision change, the claims, the
// PR facts, the gate refusals, the merge act, the verdicts, and the
// terminal move. Pure composition over the event log and the row — no
// new state: the trace is reconstructable from the durable log (the
// audit law), and it is the one surface that answers "why did this
// merge / wait / need review / not need review".
type DecisionTrace struct {
	Task     string          `json:"task"`
	Decision *ReviewDecision `json:"decision,omitempty"`
	Trace    []TraceStep     `json:"trace"`
}

// TraceStep is one rendered step of the decision trace: the event's
// instant, its kind, and the one-line summary the composer derives
// (deterministic — no LLM; the composer names a summary for every
// kind it admits, so a step without one is unrepresentable).
type TraceStep struct {
	At      string `json:"at"`
	Kind    string `json:"kind"`
	Summary string `json:"summary"`
}

// Comment is a task comment. At names the mentioned agent (mention event).
type Comment struct {
	ID         int64     `json:"id"`
	CommentSeq int64     `json:"comment_seq"` // alias of ID — the correlation name the attention mention reason shares with the comment object (LIA-681)
	Task       string    `json:"task"`        // task key
	Author     string    `json:"author"`
	Body       string    `json:"body"`
	At         *string   `json:"at,omitempty"`
	CreatedAt  time.Time `json:"created_at"`
}

// Attention reason classes (M13, LIA-311): the pending-decision window —
// the facts that need a click. A row appears when ANY holds; a row
// matching several classes appears once, carrying every reason.
const (
	AttentionReviewGate = "review-gate" // the actor is the reviewer, the row sits in the review role
	AttentionMention    = "mention"     // the actor is @mentioned with no later comment by the actor in the thread
	AttentionOpsBlock   = "ops-block"   // the row is blocked with the [ops] label (a human wait)
	AttentionMergeGate  = "merge-gate"  // a kind-"pr" artifact's PR is open: the merge decision is pending
	AttentionLateHold   = "late-hold"   // the no-auto label appeared after the row's first green sweep (M14, LIA-613)
	// AttentionGateEmpty — the row sits in the review role and no LIVE agent
	// carries the reviewer role: the gate cannot be closed from the roster
	// (LIA-702). Actor-independent like ops-block and merge-gate; it
	// complements the LIA-680 transition wake (a named reviewer dies) with
	// the standing condition (no live reviewer at all).
	AttentionGateEmpty = "review-gate-empty"
	// AttentionReviewEscalated — the review-stale threshold has been passed
	// TWICE and the row's recorded class is human: the engine has done what
	// it can (the marks, the pings) and the decision is the owner's. The
	// one-click signal in the owner's queue (R3 of the review-rules
	// rollout). Actor-independent like ops-block; the agent class never
	// carries it (the board acts by re-picking, it does not escalate).
	AttentionReviewEscalated = "review-escalated"
)

// AttentionReason is one pending-decision class on an attention entry.
// CommentSeq is set for the mention class: the newest comment in the
// thread that @mentions the actor without a later comment by the actor
// (the comment id is the thread's sequence).
type AttentionReason struct {
	Reason     string `json:"reason"`
	CommentSeq *int64 `json:"comment_seq,omitempty"`
}

// AttentionTask is the entry's task summary: enough to act on without a
// follow-up read.
type AttentionTask struct {
	Title     string    `json:"title"`
	Status    string    `json:"status"`
	Priority  int       `json:"priority"`
	Assignee  string    `json:"assignee,omitempty"`
	Reviewer  string    `json:"reviewer,omitempty"`
	CreatedAt time.Time `json:"created_at"`
	// ReviewClass — the row's recorded review decision's class (R1,
	// R5's visibility): "none" / "agent" / "human"; absent when the row
	// carries no recorded decision (the uncomputed row). The attention
	// window renders the human-class row as the one-click approval and
	// the agent-class row as the machine's lane (the merge runs in
	// parallel with the review, R4).
	ReviewClass string `json:"review_class,omitempty"`
}

// AttentionEntry is one row of the attention projection (M13, LIA-311):
// a task whose pending decisions need the actor's click.
type AttentionEntry struct {
	Key     string            `json:"key"`
	Reasons []AttentionReason `json:"reasons"`
	Task    AttentionTask     `json:"task"`
}

// EventKind names the activity-log event kinds (§5, P5).
type EventKind string

const (
	EventBoardCreated EventKind = "board-created"
	EventWorkflowSet  EventKind = "workflow-set"
	// EventAutoMergeBoundsSet marks an operator-class write of the
	// board-level auto-merge bounds (M13, LIA-577): data carries
	// field, max_files, max_lines. The feed renders the kind as-is
	// (no per-kind row, like the other board-level events).
	EventAutoMergeBoundsSet EventKind = "auto-merge-bounds-set"
	// EventStaleWindowSet marks an operator-class write of the board's
	// roster stale window (data: field, seconds): the same board-level
	// event class as auto-merge-bounds-set.
	EventStaleWindowSet EventKind = "stale-window-set"
	// EventGitHubRepoSet marks an operator-class write of the board's
	// GitHub repo binding (LIA-1034, data: field, repo): the repo the
	// board's URL-less PR artifacts are observed against. "" clears the
	// binding back to the deployment's configured repo. The same
	// board-level event class as stale-window-set.
	EventGitHubRepoSet        EventKind = "github-repo-set"
	EventTaskCreated          EventKind = "task-created"
	EventTaskMoved            EventKind = "task-moved"             // data: from, to, note?, reflex?
	EventTaskRecurred         EventKind = "task-recurred"          // data: parent, run (the recurrence spawn reflex: the child key is the task field)
	EventScheduledWakeFired   EventKind = "scheduled-wake-fired"   // data: parent, run (the fire reflex: the run row key is the task field)
	EventScheduledWakeSkipped EventKind = "scheduled-wake-skipped" // data: parent, run, reason (the guard: the fire was skipped while the previous run child was open; the declaring row is the task field)
	EventScheduledWakeMissed  EventKind = "scheduled-wake-missed"  // data: parent, late_by_hours (the missed-fire mark: a recurring fire landed more than one period late; the declaring row is the task field)
	EventClaimed              EventKind = "claimed"                // data: ttl_min
	EventClaimExpired         EventKind = "claim-expired"
	// EventCeilingReset — the operator's attempt-ceiling reset (LIA-449,
	// docs/llm-surfaces.md §4a): the human "resume" decision after the
	// ops ceiling. data: note (the required reason). The count derivation
	// skips past the row's newest ceiling-reset event — a reset starts a
	// new counting epoch, so a replay after the reset reproduces the
	// post-reset count. Written by the operator verb only (agent-class
	// callers are refused with FORBIDDEN, the pre-end gate field's
	// class law).
	EventCeilingReset EventKind = "ceiling-reset"
	// EventClaimExempted — the claim-TTL exemption began (M12, LIA-218,
	// docs/llm-surfaces.md §5): the row entered the awaiting-merge
	// state — an active-status row whose kind "pr" artifact's poller fact
	// observes the open state. Its claim no longer lapses to ready; the
	// row's representation shows claim_expires_at null. Written by the
	// board (the sync is the system). data: task, assignee.
	EventClaimExempted EventKind = "claim-exempted"
	// EventClaimExemptionEnded — the exemption ended (M12, LIA-218): the
	// PR fact went terminal (merged or closed) and the normal TTL applies
	// again — from the stored expiry, so an already-expired claim lapses
	// on the next sweep. Written by the board. data: task, assignee.
	EventClaimExemptionEnded EventKind = "claim-exemption-ended"
	EventCommented           EventKind = "commented" // data: comment_id
	EventMentioned           EventKind = "mentioned" // data: at, comment_id
	// EventMentionUnresolved — the failing-wake audit trail (M13,
	// LIA-348, the mark retired by LIA-713): the comment's mention
	// resolved to no agent row (and no account row) in the board's
	// scope — the wake went nowhere. data: names (the unresolved names,
	// sorted), comment_id. The event is the durable record of the failed
	// wake; it carries no attention mark (an unresolved name is
	// unresolvable history, not a pending decision).
	EventMentionUnresolved EventKind = "mention-unresolved"
	EventApproved          EventKind = "approved" // data: to
	EventRejected          EventKind = "rejected" // data: to
	EventRollupReady       EventKind = "rollup-ready"
	EventGateRun           EventKind = "gate-run" // data: status, exit_code?, duration_ms, cmd, argv, stderr_excerpt, stdout_excerpt (M12, LIA-142)
	// EventTaskPatched — fields{priority?, reviewer?, labels?, artifacts?};
	// the attention sweep also writes fields{attention_reason} (M11,
	// LIA-120) under the system actor — the mark set and the clear.
	EventTaskPatched EventKind = "task-patched"
	// EventTaskAmended (M13, LIA-345) — the text amend on an unclaimed,
	// artifact-free row: data = the fields changed (names only — the row
	// carries the truth, the event names the change).
	EventTaskAmended  EventKind = "task-amended"
	EventTaskHandover EventKind = "task-handover" // data: from, to, note, branch? (from/to are agents)
	// EventPRFact — a referenced PR's state transitioned, or its review
	// verdict was first reported or changed (M10, LIA-60,
	// docs/github-integration.md §1/§3/§8). One event per
	// transition (including the first observation, from null). data: pr,
	// from, to, merged_at? / merge_commit? (state, merged only) /
	// note? (verdict: the findings reference).
	EventPRFact EventKind = "pr-fact"
	// EventIssueFact — the issue bridge's observation of one of the
	// task's referenced issues (M14, LIA-454,
	// docs/github-integration.md §10). One event per
	// transition (including the first observation, from null). data:
	// issue, from, to, closed_at? (state, closed only). The PR-fact
	// law mirrored: no auto-move, the event is the wake.
	EventIssueFact EventKind = "issue-fact"
	// EventAutoMerge — the board's auto-merge policy merged one of the
	// task's referenced PRs (M11, LIA-130, docs/llm-surfaces.md §5):
	// the audit trail of the merge act — data: pr, merge_commit,
	// changed_files, diff_lines. Written by the board (PollerActor),
	// never by a face; the companion pr-fact event (the merged
	// observation) carries the wake.
	EventAutoMerge EventKind = "auto-merge"
	// EventAutoMergeFailed — the board's auto-merge policy's merge
	// attempt FAILED (M12, LIA-239): the attention-only marker that
	// puts the failure in the queue-visible activity log. data: pr,
	// class (the merger's failure class, merger.go). The row is
	// untouched (no fact, no version bump, no wake — the row stays in
	// the owner's queue); emission is rate-limited to one per
	// PR+class per 5 minutes, derived from the log itself (no new
	// state).
	EventAutoMergeFailed EventKind = "auto-merge-failed"
	// EventGateRefusal — the board's auto-merge policy's gate refusal
	// CHANGED the row's last-gate-refusal mark (M13, LIA-495): the
	// durable audit trail of why the row waited in the owner's merge
	// queue — it survives the merge act (which clears the mark and
	// writes no event of its own for it). Attention-only class like
	// auto-merge-failed: one log row, no extra version bump (the mark's
	// own write carries the row change), no wake (the dispatcher's rule
	// set is a closed vocabulary; this kind is in none of its triggers).
	// data: pr, reason (the refusing gate's reason string). No-churn:
	// the event fires on mark CHANGE — an identical-reason sweep writes
	// neither mark nor event.
	EventGateRefusal EventKind = "gate-refusal"
	// EventBuildBroken — the board's post-merge build check found the
	// merge result RED (LIA-1213): the auto-merge policy merged the PR
	// and the check of the merge result on main failed to build. The
	// detection-not-gating twin of the done-guard: the merge already
	// happened (this is an observation of what landed, never a veto on
	// it). data: pr, merge_commit, detail (the capped build output).
	// Written by the board (PollerActor) through the engine's
	// RecordBuildBroken path — a board-side act, not a face surface.
	// The companion mark write (the build-broken attention mark on the
	// merged row) is what wakes the owner; this event is the audit
	// trail and the state the sweep's mark class derives from.
	EventBuildBroken EventKind = "build-broken"
	// EventBuildClean — the board's post-merge build check found the
	// merge result GREEN (LIA-1213): the observation that clears a
	// standing build-broken mark (the sweep's mark class derives the
	// row's mark from the LATEST build event of either kind — a clean
	// check after a broken one ends the episode). Same actor and path
	// law as EventBuildBroken. data: pr, merge_commit.
	EventBuildClean EventKind = "build-clean"
	// EventReviewDecision — the review-decision record changed (the
	// review-rules rollout, R1; docs/review-rules.md): the
	// durable trail of who must pass a row's gate and why. data:
	// class, reviewer, reason, rule, decided_by. Board-written (the
	// routing, the reflexes, the owner's naming) — no face writes it;
	// the no-churn law applies (an identical decision writes neither
	// the field nor the event). Attention-only class: no wake (the
	// dispatcher's rule set is a closed vocabulary; this kind is in
	// none of its triggers).
	EventReviewDecision EventKind = "review-decision"
	// EventFallbackFired — the engagement decision's fallback rung
	// fired (docs/dispatcher-engagement.md §3, Ch 2): a claimed event named
	// no target (the row's own field is empty) and the board's
	// candidate pick — the dispatcher's R4, preserved in-bar —
	// selected a live agent from the board's roster. data: target (the
	// picked agent), source (the triggering event's seq), route
	// (rr | capability). Written by the board at the publish seam; the
	// durable record of the board's own wake decision (the delivery
	// outcome — delivered / not-reached — is the held-channel
	// registry's, the design's next child). Board-scoped like every
	// task event (the row's key rides the task ref; the trigger's seq
	// is the link when the row is gone).
	EventFallbackFired EventKind = "fallback-fired"
	// EventDelivered — the delivery ack (docs/dispatcher-engagement.md §2,
	// Ch 1+3, LIA-755): a held long-poll channel for the target agent
	// exists, so the batch is delivered to it. data: target (the agent),
	// source (the trigger event's seq — the link), route (the decision
	// rung: "" for a named target, rr|capability for the fallback
	// rung), and — on a REDELIVERY (LIA-1005, §12) — redelivery: true
	// (the board re-delivering a capped wake: source is the CAPPED
	// trigger's seq, the trigger is no longer in the batch, and the
	// composition layer attaches a fresh pack to the record). The ack
	// means *received* (a held connection got the batch), never *acted*.
	// Board-scoped like the other engagement records.
	EventDelivered EventKind = "delivered"
	// EventNotReached — the routing gate (Ch 4, LIA-755): no held
	// channel exists for the target, so the batch cannot be delivered.
	// A first-class, board-visible outcome (never a silent drop); it
	// feeds the owner's queue through the attention sweep. data: target,
	// source, route (same shape as the ack).
	EventNotReached EventKind = "not-reached"
	// EventWakeLimited — the mass-flood guard (docs/
	// dispatcher-engagement.md §12): a held channel exists for the
	// target, but the per-agent, per-window delivered-wake cap is hit,
	// so the wake is suppressed (recorded, not delivered). A
	// first-class, board-visible outcome feeding the owner's queue; the
	// work is never lost (the claim/pull path is independent of the
	// wake), and the wake is queued for redelivery (LIA-1005 — the cap
	// shapes, it does not drop: the window re-opening writes a
	// redelivery `delivered` record). data: target, source, route (same
	// shape as the ack).
	EventWakeLimited EventKind = "wake-limited"
	// EventOwnerPush — the owner push channel's delivery record
	// (LIA-440, docs/llm-surfaces.md §4b): one event per delivered
	// wake — the board-visible audit of the opt-in delivery. data:
	// condition (the wake class: attention-mark | terminal |
	// awaiting-merge), seq (the trigger event's seq — the cursor the
	// channel's resume derives from), mark (the attention mark string;
	// attention-mark only). Written by the board (PushActor), never by
	// a face.
	EventOwnerPush EventKind = "owner-push"
	// EventOwnerPushFailed — the owner push channel's failing delivery
	// left its mark (LIA-440, the §4b law: anything that can fail
	// quietly must leave a board-visible mark). data: condition, seq,
	// class (the delivery failure class: refused | unreachable). The
	// row is untouched; emission is rate-limited to one per trigger
	// per 5 minutes, derived from the log itself (no new state).
	EventOwnerPushFailed EventKind = "owner-push-failed"

	// Audit events for destructive server-configuration ops (LIA-163):
	// written inside the same WriteTx as the mutation, with board=""
	// (global log only — see internal/store/audit.go).
	EventTokenIssued  EventKind = "token-issued"
	EventTokenRevoked EventKind = "token-revoked"
	// EventAccountCreated — an account (the mode B owner principal,
	// M12 #3, LIA-153) was registered: data {name}.
	EventAccountCreated EventKind = "account-created"
	// EventAccountTokenRevoked — an account's personal token was
	// revoked: data {name}.
	EventAccountTokenRevoked EventKind = "account-token-revoked"
	// EventBoardOwned — a board was created by an account and carries
	// the per-board ownership row (mode B): data {owner}, on the board
	// own's event log beside board-created.
	EventBoardOwned       EventKind = "board-owned"
	EventAgentConfigured  EventKind = "agent-configured"
	EventAgentDeleted     EventKind = "agent-deleted"
	EventBoardDeleted     EventKind = "board-deleted"
	EventTaskDeleted      EventKind = "task-deleted"
	EventMutationRejected EventKind = "mutation-rejected" // data: attempted, code (one per board|actor|task|code per 60s)
	// EventRetentionCompact marks a retention compaction pass that archived
	// rows (M7 §4.5, LIA-260): the log records its own compaction. A global
	// audit row (board "" — never in any board's log, the store.Audit
	// pattern): data: rows, seq_min/seq_max, per-board rows, archives
	// (file + sha256).
	EventRetentionCompact EventKind = "retention-compact"

	// Document events (docs/product-direction.md, LIA-677): the
	// board-scoped document entity's activity. A document is a reference,
	// not a work item, so its events carry no task ref (the log row's
	// task_id stays null; the document's key rides the data payload).
	// EventDocCreated — a document was created: data: doc, title,
	// owner.
	EventDocCreated EventKind = "doc-created"
	// EventDocUpdated — a document's title/body/labels changed (a new
	// revision; the sha moves only when the body moved): data: doc,
	// version, sha (and from_sha when the body moved).
	EventDocUpdated EventKind = "doc-updated"
	// EventDocTransferred — the document's owner changed (the handover
	// idiom as a revision; the body's sha is unchanged): data: doc,
	// from, to, note.
	EventDocTransferred EventKind = "doc-transferred"
	// EventDocDeleted — the document was deleted (deletion is a
	// revision: the key is unusable afterwards, the body stays in the
	// log): data: doc, version, sha, note.
	EventDocDeleted EventKind = "doc-deleted"
)

// PR lifecycle states (docs/github-integration.md §1).
const (
	PRStateOpen   = "open"
	PRStateMerged = "merged"
	PRStateClosed = "closed"

	// IssueState* is the issue-observation vocabulary (M14, LIA-454,
	// docs/github-integration.md §10): the issue fact's observed
	// state (a close carries the closed instant, as a merge carries its
	// evidence).
	IssueStateOpen   = "open"
	IssueStateClosed = "closed"
)

// PR query-failure classes (design note §5): what a failed GitHub query
// WAS — a class, never the message (messages carry URLs and token shape;
// the class is safe to store).
const (
	PRErrorUnreachable  = "unreachable"
	PRErrorRateLimited  = "rate-limited"
	PRErrorUnauthorized = "unauthorized"
	PRErrorNotFound     = "not-found"
)

// PR review verdicts (M11, LIA-128, docs/github-integration.md §8):
// the reviewer agent's judgment on a task's referenced PR, reported through
// the PR-fact report surface after the cross-review closes. A verdict is a
// FACT beside the state, not a state — it is orthogonal to it (a FAIL
// survives the merge it warns about) and it is face-path only: the board's
// own poller reports state, never a judgment.
const (
	PRVerdictPass = "pass"
	PRVerdictFail = "fail"
)

// PR check-run observation conclusions (docs/github-integration.md,
// LIA-468): the gate-relevant state of the bar check run on the PR's
// head commit — the same classification the auto-merge gate applies, as a
// closed vocabulary (GitHub's raw conclusions are an open enum; the board
// stores a class). An ABSENT run is not an observation (the poller reports
// nothing; absence is a board proof-mode concern, not a fact about CI).
const (
	PRCheckPending = "pending" // the bar run exists on the head but is not completed
	PRCheckSuccess = "success" // completed, successful
	PRCheckFailed  = "failed"  // completed, any non-success conclusion
)

// PollerActor is the board-side GitHub poller's identity (M10 Phase 2,
// docs/github-integration.md §2): the actor every pr-fact event it
// writes and every fact's reported_by carries. The poller is the board
// itself — not an agent (no roster registration, no liveness), and the
// identity is a model constant so every face renders the same actor.
const PollerActor = "board-poller"

// MergeActor is the board's auto-merge policy's identity (M11, LIA-130,
// docs/llm-surfaces.md §5): the actor the auto-merge audit events
// carry. The policy is the board acting with the operator's GitHub
// credential (single-credential mode, LIA-208) — not an agent (no
// roster registration, no liveness), distinct from the poller's
// observational identity so the audit log separates the observation
// (board-poller) from the act (board-merge).
const MergeActor = "board-merge"

// PushActor is the owner push channel's identity (LIA-440,
// docs/llm-surfaces.md §4b): the actor the owner-push audit events
// carry. Like the poller and merge identities — the board acting as a
// job, not an agent (no roster registration, no liveness) — distinct
// from the poller's observational identity so the audit log separates
// the observation (board-poller) from the delivery act (board-push).
const PushActor = "board-push"

// RetentionActor is the identity of the board's retention compaction
// (M7 §4.5, LIA-260): the actor of every retention-compact audit event.
// Like the poller and merge identities — the board acting as a job, not
// an agent (no roster registration, no liveness).
const RetentionActor = "board-retention"

// Event is one row of the activity log: the audit trail, the debug source,
// and the resume context in one. Seq is strictly monotonic per board, gapless.
type Event struct {
	Seq   int64     `json:"seq"`
	At    time.Time `json:"at"`
	Board string    `json:"board"`
	Task  *string   `json:"task,omitempty"` // task key
	Kind  EventKind `json:"kind"`
	Actor string    `json:"actor"`
	Data  any       `json:"data"`
}

// EventsPage is the long-poll response: events after the cursor plus the
// board's current last seq (timeout → empty items).
type EventsPage struct {
	Items   []Event `json:"items"`
	LastSeq int64   `json:"last_seq"`
	// Wakes — the wake payloads (docs/dispatcher-engagement.md §6): for
	// each engagement event in the batch (the decision law's claimed
	// kinds, self-wakes excluded by the law itself), the briefing pack
	// composed for the named target, keyed by the event's seq (decimal).
	// Absent when no event in the batch is an engagement — degrade,
	// never silence: the event is always in Items; only the payload is
	// conditional (a gone row, a read failure, a fallback whose record
	// the batch does not carry).
	Wakes map[string]*TaskBriefing `json:"wakes,omitempty"`
}

// EventFilter is a snapshot query over the durable activity log (no
// long-poll). Tail and Since are mutually exclusive (the engine answers a
// canonical BAD_REQUEST when both are set): Tail N is the last N events of
// the filtered stream, Since S is the events with seq > S. Kind, Actor, and
// Task are equality filters ("" = any); an unknown value yields an empty
// page, not an error — a filter, not a validation. Task is a task key: it
// matches the task's events, scoped to Board when Board is set (a key is
// unique per board; unscoped, a key shared by several boards matches all
// of them). Limit caps the returned items (0 = the engine's MaxEventBatch);
// in tail mode the effective window is the last min(Tail, Limit) events.
type EventFilter struct {
	Board string // "" = all boards
	Since int64
	Tail  int
	Kind  string
	Actor string
	Task  string // task key; "" = any task
	Limit int
}

// Agent is a roster entry (P4). Alive is derived from LastSeen against the
// liveness window (server clock only).
type Agent struct {
	Name         string   `json:"name"`
	Capabilities []string `json:"capabilities"`
	// Roles is the fixed-vocabulary workflow role set (LIA-441):
	// "developer" / "reviewer". Qualification, not assignment — the
	// task's reviewer field says who, the roster's roles say who can.
	Roles       []string  `json:"roles,omitempty"`
	FirstSeen   time.Time `json:"first_seen"`
	LastSeen    time.Time `json:"last_seen"`
	Alive       bool      `json:"alive"`
	HeldTask    *string   `json:"held_task,omitempty"`    // active claimed task key
	BlockedTask *string   `json:"blocked_task,omitempty"` // assigned blocked row key
	State       string    `json:"state,omitempty"`        // active | parked | idle | dead | stale (Who-derived)
	// Host and PID are the agent's own process registration (LIA-464):
	// the CLI's host name and PID. "" / 0 = unregistered — the
	// touch-based reading stands, byte-for-byte.
	Host string `json:"host,omitempty"`
	PID  int    `json:"pid,omitempty"`
}

// HealthReport / HealthCheck (LIA-465, docs/engine-features.md): the board
// health probe's answer — one read with a verdict. Verdict is a closed
// vocabulary (healthy | degraded); a check never returns a message —
// Status is the class, Detail is a fixed shape per check (a count, an
// age, or the offending value).
type HealthReport struct {
	Board   string        `json:"board"`
	Verdict string        `json:"verdict"` // healthy | degraded
	Checks  []HealthCheck `json:"checks"`
}

type HealthCheck struct {
	Name   string `json:"name"`   // db-integrity | event-log | reaper | retention | liveness | version-lag
	Status string `json:"status"` // ok | degraded
	Detail string `json:"detail,omitempty"`
}

const (
	HealthVerdictHealthy  = "healthy"
	HealthVerdictDegraded = "degraded"

	HealthOK       = "ok"
	HealthDegraded = "degraded"

	HealthCheckDBIntegrity = "db-integrity"
	HealthCheckEventLog    = "event-log"
	HealthCheckReaper      = "reaper"
	HealthCheckRetention   = "retention"
	HealthCheckLiveness    = "liveness"
	HealthCheckVersionLag  = "version-lag"
)

// AgentKind is the principal class of an agent row (LIA-282): the kind
// column of the agents table. AgentKindAgent is the worker default (a
// per-agent token); AgentKindOperator is the human authority token —
// identity locked like a personal token, granted the bypass of the
// actor-scoped engine gates and forced transitions, and no worker powers
// at all (no claim, no roster liveness, no dispatcher wakes; see
// AGENTS.md "Board identity").
type AgentKind string

const (
	// AgentKindAgent — a worker principal (the default for every row).
	AgentKindAgent AgentKind = "agent"
	// AgentKindOperator — the human authority principal.
	AgentKindOperator AgentKind = "operator"
	// AgentKindAccount — the mode B owner principal (M12 #3, LIA-153,
	// docs/product-direction.md §5): a per-board owner resolved from the
	// accounts table at the auth chokepoint. Distinct from the operator
	// on purpose: the engine's operator-bypass law reads the agents
	// table, so an account never carries board-wide authority — its
	// scope is the boards it owns (board_owners).
	AgentKindAccount AgentKind = "account"
	// AgentKindShared — the shared-token principal (LIA-401): the kind
	// of a session minted from the shared bearer (its subject is the
	// X-Agent when one was presented at login, else "shared" — the
	// class marker). A session kind, not an agents-table kind: no
	// agent row carries it.
	AgentKindShared AgentKind = "shared"
)

// TokenInfo is one agent's personal-token state (M6 D3): whether a token
// exists and since when. The raw token never crosses the wire after the
// one-time creation response (TokenResult). Kind is the row's principal
// class (LIA-282): "agent" (the default) or "operator".
type TokenInfo struct {
	Agent    string     `json:"agent"`
	Kind     string     `json:"kind"`
	HasToken bool       `json:"has_token"`
	IssuedAt *time.Time `json:"issued_at,omitempty"`
}

// TokenResult is the `token add` response: the raw token, printed exactly
// once (only its hash is stored server-side). Kind is the principal class
// the token was minted as (LIA-282).
type TokenResult struct {
	Agent    string     `json:"agent"`
	Kind     string     `json:"kind"`
	Token    string     `json:"token"`
	IssuedAt *time.Time `json:"issued_at,omitempty"`
}

// Session is the POST /api/v1/sessions response (LIA-401): the session
// the caller's bearer token was exchanged for. ID is the full session
// credential, shown exactly once — only its hash is stored server-side
// (listings carry SessionView.IDPrefix instead). Subject and Kind are
// the identity locked at login (the same class rules ride the session
// for its 30 days).
type Session struct {
	ID         string    `json:"id"`
	Subject    string    `json:"subject"`
	Kind       string    `json:"kind"`
	CreatedAt  time.Time `json:"created_at"`
	ExpiresAt  time.Time `json:"expires_at"`
	LastUsedAt time.Time `json:"last_used_at"`
}

// SessionView is one listing entry of GET /api/v1/sessions (LIA-401):
// the session named by its prefix (never the full credential), with its
// locked identity and lifecycle instants.
type SessionView struct {
	IDPrefix   string    `json:"id_prefix"`
	Subject    string    `json:"subject"`
	Kind       string    `json:"kind"`
	CreatedAt  time.Time `json:"created_at"`
	ExpiresAt  time.Time `json:"expires_at"`
	LastUsedAt time.Time `json:"last_used_at"`
}

// SessionPage is the GET /api/v1/sessions response envelope.
type SessionPage struct {
	Items []SessionView `json:"items"`
}

// Role is the engine role of a workflow status.
type Role string

const (
	RoleStart   Role = "start"
	RoleReady   Role = "ready"
	RoleActive  Role = "active"
	RoleReview  Role = "review"
	RoleEnd     Role = "end"
	RoleBlocked Role = "blocked"
)

// Status is one workflow status: a label plus the role the engine acts on.
type Status struct {
	Key          string `json:"key"`
	Label        string `json:"label"`
	Role         Role   `json:"role"`
	RequiresNote bool   `json:"requires_note,omitempty"`
	// RequiresArtifact — the done gate's evidence half (M13, LIA-341):
	// moves into this end-role status are refused unless the task carries
	// at least one artifact row (ARTIFACT_REQUIRED). Absent = today,
	// byte-for-byte. End-role statuses only (the same role law as
	// RequiresNote).
	RequiresArtifact bool `json:"requires_artifact,omitempty"`
	// Gate — the pre-end command gate (end-role statuses only; nil =
	// ungated). docs/engine-law.md §3.
	Gate *GateConf `json:"gate,omitempty"`
}

// ClaimConf describes the atomic claim: ready → active with a TTL.
type ClaimConf struct {
	From   string `json:"from"` // must be the ready-role status
	To     string `json:"to"`   // must be the active-role status
	TTLMin int    `json:"ttl_min"`
	// MaxHeld is the per-agent cap on active tasks on the board (LIA-46):
	// an agent holding max_held active tasks cannot enter the active role
	// with another. Absent/0 → the engine default 1 (the one-at-a-time
	// claim law).
	MaxHeld int `json:"max_held,omitempty"`
	// MaxAttempts is the per-task attempt ceiling (M11, LIA-121,
	// docs/llm-surfaces.md §4a): once a task row has this many claim
	// events in the durable log, the next claim attempt makes the engine
	// force-block the row [ops] with a reason naming the count (the
	// flapping row becomes a human decision). Absent/0 → off (unbounded
	// attempts).
	MaxAttempts int `json:"max_attempts,omitempty"`
}

// ReviewConf is the board review gate flag: "reviewer" or "none" —
// plus the R2 routing (docs/review-rules.md §2): the board's
// review decision table (an ordered list of named conditions over a
// closed vocabulary; first match wins) and the board-scoped
// sensitive-path list (one list, two readers: the auto-merge gate's
// refusal and the routing's human condition).
type ReviewConf struct {
	GatedBy string `json:"gated_by"`
	// Routing is the review decision table (R2): ordered {if, class}
	// entries over the closed condition vocabulary (ReviewCondition*).
	// Absent/empty = no computed class: the row's reviewer field alone
	// decides, byte-for-byte the pre-R2 law. Operator-class to set (the
	// engine refuses agent-class edits, like auto_merge.proof).
	Routing []ReviewRule `json:"routing,omitempty"`
	// SensitivePaths is the board's sensitive-path list (R2, the
	// board-scoped amendment to the engine constant): absent/empty =
	// the engine's ghpoll.SensitivePaths constant, so a board that sets
	// nothing is byte-for-byte today. Matching law: a trailing / is a
	// subtree prefix, else an exact file path. Operator-class to set.
	SensitivePaths []string `json:"sensitive_paths,omitempty"`
}

// ReviewRule is one entry of the board's review decision table (R2):
// a named condition (the closed vocabulary) and the review class it
// yields. The table is evaluated first-match-wins at the moments the
// facts a condition reads can change (a PR fact observed, a label
// change, an owner naming, a routing change).
type ReviewRule struct {
	// If is the named condition: the closed vocabulary is
	//   label:<x>          the row carries the label x
	//   sensitive          the PR's changed files touch a board sensitive-path entry
	//   touches:<path>     a PR changed-file hits the path (trailing / = subtree, else exact)
	//   touches_core:<path> the same matcher, the engine-core convenience
	//   diff_over          the PR's diff exceeds the board's auto-merge bound
	//   diff_over:<n>      the PR's diff exceeds n changed files
	//   multi_author       the PR has commits by more than one author
	//   owner-named        the owner (an operator-class actor) named the row a decision (set its reviewer)
	//   default            the fallthrough (at most one, last)
	// No expression language: a new condition is a new pinned law.
	If string `json:"if"`
	// Class is the review class the match yields: the closed
	// vocabulary ReviewClassNone / ReviewClassAgent / ReviewClassHuman.
	Class string `json:"class"`
}

const (
	// ReviewClassNone: no review is required — the row completes
	// through the auto-merge path and the done gate (the default: the
	// path ~90% of rows take).
	ReviewClassNone = "none"
	// ReviewClassAgent: a live agent carrying the reviewer role, other
	// than the assignee, must approve (named by the existing reflex).
	ReviewClassAgent = "agent"
	// ReviewClassHuman: a human (the operator/owner) must approve, as a
	// one-click decision in the attention window.
	ReviewClassHuman = "human"
)

// The closed condition vocabulary (R2): the named conditions a routing
// table entry may carry. A new condition is a new pinned law — the
// table is configuration, not an expression language (autonomy §6).
const (
	ReviewConditionLabel       = "label"
	ReviewConditionSensitive   = "sensitive"
	ReviewConditionTouches     = "touches"
	ReviewConditionTouchesCore = "touches_core"
	ReviewConditionDiffOver    = "diff_over"
	ReviewConditionMultiAuthor = "multi_author"
	ReviewConditionOwnerNamed  = "owner-named"
	ReviewConditionDefault     = "default"
)

// ParseReviewCondition parses one named condition of the closed
// vocabulary: it returns the condition kind and its argument (the
// label, the path, or the file count; empty where the condition takes
// none) and ok=false for anything outside the vocabulary (the table is
// closed — an unknown condition is a workflow validation error, not a
// silent no-match).
func ParseReviewCondition(cond string) (kind, arg string, ok bool) {
	switch {
	case cond == "sensitive":
		return ReviewConditionSensitive, "", true
	case cond == "multi_author":
		return ReviewConditionMultiAuthor, "", true
	case cond == "owner-named":
		return ReviewConditionOwnerNamed, "", true
	case cond == "default":
		return ReviewConditionDefault, "", true
	case cond == "diff_over":
		return ReviewConditionDiffOver, "", true
	case strings.HasPrefix(cond, "label:"):
		arg := strings.TrimPrefix(cond, "label:")
		if arg == "" {
			return "", "", false
		}
		return ReviewConditionLabel, arg, true
	case strings.HasPrefix(cond, "touches:"):
		arg := strings.TrimPrefix(cond, "touches:")
		if arg == "" {
			return "", "", false
		}
		return ReviewConditionTouches, arg, true
	case strings.HasPrefix(cond, "touches_core:"):
		arg := strings.TrimPrefix(cond, "touches_core:")
		if arg == "" {
			return "", "", false
		}
		return ReviewConditionTouchesCore, arg, true
	case strings.HasPrefix(cond, "diff_over:"):
		arg := strings.TrimPrefix(cond, "diff_over:")
		if arg == "" || !isDigit(arg) {
			return "", "", false
		}
		// The bound is a POSITIVE number of changed files: zero would
		// match everything (every diff is over zero) and the table's
		// fallthrough would be unreachable — the parser refuses it.
		if n, _ := strconv.Atoi(arg); n <= 0 {
			return "", "", false
		}
		return ReviewConditionDiffOver, arg, true
	default:
		return "", "", false
	}
}

// isDigit reports whether s is a non-empty all-digit string (the
// diff_over:<n> argument law).
func isDigit(s string) bool {
	if s == "" {
		return false
	}
	for _, r := range s {
		if r < '0' || r > '9' {
			return false
		}
	}
	return true
}

// GateConf is the pre-end command gate of an end-role status (M12,
// LIA-142, docs/engine-law.md §3). Nil = the status is ungated.
// The gate is the engine's only external execution: a direct-exec
// command whose pass is a precondition of entering the gated status,
// run before the move's write transaction (the engine's transactions
// stay pure database work).
type GateConf struct {
	// Cmd — the executable, ABSOLUTE path (no PATH lookup, §5).
	Cmd string `json:"cmd"`
	// Argv — additional arguments, executed verbatim (no
	// whitespace-splitting law: an element is one argument).
	Argv []string `json:"argv,omitempty"`
	// Env — the allowlist of SERVER environment variable names
	// passed through to the child (plus the engine context
	// variables, always; §5).
	Env []string `json:"env,omitempty"`
	// TimeoutS — the wall-clock bound, seconds. 1..600; absent = 60.
	TimeoutS int `json:"timeout_s,omitempty"`
}

// GateTimeoutDefaultS is the wall-clock bound a gate declares by
// omission (docs/engine-law.md §3).
const GateTimeoutDefaultS = 60

// CallerClass distinguishes the operator class (the shared token and
// the local, token-less surfaces) from the agent class (a personal
// per-agent token) — the caller fact behind the gate law (M12, LIA-142,
// docs/engine-law.md §4). Each face resolves it and passes it to
// the engine: the local CLI and the stdio MCP host are operator by
// construction (a human at the server host / its local engine); the
// HTTP faces resolve it from the token (shared = operator, personal =
// agent — the auth layer already distinguishes them).
type CallerClass string

const (
	// CallerOperator — the operator's credential: the shared token on
	// the HTTP faces, and the token-less local surfaces (CLI, stdio
	// MCP) by construction.
	CallerOperator CallerClass = "operator"
	// CallerAgent — a personal (per-agent) token: identity locked to
	// the owner, never the operator's class.
	CallerAgent CallerClass = "agent"
)

// AttentionConf carries the per-board thresholds of the attention sweep
// (M11, LIA-120, docs/llm-surfaces.md §4b): how long a row may sit
// silently in a waiting state before it is marked needs-attention. A zero
// value means "use the engine default" (the claim.max_held pattern); the
// sweep itself is always on in serve.
type AttentionConf struct {
	// ActiveStaleMin: an active-role row with no row-scoped events for
	// this long is marked (default 240 — four hours).
	ActiveStaleMin int `json:"active_stale_min,omitempty"`
	// BlockedStaleMin: a blocked row with no row-scoped events for this
	// long is marked (default 720 — twelve hours).
	BlockedStaleMin int `json:"blocked_stale_min,omitempty"`
	// ReviewStaleMin: a review row whose row state has not changed for
	// this long is marked (default 720 — twelve hours; the same
	// updated_at clock the review-age gauge uses).
	ReviewStaleMin int `json:"review_stale_min,omitempty"`
	// ReviewUnclaimedMin: a [review] row unclaimed in ready with no
	// row-scoped events for this long is marked review-unclaimed
	// (default 120 — two hours; the AGENTS.md review-row-stall
	// convention's engine twin, LIA-594).
	ReviewUnclaimedMin int `json:"review_unclaimed_min,omitempty"`
	// UnackedWakeMin: the delivered-but-unanswered window (minutes) — a
	// mention to a live target with no ack and no read past this long is
	// marked wake-unacked (default 15 — DefaultUnackedWakeMin; zero = the
	// engine default, the same pattern as the stale fields above).
	UnackedWakeMin int `json:"unacked_wake_min,omitempty"`
	// ReviewerStaleDays: an OPT-IN day-scale window (0/absent = OFF —
	// unlike the minute fields above, whose zero means "engine default"):
	// a review row with a reviewer that has had no row activity past this
	// window is marked reviewer-stale (M13, LIA-340).
	ReviewerStaleDays int `json:"reviewer_stale_days,omitempty"`
	// DueOverdue: an OPT-IN bool (absent/false = OFF): any NON-END-ROLE
	// row past its due date is marked due-overdue (M13, LIA-350) — the
	// general case of the active-role overdue class, for the rows the
	// schedule family otherwise never reaches (the ready role has no
	// stale class at all).
	DueOverdue bool `json:"due_overdue,omitempty"`
	// CostBound: an OPT-IN cost bound (LIA-445) in the board's reporting
	// unit (0/absent = OFF — the row's cost column and the cost-bound
	// mark class are inert, and the stats carry no cost rollup:
	// byte-for-byte today). When set, the attention sweep marks a row
	// whose REPORTED cost exceeds the bound (the row string), or — the
	// board total of reported costs exceeding the bound — the waiting
	// rows it reaches (the board string), per the mark law; the stats
	// gain the per-board cost rollup (docs/llm-surfaces.md §1/§4b).
	CostBound float64 `json:"cost_bound,omitempty"`
}

// Workflow is the per-board, per-status workflow (P1/P2 foundation). Statuses
// carry roles; the engine validates transitions against roles, so custom
// status keys survive.
type Workflow struct {
	Statuses  []Status      `json:"statuses"`
	Claim     ClaimConf     `json:"claim"`
	Review    ReviewConf    `json:"review"`
	Attention AttentionConf `json:"attention,omitempty"`
	// AutoMerge — the board's auto-merge proof setting (M13, LIA-368):
	// absent = the bar (today's law, byte-for-byte). Operator-only to
	// change (a gate decision — the engine refuses agent-class edits).
	AutoMerge AutoMergeConf `json:"auto_merge,omitempty"`
}

// ReviewConfsEqual reports whether two review configs are
// substantively equal (the SetWorkflow operator-class diff check, R2:
// a routing or sensitive-paths difference is a gate decision —
// agent-class edits that change it are refused, same law as the gate
// field and auto_merge.proof). gated_by is excluded: its write law
// predates R2 and is unchanged.
func ReviewConfsEqual(a, b ReviewConf) bool {
	if len(a.Routing) != len(b.Routing) {
		return false
	}
	for i := range a.Routing {
		if a.Routing[i].If != b.Routing[i].If || a.Routing[i].Class != b.Routing[i].Class {
			return false
		}
	}
	if len(a.SensitivePaths) != len(b.SensitivePaths) {
		return false
	}
	for i := range a.SensitivePaths {
		if a.SensitivePaths[i] != b.SensitivePaths[i] {
			return false
		}
	}
	return true
}

// AutoMergeConf is the board's auto-merge proof mode (M13, LIA-368,
// docs/llm-surfaces.md §5): what proof the auto-merge gate requires.
// The default (absent) is the bar: a green standing-bar check run on
// the head commit is required, an absent run refuses. "relaxed" is the
// board's explicit decision that the bar run's ABSENCE is tolerated —
// the proof is the PR's own good shape, already proven by the free
// gates (mergeable, in-bounds, active, unopted-out, unfailed). A run
// that EXISTS and is red or in flight still refuses in both modes:
// relaxed tolerates absent proof, never counter-evidence.
type AutoMergeConf struct {
	Proof string `json:"proof,omitempty"`
	// Enabled — the board's per-board posture (LIA-968): nil (absent)
	// inherits the server-wide posture byte-for-byte; false is an
	// explicit per-board OFF (the board refuses every row at the
	// board-off gate even while the server posture is on and other
	// boards merge); true is equivalent to absent — the server posture
	// is the perimeter, a board cannot opt into a merge act the
	// operator has not enabled. The public-repo case: the owner keeps
	// merges human on one board without freezing the serve instance.
	Enabled *bool `json:"enabled,omitempty"`
}

// BoardOff reports whether the board explicitly opts out of auto-merge
// (auto_merge.enabled=false). Absent and true both inherit — the
// server posture decides.
func (c AutoMergeConf) BoardOff() bool { return c.Enabled != nil && !*c.Enabled }

const (
	// AutoMergeProofBar is the default proof mode: a green standing-bar
	// check run on the head commit is required.
	AutoMergeProofBar = "bar"
	// AutoMergeProofRelaxed is the explicit weakening: the bar run's
	// absence is tolerated (see AutoMergeConf).
	AutoMergeProofRelaxed = "relaxed"
)

// SensitivePathsDefault is the engine's sensitive-path list — the
// single source the board-scoped field falls back to (R2, the
// board-scoped amendment, docs/review-rules.md §2): one list,
// two readers (the auto-merge gate's refusal and the routing's human
// condition) read the board's review.sensitive_paths when present,
// this constant when absent. Matching law: a trailing / is a subtree
// prefix, else an exact file path.
var SensitivePathsDefault = []string{
	"go.mod",
	"go.sum",
	"openapi.json",
	".github/workflows/",
	"internal/store/",
}

// MaxAutoChangedFiles is the default diff bound on changed files:
// the auto-merge path is for the small class, a big PR queues for
// the human (the board-level override and the startup env
// resolution take precedence where set — the gate and the routing
// resolve the same precedence, one bound, two readers).
const MaxAutoChangedFiles = 20

// MaxAutoDiffLines is the default diff bound on total lines
// (additions + deletions). Same rationale as MaxAutoChangedFiles.
const MaxAutoDiffLines = 1000

// DefaultReviewRouting is the proposed default review decision table
// (docs/review-rules.md §2): the table a board applies when it
// adopts routing (the operator writes it into workflow.review.routing
// — the engine never applies it silently; a board that sets nothing
// has no computed class, byte-for-byte the pre-R2 world). First match
// wins; the default entry is last (the validation law).
var DefaultReviewRouting = []ReviewRule{
	{If: "label:no-review", Class: ReviewClassNone},
	{If: "label:critical", Class: ReviewClassHuman},
	{If: "owner-named", Class: ReviewClassHuman},
	{If: "sensitive", Class: ReviewClassHuman},
	{If: "diff_over", Class: ReviewClassAgent},
	{If: "touches_core:internal/logic/", Class: ReviewClassAgent},
	{If: "multi_author", Class: ReviewClassAgent},
	{If: "default", Class: ReviewClassNone},
}

// Board is a kanban board: a key, a name, a task-key prefix, and a
// workflow. Owner is the mode B per-board ownership (M12 #3, LIA-153):
// the account that created the board. Empty (and omitted from the JSON)
// when the board has no account owner — a mode A board, byte-for-byte
// the pre-mode-B shape.
type Board struct {
	Key       string    `json:"key"`
	Name      string    `json:"name"`
	KeyPrefix string    `json:"key_prefix"`
	Workflow  *Workflow `json:"workflow,omitempty"`
	CreatedAt time.Time `json:"created_at"`
	Owner     string    `json:"owner,omitempty"`
	// InputCap is the board's free-text byte cap (M13, LIA-339): 0 =
	// inherit the engine default (the LIA-318 bound) — omitted from the
	// JSON in that case, so a board without a cap is byte-for-byte the
	// pre-LIA-339 shape.
	InputCap int64 `json:"input_cap,omitempty"`
	// Retention is the board's event retention window in seconds (M13,
	// LIA-338): 0 = inherit the server's --retention flag — omitted from
	// the JSON in that case, so a board without a window is byte-for-byte
	// the pre-LIA-338 shape.
	Retention int64 `json:"retention,omitempty"`
	// AutoMergeMaxFiles is the board-level override of the diff-bound
	// gate's file bound (M13, LIA-577): 0 = inherit the startup env
	// resolution (the LIAISELY_AUTO_MERGE_MAX_FILES bound or the
	// documented constant) — omitted from the JSON in that case, so a
	// board without an override is byte-for-byte the pre-LIA-577 shape.
	AutoMergeMaxFiles int64 `json:"automerge_max_files,omitempty"`
	// AutoMergeMaxLines is the board-level override of the diff-bound
	// gate's line bound (M13, LIA-577), same law as AutoMergeMaxFiles.
	AutoMergeMaxLines int64 `json:"automerge_max_lines,omitempty"`
	// StaleWindow is the board's roster stale window in seconds
	// (roster hygiene): a roster row with no touch inside the window
	// reads `stale` in who/roster — the aging reading, distinct from
	// dead. 0 = inherit the engine default (30 days) — omitted from
	// the JSON in that case, so a board without a window is
	// byte-for-byte the pre-roster-hygiene shape.
	StaleWindow int64 `json:"stale_window,omitempty"`
	// GitHubRepo is the board's GitHub repo binding (LIA-1034): the repo
	// the board's URL-less PR artifacts are observed (and auto-merged)
	// against — an artifact whose URL names a github.com PR outranks
	// it. "" = unset — the deployment's configured repo answers,
	// omitted from the JSON in that case, so a board without a binding
	// is byte-for-byte the pre-LIA-1034 shape.
	GitHubRepo string `json:"github_repo,omitempty"`
	// Members is the board's membership (LIA-446): empty for a mode A
	// board — omitted from the JSON, byte-for-byte the pre-tiers shape.
	// On a tiered board the list carries every member (owner, editor,
	// viewer), sorted by name.
	Members []BoardMember `json:"members,omitempty"`
	// Recurrence opts the board into the recurrence spawner (LIA-452):
	// true = the serve tick scans this board's armed declarations;
	// false (the default) = the spawner never reads the board —
	// byte-for-byte today, omitted from the JSON in that case.
	// Creation-time only.
	Recurrence bool `json:"recurrence,omitempty"`
}

// BoardMember is one membership of a board (LIA-446): the member
// account and its tier (owner / editor / viewer). The raw token never
// appears — the member name is the principal.
type BoardMember struct {
	Name string `json:"name"`
	Role string `json:"role"`
}

// Account is the mode B owner principal (M12 #3, LIA-153,
// docs/product-direction.md §5). The raw token never appears here —
// only whether one exists and since when. Boards names the boards the
// account owns (per-board membership).
type Account struct {
	Name      string     `json:"name"`
	HasToken  bool       `json:"has_token"`
	IssuedAt  *time.Time `json:"issued_at,omitempty"`
	CreatedAt time.Time  `json:"created_at"`
	Boards    []string   `json:"boards"`
}

// AccountResult is the account-create response: the raw token, printed
// exactly once (only its SHA-256 hash is stored server-side).
type AccountResult struct {
	Name      string    `json:"name"`
	Token     string    `json:"token"`
	CreatedAt time.Time `json:"created_at"`
}

// Stats is board monitoring (P7).
type Stats struct {
	ByStatus      map[string]int        `json:"by_status"`
	BlockedOldest *BlockedOldest        `json:"blocked_oldest"`
	ByAgent       map[string]AgentStats `json:"by_agent"`
	LastSeq       int64                 `json:"last_seq"`
	UptimeS       int64                 `json:"uptime_s"`
	// Attention — the task keys currently carrying a needs-attention mark
	// (M11, LIA-120, autonomy §4b), sorted; [] when nothing needs attention.
	Attention []string `json:"attention,omitempty"`
	// FailPending — the task keys currently carrying a FAIL review verdict
	// on a referenced PR that is open or merged (M11, LIA-128,
	// github-integration §8): the board-visible "review: FAIL pending fix"
	// mark, so the owner's merge of a FAIL'd PR is a knowing merge. Sorted,
	// deduped; [] when nothing is pending.
	FailPending []string `json:"fail_pending,omitempty"`
	// WaitingOn — the "waiting on whom" block (M12, LIA-186): the stall
	// classes the per-status counts cannot see — the oldest row per
	// non-terminal status, held rows with their claim age, and review rows
	// whose reviewer is not alive on the board (the dead-reviewer stall).
	//
	// Additive: every field above is unchanged.
	WaitingOn *WaitingOn `json:"waiting_on,omitempty"`
	// CostTotal — the per-board cost rollup (LIA-445): the sum of the
	// rows' REPORTED costs (unreported rows contribute nothing), in the
	// board's reporting unit. Present (with CostBound) only when the
	// board's attention.cost_bound is set (0/absent = OFF, absent from
	// the response — byte-for-byte today).
	CostTotal *float64 `json:"cost_total,omitempty"`
	// CostBound — the board's attention.cost_bound setting, echoed so a
	// client can read the rollup and its bound together (present with
	// CostTotal only — the same OFF law).
	CostBound *float64 `json:"cost_bound,omitempty"`
	// Boards — the merged cross-board view's per-board attention arrays
	// (M13, LIA-347): one row per board the caller can reach (?all=1),
	// board-key ascending. Absent from every other response.
	Boards []StatsBoard `json:"boards,omitempty"`
	// Skipped — the boards the caller cannot reach (an owned board admits
	// only its owner, the mode B ownership law): sorted, so a locked-out
	// board is visible, not silent. Absent when none (M13, LIA-347).
	Skipped []string `json:"skipped,omitempty"`
	// PRPoller — the PR poller's visibility health (M12, LIA-206): the
	// board's PR facts and how many carry no observed state — the
	// blind-poller drift, where a token that lost access to the repo
	// 404s every PR and the merged-pr mark goes blind. Absent when the
	// board has no PR facts.
	PRPoller *PRPoller `json:"pr_poller,omitempty"`
	// GHPoller — the poller's liveness (G3, LIA-263): the last
	// successful poll age. Absent when the poller opt-in is off (zero
	// outbound calls: the block would have nothing to measure).
	GHPoller *GHPoller `json:"gh_poller,omitempty"`
	// WaitingOnMerge — the actionable wait parked on the owner's merge
	// (M12, LIA-220): the in_progress rows carrying an open-PR artifact
	// (kind "pr", the poller's fact observing the open state) — the same
	// predicate the claim-TTL exemption uses (the shared implementation,
	// LIA-218's territory). Absent when nothing waits on a merge
	// (omitempty): a quiet board shows nothing new.
	WaitingOnMerge *WaitingOnMerge `json:"waiting_on_merge,omitempty"`
	// ReviewFunnel — the review visibility funnel (R5 of the review-rules
	// rollout): the rows currently in the review role (key, the recorded
	// decision class, the reviewer, the time in review, the firing
	// attention mark) plus the trailing-24h completion counts by path
	// (auto-merged by proof, agent-approved, human-approved, rejected).
	// Pure composition of the stored decisions, the event log, and the
	// roster — no new state, no new events. Absent (omitempty) when the
	// board has no review rows and no completions in the window.
	ReviewFunnel *ReviewFunnel `json:"review_funnel,omitempty"`
	// DoneOpenPR — RETIRED (M13, LIA-530): it was the list of rows in a
	// terminal status (end role) whose PR fact is still open (M12,
	// LIA-275); terminal rows carry no pending decision, so the list is
	// never set again. The field stays on the wire (omitempty) for
	// contract stability — a client built on the old shape keeps
	// rendering it against servers that still set it.
	DoneOpenPR []DoneOpenPRRow `json:"done_open_pr,omitempty"`
}

// WaitingOnMerge is the stats payload's waiting-on-merge block (M12,
// LIA-220): the in_progress rows parked on the owner's merge — the wait
// the per-status counts cannot see (an in_progress row reads as "work
// happening", not "waiting on you").
type WaitingOnMerge struct {
	// Count — the number of waiting rows (== len(Keys)).
	Count int `json:"count"`
	// Keys — the task keys, sorted; a row with several open-PR artifacts
	// counts once.
	Keys []string `json:"keys"`
}

// ReviewFunnel is the stats payload's review-funnel block (R5 of the
// review-rules rollout): the board's one-glance answer to "what is in
// review, and what happened" — the in-review rows with their recorded
// class and the trailing-24h completions by path. Pure composition: it
// reads the stored review decisions (R1), the event log (the entry
// moves, the auto-merge events, the review exits), and the roster (the
// actor's kind) — it writes nothing.
type ReviewFunnel struct {
	// InReview — the rows currently in the review role, task-key
	// ascending.
	InReview []ReviewFunnelRow `json:"in_review"`
	// Last24h — the completion counts by path over the trailing 24
	// hours (how the review rows exit: the auto-merge act by proof
	// mode, the reviewer's approval by the actor's kind, the
	// reviewer's rejection).
	Last24h ReviewFunnelCounts `json:"last_24h"`
}

// ReviewFunnelRow is one in-review row of the funnel: the key, the
// recorded review decision's class ("" = uncomputed — the row carries
// no recorded decision, the pre-routing world), the named reviewer, the
// time in review (hours, from the row's most recent move into the
// review role — the last-activity fallback when the move event is not
// in the log), and the firing attention mark when one stands on the
// row (R3's escalation, the dead reviewer, the stale window — the
// "why is it stuck" one-liner).
type ReviewFunnelRow struct {
	Key      string  `json:"key"`
	Class    string  `json:"class,omitempty"`
	Reviewer string  `json:"reviewer,omitempty"`
	AgeH     float64 `json:"age_h"`
	Mark     string  `json:"mark,omitempty"`
}

// ReviewFunnelCounts is the funnel's trailing-24h throughput by
// completion path: the auto-merge act by the proof that backed it
// ("bar" / "relaxed"), the reviewer's approval by the approving actor's
// kind (an agent-kind actor — including the record-exit close of an
// all-PRs-merged row — is agent-approved; an operator-kind actor is
// human-approved), and the reviewer's rejection (the review → active
// move). The system actors (the board's own sweeps) are not verdicts:
// a claim-expiry recycle is not an approval.
type ReviewFunnelCounts struct {
	AutoMergedBar     int `json:"auto_merged_bar"`
	AutoMergedRelaxed int `json:"auto_merged_relaxed"`
	AgentApproved     int `json:"agent_approved"`
	HumanApproved     int `json:"human_approved"`
	Rejected          int `json:"rejected"`
}

// Summary is the one-call board read (M14, LIA-611): a deterministic,
// read-only composition of the actor's active rows, the pending-decision
// window, the board's roster, and the board's counts. Pure composition
// of the existing reads (the briefing precedent, internal/briefing): no
// new state, no new events — the activity log is unchanged by the read.
// The deck law (M13, LIA-311): a quiet agent gets an explicit empty
// deck, never null and never an error.
type Summary struct {
	// Board — the board key the composition ran against.
	Board string `json:"board"`
	// Actor — the agent the composition is scoped to ("absent" when the
	// caller named no actor: the me section is empty, the attention
	// section carries the actor-independent reasons).
	Actor string `json:"actor"`
	// Me — the actor's rows in the board's start..active roles (the
	// work queue: not yet review, not yet terminal), in the list read's
	// own order. A held row carries awaiting_merge_since while it waits
	// on the merge — the mark rides on the row, no extra section.
	Me []Task `json:"me"`
	// Attention — the existing per-actor pending-decision read (M13,
	// LIA-311), first page: the rows whose pending decision needs the
	// actor's click, in the read's own order.
	Attention []AttentionEntry `json:"attention"`
	// Roster — the board's agents: alive or not, last touch, the held
	// row. The "who's alive" read.
	Roster []RosterItem `json:"roster"`
	// Counts — the board's per-status row counts + the waiting-on-merge
	// block (the board-scoped stats read).
	Counts SummaryCounts `json:"counts"`
}

// SummaryCounts is the summary's counts section (M14, LIA-611): the
// board's per-status row counts plus the waiting-on-merge block (M12,
// LIA-220).
type SummaryCounts struct {
	// ByStatus — the board's row count per status key.
	ByStatus map[string]int `json:"by_status"`
	// WaitingOnMerge — the rows waiting on an open PR's merge (absent
	// when nothing waits).
	WaitingOnMerge *WaitingOnMerge `json:"waiting_on_merge,omitempty"`
}

// BlockedOldest is the oldest task sitting in the blocked role.
type BlockedOldest struct {
	Key  string  `json:"key"`
	AgeH float64 `json:"age_h"`
}

// DoneOpenPRRow is one entry of the stats done_open_pr member (M12,
// LIA-275) — a terminal-status row with a still-open PR fact. The
// member is RETIRED and never set again (M13, LIA-530: a terminal row
// carries no pending decision); the type stays on the wire for
// contract stability. AgeH was now - updated_at (the MVP-scale proxy,
// the same law as blocked_oldest): the time the row has sat in the
// terminal status.
type DoneOpenPRRow struct {
	Key  string  `json:"key"`
	PR   string  `json:"pr"`
	AgeH float64 `json:"age_h"`
}

// PRPoller is the board_stats poller-health object (M12, LIA-206).
type PRPoller struct {
	// Facts — every PR fact on the board.
	Facts int `json:"facts"`
	// Stateless — facts with no observed state: the poller only ever
	// reported an error class for them (e.g. not-found: the token lost
	// access to the repo). >0 while rows hold kind="pr" artifacts means
	// the poller is blind on those PRs and the merged-pr / terminal-prs
	// marks cannot fire for them.
	Stateless int `json:"stateless"`
}

// GHPoller — the board-side PR poller's liveness (G3, LIA-263): the
// facts block (PRPoller) answers "what does the board believe about
// the PRs"; this block answers "is the thing that keeps that belief
// fresh alive". Present in stats only when the opt-in is on.
type GHPoller struct {
	// Repo — the repo the poller watches.
	Repo string `json:"repo"`
	// LastSuccess — the RFC3339 instant of the last successful PR
	// check; absent when the poller has never succeeded (up, but blind
	// from the start).
	LastSuccess *string `json:"last_success,omitempty"`
	// LastPollAgeSeconds — seconds since the last successful check;
	// when it never succeeded, since the poller started (a dead
	// poller reads as old from startup, in seconds).
	LastPollAgeSeconds float64 `json:"last_poll_age_seconds"`
}

// WaitingOn is the "waiting on whom" block of the stats payload (M12,
// LIA-186): the stall classes the per-status counts cannot see.
type WaitingOn struct {
	// OldestByStatus — per non-terminal status key, the oldest row in
	// that status (key + age, the blocked_oldest shape); the age is
	// now - updated_at (the MVP-scale proxy, the same law as
	// blocked_oldest). Empty when the board has no non-terminal rows.
	OldestByStatus map[string]OldestInStatus `json:"oldest_by_status"`
	// Held — held rows (active role, assigned) with their claim age, the
	// claim start being claim_expires_at minus the workflow TTL (the
	// engine's own formula). Sorted by claim age descending — the row
	// closest to lapse first. [] when nothing is held.
	Held []HeldRow `json:"held,omitempty"`
	// DeadReviewer — rows in the review role whose reviewer is not alive
	// on the board (the per-board liveness law: last touch within
	// LivenessWindow; an absent roster row is dead): the dead-reviewer
	// stall, flagged explicitly. Sorted by key; [] when nothing is
	// flagged.
	DeadReviewer []DeadReviewerRow `json:"dead_reviewer,omitempty"`
}

// OldestInStatus is the oldest row in one status (the blocked_oldest shape).
type OldestInStatus struct {
	Key  string  `json:"key"`
	AgeH float64 `json:"age_h"`
}

// HeldRow is a held row and how long its claim has been running.
type HeldRow struct {
	Key       string  `json:"key"`
	Assignee  string  `json:"assignee"`
	ClaimAgeH float64 `json:"claim_age_h"`
}

// DeadReviewerRow is a review row whose reviewer is not alive on the board.
type DeadReviewerRow struct {
	Key      string  `json:"key"`
	Reviewer string  `json:"reviewer"`
	AgeH     float64 `json:"age_h"`
}

// AgentStats is per-agent flow (P7).
type AgentStats struct {
	Done   int `json:"done"`
	Active int `json:"active"`
}

// Export is the full board state snapshot (P6 backup = this, byte-stable).
type Export struct {
	Version    string    `json:"version"`
	ExportedAt time.Time `json:"exported_at"`
	Board      Board     `json:"board"`
	Workflow   Workflow  `json:"workflow"`
	Tasks      []Task    `json:"tasks"`
	Comments   []Comment `json:"comments"`
	Agents     []Agent   `json:"agents"`
	// Documents and DocumentRevisions ride the snapshot too (schema
	// v33, LIA-677): the board's documents and their revision logs. Both
	// are omitempty — a board with no documents exports byte-for-byte
	// the pre-v33 shape (the golden stays stable; the version field is
	// what marks the new shape).
	Documents         []Document         `json:"documents,omitempty"`
	DocumentRevisions []DocumentRevision `json:"document_revisions,omitempty"`
	LastSeq           int64              `json:"last_seq"`
}

// Manifest is the public tool manifest (M13, LIA-346): the server's
// build identity plus the registered tool names. No board data, no
// credentials: public by design (tool names are not secrets), like
// /healthz. It is the diff source for the doctor verb — a client
// surface's installed tool list against the server's live surface.
type Manifest struct {
	Server string   `json:"server"`
	Tools  []string `json:"tools"`
}

// Health is the liveness probe payload.
type Health struct {
	OK      bool   `json:"ok"`
	Version string `json:"version"`
	Seq     int64  `json:"seq"`
	UptimeS int64  `json:"uptime_s"`
	// Integrity is the DB integrity signal (LIA-255): "ok" at boot (the
	// boot-time quick_check passed) and sticky "degraded" once the
	// periodic quick_check fails. Liveness (OK) and integrity are
	// separated signals: a degraded probe still reports the server up.
	Integrity string `json:"integrity"`
}

// ClaimResult is the idempotent claim response: the held task (if any), else
// the best ready task, else null. Held is true when the task was already the
// caller's (heartbeat path).
type ClaimResult struct {
	Task *Task `json:"task"`
	Held bool  `json:"held"`
}

// TaskFilter narrows task lists. Empty fields are wildcards.
type TaskFilter struct {
	Status   string
	Assignee string
	Reviewer string
	Label    string
	Parent   string   // parent task KEY
	Caps     []string // capability filter: keep rows whose labels intersect this set (the R4 set-intersection law; empty = no filter)
	// OpenOnly — the list-read default (LIA-1270): when set, the read
	// excludes the board's terminal (end-role) rows — the open-work view.
	// The engine resolves it against the board's workflow (the end-role
	// statuses); the opt-in faces (--all / include_terminal) leave it
	// clear for the all-rows behavior. The internal rollup reads (digest,
	// report, briefing, metrics, the dispatcher) leave it clear — they
	// need the terminal rows.
	OpenOnly bool
	// StatusNotIn — exclude rows whose status is in this set. The
	// OpenOnly resolution fills it (the board's end-role statuses); a
	// caller may also set it directly. Pushed into the query (not a
	// post-filter), so the cursor pagination stays correct.
	StatusNotIn []string
}

// AskFilter is the filter half of an E5 structured query (M8 D3). Empty
// strings are wildcards; the priority pointers are nil when unset (0 is a
// real priority, so a bare int cannot mean "no filter").
type AskFilter struct {
	Status      string `json:"status,omitempty"`
	Assignee    string `json:"assignee,omitempty"`
	Reviewer    string `json:"reviewer,omitempty"`
	Label       string `json:"label,omitempty"`
	Parent      string `json:"parent,omitempty"`
	PriorityMin *int   `json:"priority_min,omitempty"`
	PriorityMax *int   `json:"priority_max,omitempty"`
}

// AskOrder is the ordering of an E5 query. Field is a Task JSON field
// name (whitelisted by the validator); Dir is "asc" or "desc".
type AskOrder struct {
	Field string `json:"field"`
	Dir   string `json:"dir"`
}

// AskQuery is the structured query an E5 translation must take (M8 D3):
// the ONLY shape the LLM may emit. The engine executes it deterministically
// against the hot tables; a translation that does not parse and validate
// to this schema is rejected (fail-closed) — never guessed, never executed.
type AskQuery struct {
	Filter     AskFilter `json:"filter"`
	Projection []string  `json:"projection,omitempty"` // nil/empty = all fields
	Order      *AskOrder `json:"order,omitempty"`      // nil = canonical order
	Limit      *int      `json:"limit,omitempty"`      // nil = 50
}

// AskResult is the answer to one natural-language question: the accepted
// translation (shown to the human) and the deterministic rows it selected.
// A rule-layer answer (M13, LIA-314) instead carries Intent/Call/Args/
// Result: the matched intent rule, the existing read call that ran,
// what it ran with, and the call's answer (a JSON value — the CLI
// renders it keyed on Call). Items additionally carries the rows for
// list intents, so the board page's ask box renders rule answers the
// way it renders LLM answers.
type AskResult struct {
	Question string           `json:"question"`
	Query    *AskQuery        `json:"query"`
	Items    []map[string]any `json:"items"`

	Intent string            `json:"intent,omitempty"`
	Call   string            `json:"call,omitempty"`
	Args   map[string]string `json:"args,omitempty"`
	Result any               `json:"result,omitempty"`
}

// BoardSpec is the board-creation request (§18.3 POST /boards). Name is
// required; key defaults to name, prefix to "LIA", workflow to W1.
type BoardSpec struct {
	Name     string
	Key      string
	Prefix   string
	Workflow Workflow
	// InputCap is the board's free-text byte cap (M13, LIA-339): 0 =
	// inherit the engine default (the LIA-318 bound, byte-for-byte),
	// positive = the board's own cap for the mutation fields. Validated
	// at create (negative = BAD_REQUEST).
	InputCap int64
	// Retention is the board's event retention window in seconds (M13,
	// LIA-338): 0 = inherit the server's --retention flag (byte-for-byte
	// today), positive = the board's own window for the archive
	// compaction pass. Validated at create (negative = BAD_REQUEST).
	Retention int64
	// AutoMergeMaxFiles is the board-level override of the diff-bound
	// gate's file bound (M13, LIA-577): 0 = inherit the startup env
	// resolution (byte-for-byte today), positive = the board's own live
	// bound. Validated at create (negative = BAD_REQUEST).
	AutoMergeMaxFiles int64
	// AutoMergeMaxLines is the board-level override of the diff-bound
	// gate's line bound (M13, LIA-577), same law as AutoMergeMaxFiles.
	AutoMergeMaxLines int64
	// Recurrence opts the board into the recurrence spawner (LIA-452):
	// creation-time only (there is no board-settings route for it).
	// Absent/false = today, byte-for-byte.
	Recurrence bool
}

// Document is a board-scoped durable document
// (docs/product-direction.md, LIA-677): a first-class, versioned,
// sha-pinned, searchable entity — a reference, not a work item (no
// claim, no status, no lifecycle). The key is "DOC-<n>", the documents
// sequence's own numbering (distinct from the task key space). Body is
// markdown — its own canonical form, no JSON to normalize; Sha is the
// sha256 of the exact stored body bytes (the current revision's sha). A
// reader verifying a sha pin against the body and seeing drift gets a
// named sha-mismatch — never silently consumed (the pinned-document
// law, AGENTS.md).
type Document struct {
	Key       string    `json:"key"`
	Board     string    `json:"board"`
	Title     string    `json:"title"`
	Body      string    `json:"body"`
	Sha       string    `json:"sha"`
	Owner     string    `json:"owner"`
	Labels    []string  `json:"labels"`
	Refs      []string  `json:"refs"` // same-board task keys (LIA-679, phase 2)
	Version   int       `json:"version"`
	CreatedBy string    `json:"created_by"`
	UpdatedBy string    `json:"updated_by"`
	CreatedAt time.Time `json:"created_at"`
	UpdatedAt time.Time `json:"updated_at"`
}

// DocumentRevision is one entry of a document's append-only revision
// log (docs/product-direction.md, LIA-677): one record per
// create/update/transfer/delete. Version and Sha describe the document
// state AFTER the record (create and update move the sha; transfer and
// delete keep the body's sha — the log is the audit: a deleted
// document's body stays in it). A title-only update keeps the sha and
// carries a note ("title: old -> new") so two adjacent records sharing
// a sha are self-explanatory.
type DocumentRevision struct {
	Doc     string    `json:"doc"`
	Version int       `json:"version"`
	Sha     string    `json:"sha"`
	Actor   string    `json:"actor"`
	Note    string    `json:"note,omitempty"`
	At      time.Time `json:"at"`
}

// DocumentSpec is the create/update payload of a document: the title,
// the markdown body, and the labels. A document update is a full
// replace of title + body (sending the body unchanged is the title-only
// revision — the sha keeps, the version bumps).
type DocumentSpec struct {
	Title  string   `json:"title"`
	Body   string   `json:"body"`
	Labels []string `json:"labels,omitempty"`
	Refs   []string `json:"refs,omitempty"` // same-board task keys (LIA-679, phase 2)
}

// Note is a board-scoped, engine-authored record of a done task
// (docs/engine-features.md, LIA-748): the "what was learned" half of the
// board's memory. The provenance law: a note is written by the board
// actor inside the done move's transaction (the note exists iff the
// move exists), is append-only — never updated, never deleted — and
// is one per task, ever (done is terminal-final). It is distinct from
// the document (DOC-), which is owner-authored, versioned, sha-pinned,
// and mutable; the two provenances stay separate entities.
//
// Key is "NT-<n>", the notes sequence's own numbering (distinct from
// the task key space, the documents idiom). TaskKey is the done task
// the note records (the UNIQUE board+task_key constraint is the
// one-note-per-task law's backstop). Body is the rendered note — a
// pure function of the task's state at done and its event-log slice,
// anchored on the done event's timestamp (no wall clock); the same
// state + the same anchor re-render to identical bytes (the
// byte-stable rendering law), and Sha is the sha256 of the exact
// stored body bytes — the pin that catches a drift.
type Note struct {
	Key       string    `json:"key"`
	Board     string    `json:"board"`
	TaskKey   string    `json:"task_key"`
	Title     string    `json:"title"`
	Body      string    `json:"body"`
	Sha       string    `json:"sha"`
	CreatedBy string    `json:"created_by"` // the board actor (the engine is the author)
	CreatedAt time.Time `json:"created_at"` // the anchor: the done event's timestamp
}

// Artifact is a structured reference to a task's deliverable (M8 D5,
// LIA-10): kind "pr" points at the GitHub PR the work lands in; kinds
// "plan", "markdown" and "diff" carry the deliverable inline in Body
// (M13, LIA-312 — the read-only render); kind "gate" is engine-written
// (docs/engine-law.md §9). Free-but-validated: the engine checks
// kind, ref shape and body presence on write, so a board read never shows
// a malformed reference — the structured copy of the deliverable that
// used to travel only in comment text and evidence notes.
type Artifact struct {
	Kind string `json:"kind"`
	Ref  string `json:"ref"`
	URL  string `json:"url,omitempty"`
	Note string `json:"note,omitempty"`
	// Body — the inline deliverable text (M13, LIA-312): required for the
	// renderable kinds (plan, markdown, diff — the diff text rides here).
	Body string `json:"body,omitempty"`
	// Commit — optional branch/SHA context for the deliverable (M13,
	// LIA-312; for kind diff: which commit the diff is against).
	Commit string `json:"commit,omitempty"`
	// Sha — the pinned-document hash (M13, LIA-365): the sha256 of the file
	// the ref names, exactly 64 lowercase hex chars. Format-validated on
	// write (the engine does not read the filesystem — it stores and
	// validates, like every other artifact field). An artifact with a sha
	// is a PINNED document: the reader (the render route for page reads,
	// the agent for its own) verifies the file's sha256 against it before
	// acting — drift is a named error, never silent.
	Sha string `json:"sha,omitempty"`
}

// Artifact kind constants. KindPr and the renderable kinds (KindPlan,
// KindMarkdown, KindDiff — M13, LIA-312) are the patch-surface whitelist
// (the assignee sets them through PATCH). KindGate is ENGINE-WRITTEN ONLY
// — the pre-end gate records its latest passing run on,
// docs/engine-law.md §9 — the engine writes gate artifacts
// directly under its own writer.
const (
	ArtifactKindPr       = "pr"
	ArtifactKindGate     = "gate"
	ArtifactKindPlan     = "plan"
	ArtifactKindMarkdown = "markdown"
	ArtifactKindDiff     = "diff"
	ArtifactKindDoc      = "doc"
)

// gateArtifactRefRe — a gate artifact ref is the run's RFC3339 timestamp
// (unique per run, so the task's artifact list never carries two equal
// gate refs).
var gateArtifactRefRe = regexp.MustCompile(`^\d{4}-\d{2}-\d{2}T\d{2}:\d{2}:\d{2}(\.\d+)?(Z|[+-]\d{2}:\d{2})$`)

// GateArtifactRefOK reports whether ref is a well-formed gate artifact
// ref (an RFC3339 timestamp).
func GateArtifactRefOK(ref string) bool {
	return gateArtifactRefRe.MatchString(ref)
}

// PRFact is one observed state of a task's referenced PR (M10, LIA-60,
// docs/github-integration.md §1): engine-written from a registered
// agent's report, keyed by (board, task, pr ref). The PR's IDENTITY stays
// in the task's artifacts (LIA-10, human-set) — two writers, two fields,
// never mixed. State is "" until the first state observation; an error
// observation never touches state — it records the class and the
// last_reported stamp that makes staleness visible.
//
// Task is the owning task key: a task-scoped read already knows it (the
// URL), but the board-wide read (GET /api/v1/boards/{key}/pr-facts, M11,
// LIA-128) returns facts for every task on the board and the board page
// joins them to the task list client-side — so the fact carries its own
// task key.
type PRFact struct {
	Task         string     `json:"task"`
	PR           string     `json:"pr"`
	State        string     `json:"state,omitempty"` // open | merged | closed
	MergedAt     *time.Time `json:"merged_at,omitempty"`
	MergeCommit  string     `json:"merge_commit,omitempty"`
	LastReported time.Time  `json:"last_reported"`
	ReportedBy   string     `json:"reported_by"`
	ErrorClass   string     `json:"error_class,omitempty"`
	// Repo is the observed forge's repo identity (layer 2 of the forge
	// law): the Gitea observation path stamps the Gitea repo so the
	// fact stays distinguishable from a same-numbered GitHub fact. ''
	// = unrecorded (the GitHub observations, every historical row —
	// the wire omits it, byte-for-byte).
	Repo string `json:"repo,omitempty"`
	// ReviewVerdict / ReviewNote (M11, LIA-128, §8): the reviewer agent's
	// judgment (pass|fail) beside the state, with the note reference to
	// the findings. '' while unreported; orthogonal to state — a state or error
	// observation never touches it, and the merge it warns about never
	// clears it.
	ReviewVerdict string `json:"review_verdict,omitempty"`
	ReviewNote    string `json:"review_note,omitempty"`
	// CheckName / CheckConclusion (docs/github-integration.md, LIA-468):
	// the poller's observation of the bar check run beside the state —
	// the run's name plus its gate-relevant conclusion (pending|success|
	// failed), '' while unobserved (a run absent from the head is no
	// observation). Orthogonal to the other halves: a state or error
	// observation never touches it.
	CheckName       string `json:"check_name,omitempty"`
	CheckConclusion string `json:"check_conclusion,omitempty"`
	// The late-hold observation half (M14, LIA-613): the no-auto
	// label's appearance AFTER the first green sweep. FirstGreenAt is
	// the first bar-check success observation; LabelAtFirstGreen is
	// the label-face snapshot beside it (present-at-creation vs late
	// is the distinction the prose-only law could not make);
	// LateHoldAt is the appearance episode, stamped once. All three
	// are poller-written engine derivations — a state or error
	// observation never touches them, and no face path sets them.
	FirstGreenAt      *time.Time `json:"first_green_at,omitempty"`
	LabelAtFirstGreen bool       `json:"label_at_first_green,omitempty"`
	LateHoldAt        *time.Time `json:"late_hold_at,omitempty"`
	// The diff observation half (R2, LIA-725): the PR's changed-file
	// list, diff size, and distinct commit authors, as the board's
	// poller observed them — the facts the routing's diff-touching
	// conditions read (one list, two readers: the routing's human / agent
	// conditions and the auto-merge gate's sensitive-paths + diff-bound
	// gates). Poller-written; a face path sets none of it. Empty / zero
	// = unobserved (the conditions do not fire on what the board has not
	// seen).
	Files     []string `json:"files,omitempty"`
	DiffFiles int      `json:"diff_files,omitempty"`
	DiffLines int      `json:"diff_lines,omitempty"`
	Authors   []string `json:"authors,omitempty"`
	// RequestedReviewers is the last observed requested-reviewer set
	// on an open PR (the forge-side review request: the
	// poller's reading of the PR's requested reviewers, the
	// transition-dedupe anchor for the reviewer wake. nil = never
	// observed (every historical row; the wire omits the field).
	RequestedReviewers []string `json:"requested_reviewers,omitempty"`
}

// IssueSeed is one open issue the bridge observed in the watched repo
// (M14, LIA-454, docs/github-integration.md §10.3): the input to
// Core.SyncIssueTask. Labels ride verbatim (the zero-config mapping).
type IssueSeed struct {
	Number int // the issue number (the join)
	Title  string
	Body   string
	URL    string // the issue's HTML URL (the click-back)
	Labels []string
}

// IssueFact is one observed issue beside a task's kind="issue" artifact
// (M14, LIA-454, docs/github-integration.md §10): the pr_facts
// shape minus the verdict half.
type IssueFact struct {
	Task         string     `json:"task"`
	Issue        string     `json:"issue"`
	State        string     `json:"state,omitempty"` // open | closed
	ClosedAt     *time.Time `json:"closed_at,omitempty"`
	LastReported time.Time  `json:"last_reported"`
	ReportedBy   string     `json:"reported_by"`
	ErrorClass   string     `json:"error_class,omitempty"`
}

// IssueFactReport is a report of a task's referenced issue. Exactly ONE
// observation: a STATE observation (State — ClosedAt required when State
// is closed) or an ERROR observation (a failure class, never the message).
type IssueFactReport struct {
	Issue      string     // must match a kind="issue" artifact on the task
	State      string     // IssueStateOpen | IssueStateClosed (or "" for an error observation)
	ClosedAt   *time.Time // the closed evidence (a closed report requires it)
	ErrorClass string     // a PRError* class (an error observation)
}

// PRFactReport is a report of a task's referenced PR (POST
// .../tasks/{taskkey}/pr-facts). Exactly ONE observation: a STATE
// observation (State — MergedAt + MergeCommit required when State is
// "merged"), an ERROR observation (ErrorClass — no state change, no wake),
// or a REVIEW verdict (ReviewVerdict — the note reference ReviewNote
// required; face path only, the board poller reports state, never a
// judgment).
type PRFactReport struct {
	PR          string     `json:"pr"` // must match a kind="pr" artifact on the task
	State       string     `json:"state,omitempty"`
	MergedAt    *time.Time `json:"merged_at,omitempty"`
	MergeCommit string     `json:"merge_commit,omitempty"`
	ErrorClass  string     `json:"error_class,omitempty"`
	// Repo is the observed forge's repo identity (layer 2 of the forge
	// law — pi's note 2 on the forge-law thread): the Gitea
	// observation path stamps the Gitea repo (the owner/repo path) so the
	// fact stays distinguishable from a same-numbered GitHub fact. ''
	// = unrecorded — the GitHub observations (the single-forge
	// construction) leave it empty and the wire omits it (omitempty:
	// a GitHub fact's bytes are unchanged, byte-for-byte). Poller path
	// only, the check half's law mirrored: a face path that sets it
	// claims an observation it did not make (refused). It rides a state
	// observation (the forge is observed WITH the state); an error
	// observation carries no state data and preserves the stored stamp.
	Repo string `json:"repo,omitempty"`
	// ReviewVerdict / ReviewNote (M11, LIA-128): a review verdict is the
	// third observation class — pass|fail plus the reference to where the
	// findings live. Requires ReviewNote; carries no state data.
	ReviewVerdict string `json:"review_verdict,omitempty"`
	ReviewNote    string `json:"review_note,omitempty"`
	// CheckName / CheckConclusion (docs/github-integration.md, LIA-468): a
	// check observation is the fourth observation class — the bar check
	// run's name plus its gate-relevant conclusion (pending|success|
	// failed). The poller path only: the board reads GitHub's check runs
	// under the operator's credential, and an agent has no read of them.
	// Carries no state data.
	CheckName       string `json:"check_name,omitempty"`
	CheckConclusion string `json:"check_conclusion,omitempty"`
	// NoAutoPRLabel / NoAutoRowLabel (M14, LIA-613): the no-auto
	// label's two faces at this sweep — the poller applies its
	// configured label name to the PR's labels and to the row's labels
	// and reports both as booleans (the engine never learns the label
	// name). Rides the state observation of an OPEN PR. The poller
	// path only: the faces are GitHub's observation and the row's
	// board state, and a face path that sets them claims an
	// observation it did not make (refused, like the check half).
	NoAutoPRLabel  bool `json:"no_auto_pr_label,omitempty"`
	NoAutoRowLabel bool `json:"no_auto_row_label,omitempty"`
	// The diff observation half (R2, LIA-725): the PR's changed-file
	// list, diff size, and the distinct commit authors — the facts the
	// routing's diff-touching conditions read (sensitive, touches,
	// diff_over, multi_author). The poller path only, like the check
	// half: the files and the authors are GitHub's observation under
	// the operator's credential, and a face path that sets them claims
	// an observation it did not make. Orthogonal to the other halves —
	// a diff observation touches only the diff columns, and a state /
	// verdict / check observation preserves them.
	Files     []string `json:"files,omitempty"`
	DiffFiles int      `json:"diff_files,omitempty"`
	DiffLines int      `json:"diff_lines,omitempty"`
	Authors   []string `json:"authors,omitempty"`
	// HeadSHA is the diff observation's change guard: the PR's head
	// commit the half was read at. The poller's re-read law reads it
	// (it re-reads the half only when the head moves); the engine
	// stores it on the fact row so the next sweep's guard is a local
	// read, not a GitHub call.
	HeadSHA string `json:"head_sha,omitempty"`
	// RequestedReviewers is the set of reviewers the forge shows as
	// requested on an OPEN PR at this observation (the forge-side
	// review request: the poller's reading of the PR's
	// requested_reviewers field, the forge logins as the forge lists
	// them. Rides an OPEN state observation, poller path only (the
	// NoAuto faces' law mirrored): the engine diffs the set against
	// the stored one and wakes each NEWLY added registered board agent
	// once (the EventMentioned shape of the board review gate's
	// reviewer ping). nil = not observed this report (the stored set
	// is preserved, no diff); an empty non-nil set = observed with no
	// reviewers requested (the stored set shrinks — a later re-request
	// re-arms the wake).
	RequestedReviewers []string `json:"requested_reviewers,omitempty"`
}

// PRCommentObs is one observed GitHub comment on a task's referenced PR
// (LIA-469, docs/github-integration.md): the poller's observation
// carried across the process boundary. The engine owns the law — which
// observations are new (the cursor) and what each one writes (one
// poller-authored task comment + one event).
type PRCommentObs struct {
	Endpoint string // "issue" | "review" — the two comment endpoints
	ID       int64  // the GitHub comment ID (the cursor's unit)
	Author   string // the human reviewer's login
	Body     string // the comment text, verbatim
	URL      string // the comment's html_url (the Source: line)
	At       time.Time
}

// AutoMergeRecord is the board's auto-merge policy's audit record (M11,
// LIA-130, docs/llm-surfaces.md §5): one event per auto-merged PR,
// written by the board (MergeActor) through the engine's RecordAutoMerge
// path — a board-side act like the poller's fact reports, not a face
// surface. PR must match a kind="pr" artifact on the task (the same join
// law as a PR-fact report); MergeCommit is the merge the policy performed
// (the GitHub merge response's sha). ChangedFiles / DiffLines are the
// PR's diff size at merge time (the bound evidence).
type AutoMergeRecord struct {
	PR           string `json:"pr"`
	MergeCommit  string `json:"merge_commit"`
	ChangedFiles int    `json:"changed_files"`
	DiffLines    int    `json:"diff_lines"`
	// Proof — the proof that backed the merge (M13, LIA-368): "bar"
	// (a green standing-bar check run) or "relaxed" (the run was absent
	// and the board's explicit setting tolerated it). Absent on records
	// written before the field (the event's data omits it).
	Proof string `json:"proof,omitempty"`
	// Role — the row's status when the merge acted (R4 of the
	// review-rules rollout): the active status (the pre-R4 law — every
	// merge today) or the review status (the agent-class admission —
	// merge-then-approve: the merge runs in parallel with the agent
	// review, not in series behind it). Absent on records written
	// before the field (the event's data omits it).
	Role string `json:"role,omitempty"`
}

// AutoMergeFailedRecord is the merge-failure attention event's payload
// (M12, LIA-239): the PR ref and the merger's failure class (the
// merger.go constants: conflict / forbidden / not-found / unreachable).
type AutoMergeFailedRecord struct {
	PR    string `json:"pr"`
	Class string `json:"class"`
}

// BuildBrokenRecord is the post-merge build check's failure payload
// (LIA-1213): the PR ref, the merge commit the check built, and the
// capped build output's tail (the detail the mark snippet rides). The
// caller is the board's build checker (a board-side act, not a face
// surface); the detail arrives already redacted (the no-secrets-in-logs
// law — the checker applies the merger's redaction before recording).
type BuildBrokenRecord struct {
	PR          string `json:"pr"`
	MergeCommit string `json:"merge_commit"`
	Detail      string `json:"detail"`
}

// BuildCleanRecord is the post-merge build check's success payload
// (LIA-1213): the PR ref and the merge commit the check built green.
type BuildCleanRecord struct {
	PR          string `json:"pr"`
	MergeCommit string `json:"merge_commit"`
}

// OwnerPushRecord is the owner push channel's delivery record (LIA-440,
// docs/llm-surfaces.md §4b): one event per delivered wake, written
// by the board (PushActor) through the engine's RecordOwnerPush path —
// a board-side act like RecordAutoMerge, not a face surface. Condition
// is the wake class (attention-mark | terminal | awaiting-merge); Seq
// is the trigger event's seq in the activity log (the cursor the
// channel's resume derives from); Mark is the attention mark string
// (attention-mark only — the envelope's payload beside the identity).
type OwnerPushRecord struct {
	Condition string `json:"condition"`
	Seq       int64  `json:"seq"`
	Mark      string `json:"mark,omitempty"`
}

// OwnerPushFailedRecord is the failing-delivery mark's payload (LIA-440,
// the §4b law): the wake class, the trigger's seq, and the delivery
// failure class (the ownerpush constants: refused | unreachable).
type OwnerPushFailedRecord struct {
	Condition string `json:"condition"`
	Seq       int64  `json:"seq"`
	Class     string `json:"class"`
}

// Recurrence is the engine-native recurrence declaration (LIA-452,
// docs/engine-features.md): a period plus EXACTLY ONE of Until or
// Count (neither and both are a named refusal on write). The schedule
// is anchored to the arm instant (the row's created_at); run N is due
// at arm + N*period. A spent declaration (the last run spawned) stops
// spawning; the row stays a normal task.
type Recurrence struct {
	Period string `json:"period"`          // a positive duration string ("24h")
	Until  string `json:"until,omitempty"` // an RFC3339 instant
	Count  int    `json:"count,omitempty"` // a positive run count
}

// TaskSpec is the task-creation request (§18.3 POST .../tasks). Faces apply
// the defaults (title required; priority default 2; status default the
// board's start role) — the engine validates what it is given.
type TaskSpec struct {
	Title       string   `json:"title"`
	Description string   `json:"description,omitempty"`
	Priority    int      `json:"priority,omitempty"`
	Reviewer    string   `json:"reviewer,omitempty"`
	Labels      []string `json:"labels,omitempty"`
	// Risk — the risk level declared at creation (LIA-575): "",
	// "low", "medium", or "high"; the engine validates it (anything
	// else = a named refusal — the row is not created).
	Risk string `json:"risk,omitempty"`
	// Steps — the checklist declared at creation (the steps feature,
	// PR 1): an ordered list of {text, state}; the engine validates
	// the shape on write (a malformed step is a named refusal — the
	// row is not created), empty = no checklist (byte-for-byte
	// today's row).
	Steps []Step `json:"steps,omitempty"`
	// Paths — the scope drift's declared scope (M11, LIA-127,
	// docs/llm-surfaces.md §2 fear 3): the repo-relative path globs
	// the task's work may touch. Validated on write (internal/scope);
	// empty = the default scope (the whole repo minus the protected trio).
	Paths []string `json:"paths,omitempty"`
	// Artifacts — the deliverables declared at creation (the auto-link
	// clobber, LIA-504): validated through the patch-surface law
	// (ValidateArtifacts) and stored with the row. A row created with a
	// kind="pr" artifact is immune to the auto-link's create-only
	// upsert — the citation-driven writer leaves it exactly as is.
	// The cross-review row declares the PR it reviews at creation.
	Artifacts []Artifact `json:"artifacts,omitempty"`
	Parent    string     `json:"parent,omitempty"` // parent task key
	BlockedBy []string   `json:"blocked_by,omitempty"`
	Status    string     `json:"status,omitempty"`
	// Ordered — the ordered-container flag (M13, LIA-342): when true,
	// creating a child of this task auto-blocks it on the newest existing
	// sibling. Default false (no auto-blockers, byte-for-byte today).
	Ordered bool `json:"ordered,omitempty"`
	// Template — the task template name (M13, LIA-457): the engine's
	// CreateTask resolves it (the CLI's lookup order: the operator
	// directory, the per-board directory, the built-ins) and the skeleton
	// fills the fields the spec leaves empty — an explicit spec field wins
	// over the template. Unknown or ill-shaped = a named refusal. The CLI
	// face resolves at the face instead (the flag) and never sets this.
	Template string `json:"template,omitempty"`
	// A2AID, when set, stamps the task row with the A2A task UUID (§18.5):
	// the A2A face passes its id space at creation so both id spaces
	// resolve from the board row (board read finds the A2A side, the A2A
	// store finds the board side). Not wire-settable on the batch create
	// (the A2A face's private id space): json:"-".
	A2AID string `json:"-"`
	// Due — the task's own schedule (LIA-248): nil = unscheduled.
	Due *time.Time `json:"due,omitempty"`
	// Recurrence — the engine-native recurrence declaration (LIA-452):
	// nil = no declaration = today's row, byte-for-byte. Validated on
	// write; creation-time only (the patch surface never carries it).
	Recurrence *Recurrence `json:"recurrence,omitempty"`
	// ScheduledWake — the engine-native scheduled-wake declaration:
	// nil = no declaration = today's row, byte-for-byte. Validated on
	// write; creation-time only (the patch surface never carries it).
	ScheduledWake *ScheduledWake `json:"scheduled_wake,omitempty"`
	// Children — the atomic multi-row create (LIA-450): a tree of child
	// specs created in the SAME transaction as the root (all-or-nothing).
	// A child's parent is its containing node (the tree position is the
	// parent); a child naming a different parent is a refusal. Keys are
	// assigned depth-first (root, then each node's children in array
	// order); blocked_by is validated unchanged (the key must exist on
	// this board) — a sibling's row exists in the create transaction,
	// so an in-tree blocker is legal (the tree can express its own run
	// order); a missing out-of-tree key is the usual refusal. A spec
	// without children is a single create, byte-for-byte.
	Children []TaskSpec `json:"children,omitempty"`
}

// ErrorBody is the canonical error envelope payload (§18.2).
type ErrorBody struct {
	Code      string `json:"code"`
	Message   string `json:"message"`
	Key       string `json:"key,omitempty"`
	Retryable bool   `json:"retryable"`
}

// ErrorEnvelope wraps ErrorBody: {"error": {...}}.
type ErrorEnvelope struct {
	Error ErrorBody `json:"error"`
}

// Canonical error codes (§18.2).
const (
	CodeBadRequest          = "BAD_REQUEST"
	CodeAuthRequired        = "AUTH_REQUIRED"
	CodeNotFound            = "NOT_FOUND"
	CodeVersionConflict     = "VERSION_CONFLICT"
	CodeForbiddenTransition = "FORBIDDEN_TRANSITION"
	CodeNotReady            = "NOT_READY"
	CodeNoteRequired        = "NOTE_REQUIRED"
	CodeReviewGate          = "REVIEW_GATE"
	CodeNotAssignee         = "NOT_ASSIGNEE"
	CodeForbidden           = "FORBIDDEN"
	CodeWorkflowInvalid     = "WORKFLOW_INVALID"
	// CodeGateFailed (M12, LIA-142): the pre-end command gate refused the
	// move into the gated end status — non-zero exit, timeout, or the
	// command could not run (fail-closed, docs/engine-law.md §6).
	// 409 class (the state-based move-refusal codes).
	CodeGateFailed = "GATE_FAILED"
	// CodeRateLimited (M12, LIA-162): the per-IP auth limiter refused
	// the request — the burst from this address is spent, the bucket
	// refills (the Retry-After header carries the wait). Distinct from
	// AUTH_REQUIRED (a wrong/missing token): the token may be right,
	// the rate is not.
	CodeRateLimited = "RATE_LIMITED"
	// CodeConflict (M7 D5): the object exists but its state refuses the
	// operator verb (a board with live tasks, a task with history, an
	// alive agent). Distinct from VERSION_CONFLICT (an optimistic-
	// concurrency miss): no retry with a fresh version can succeed.
	CodeConflict = "CONFLICT"
	// CodeArtifactRequired (M13, LIA-341): the move into an end-role
	// status whose config carries requires_artifact was refused — the
	// row carries no artifact row, and the board demands the hard-
	// evidence half of the done gate (the note half is NOTE_REQUIRED).
	// 409 class (the state-based move-refusal codes).
	CodeArtifactRequired = "ARTIFACT_REQUIRED"
	// CodeChildrenOpen (M13, LIA-342): the container gate refused the
	// move into an end role — the task HAS children and at least one is
	// not itself in an end role (a container is not complete until its
	// children are). 409 class (the state-based move-refusal codes);
	// not retryable (closing a child is the fix, not a retry).
	CodeChildrenOpen = "CHILDREN_OPEN"
	// CodePRNotMerged (M13, LIA-582): the premature-done gate refused
	// the move to the primary end (done) — the row carries a kind="pr"
	// artifact whose observed PR fact is open or closed without a merge
	// (the merge-gate twin of the 2026-11-26 premature-done incident).
	// The refusal names the PR ref. A ref with NO observed fact passes
	// (the poller is a convergence mechanism, not real-time — LIA-476:
	// the merged wake can arrive long after the merge, and a merely
	// unobserved PR must not lock the row); the operator's forced move
	// stands over the gate by law. 409 class; not retryable (the merge
	// is the fix, not a retry).
	CodePRNotMerged = "PR_NOT_MERGED"
	// CodeAmendForbidden (M13, LIA-345): the amend (title/description)
	// was refused because the row's text is locked — the row is claimed
	// (any assignee) or carries an artifact. The audit law: text an
	// agent can read while working must not move under it. 409 class
	// (the state-based refusal codes); not retryable (the state, not a
	// concurrent write, is the refusal).
	CodeAmendForbidden = "AMEND_FORBIDDEN"
	// CodeGhostWrite (M14, LIA-615): the remote client's read-back
	// verification refused the write — the write verb returned a 200
	// success envelope, but the follow-up GET of the row does not carry
	// the expected status or a version at or above the envelope's
	// (the 2026-11-27 lost done write: a 200 served by an instance that
	// was not the live serve). Client-side code: it has no HTTP status
	// (the server answered 200; the client is the one that caught the
	// mismatch), and the CLI maps it to exit 1 by the default. A
	// success envelope the durable store does not back is worse than an
	// error — agents proceed on it — so the guard refuses.
	CodeGhostWrite = "GHOST_WRITE"
	CodeInternal   = "INTERNAL"
)

// Error is the in-process error type shared by the engine, the REST layer,
// the CLI, and the MCP tools. Each code maps to exactly one HTTP status:
//
//	400 BAD_REQUEST
//	401 AUTH_REQUIRED
//	403 NOT_ASSIGNEE, FORBIDDEN
//	404 NOT_FOUND
//	429 RATE_LIMITED
//	409 VERSION_CONFLICT, FORBIDDEN_TRANSITION, NOT_READY,
//	      NOTE_REQUIRED, REVIEW_GATE, WORKFLOW_INVALID, CONFLICT,
//	      ARTIFACT_REQUIRED, CHILDREN_OPEN, AMEND_FORBIDDEN
//	500 INTERNAL
//
// CLI exit codes: 0 ok · 1 BAD_REQUEST/AUTH_REQUIRED/INTERNAL/transport ·
// 2 NOT_FOUND · 3 VERSION_CONFLICT · 4 all other 409-class codes incl.
// NOT_ASSIGNEE (see cli.exitCodeFor).
type Error struct {
	Code      string
	Message   string
	Key       string
	Retryable bool
}

func (e *Error) Error() string {
	if e.Key != "" {
		return e.Code + " (" + e.Key + "): " + e.Message
	}
	return e.Code + ": " + e.Message
}

// New builds a canonical error.
func New(code, message string) *Error { return &Error{Code: code, Message: message} }

// BadRequest is a BAD_REQUEST canonical error.
func BadRequest(msg string) *Error { return New(CodeBadRequest, msg) }

// NotFound is a NOT_FOUND canonical error.
func NotFound(what string) *Error {
	return &Error{Code: CodeNotFound, Message: what + " not found"}
}

// Conflict is a CONFLICT canonical error (M7 D5 delete refusals).
func Conflict(msg string) *Error { return New(CodeConflict, msg) }

// Internal is a retryable INTERNAL canonical error.
func Internalf(format string, args ...any) *Error {
	return &Error{Code: CodeInternal, Message: fmt.Sprintf(format, args...), Retryable: true}
}

// Keyf builds a canonical error carrying a task key.
func Keyf(code, msg, key string) *Error {
	return &Error{Code: code, Message: msg, Key: key}
}

// As extracts the canonical error from err, if any.
func As(err error) (*Error, bool) {
	var e *Error
	if errors.As(err, &e) {
		return e, true
	}
	return nil, false
}
