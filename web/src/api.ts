// api.ts — the TS client over the contracted REST (M12, LIA-154):
// openapi.json as the type source (hand-mirrored here, no runtime
// dependencies), one fetch call site (request), an injectable fetcher
// (the tests run the same code against a fake).
//
// The wire contract law this file carries (pinned by web/tests and by
// internal/api/board_test.go over the emitted dist/):
//   * every data call is a call to request() below — the page has no
//     second channel to the network;
//   * the only routes reachable from the page are the ones in the
//     method bodies below: the board's GET routes plus the M12 minimal
//     write surface (create, comment, move, claim), extended by the
//     admin surface (M13, LIA-373: the deployment read, the workflow
//     editor, the token and account management — every one of them an
//     existing engine route, no law bypassed);
//   * the bearer token arrives from the page (the in-page field or the
//     remember surface — the URL carries no credential since M13,
//     LIA-319) and lives in memory only: never persisted, sent only to
//     this origin, as the Authorization header of every request.

// ---- types (mirroring openapi.json / internal/model) ----------------

export interface Artifact {
  kind: string;
  ref: string;
  url?: string;
  note?: string;
  // The renderable kinds (M13, LIA-312): the deliverable rides inline.
  body?: string;
  commit?: string;
  // The pinned-document hash (M13, LIA-365): the sha256 of the file the
  // ref names (64 lowercase hex). When present, the reader verifies the
  // file's hash before acting — drift is a named error, never silent.
  sha?: string;
}

// ReviewDecision — a row's declared review decision (the review-rules
// rollout, R1; LIA-724, docs/review-rules.md): who must pass the
// row's gate and why. Class is a closed vocabulary: "none" (no review
// required — the default), "agent" (a live non-assignee reviewer-role
// agent approves), "human" (the operator/owner principal approves).
// Board-written (the routing, the reflexes, the owner's naming) — no
// face sets it; absent (undefined) = no decision recorded.
export interface ReviewDecision {
  class: string; // "none" | "agent" | "human"
  reviewer?: string; // named approver (""/absent for the none class)
  reason: string; // why — the transparency law: a decision without a reason is not a decision
  rule?: string; // the routing-table entry that fired (absent when set by hand)
  decided_at: string; // ISO-8601
  decided_by: string; // "board" (routing/reflex) or the naming principal
}

// TraceStep — one rendered step of a row's decision trace: the event's
// instant, its kind, and the one-line summary the composer derives
// (deterministic — the composer names a summary for every kind it
// admits). The wire twin of the Go model's TraceStep (internal/why).
export interface TraceStep {
  at: string; // "2006-01-02T15:04:05Z"
  kind: string; // the event kind
  summary: string; // the one-line summary
}

// DecisionTrace — the per-row "why" read (the review-rules rollout, R1):
// the row's current review decision (absent = none recorded)
// beside the chronological chain of the events that explain it. The
// node graph's data source (the detail overlay's progression view) — a
// pure composition over the row's event log (no new state).
export interface DecisionTrace {
  task: string;
  decision?: ReviewDecision;
  trace: TraceStep[];
}

// Step — one element of a task's checklist (the steps feature, PR 1):
// agent-declared data, exactly like the risk level — the engine stores,
// returns, and validates the shape; it never enforces order or
// completeness.
export interface Step {
  text: string; // a line, not a paragraph (non-empty, at most 500 chars)
  state: string; // "pending" | "done" | "cancelled"
}

export interface Task {
  id: number;
  key: string;
  board: string;
  title: string;
  description: string;
  status: string;
  priority: number;
  assignee: string;
  reviewer: string;
  labels: string[];
  artifacts?: Artifact[];
  paths?: string[];
  parent: string | null;
  blocked_by: string[];
  blocked_status?: string;
  blocked_reason?: string;
  attention_reason?: string;
  attention_since?: string;
  claim_expires_at: string | null;
  /** the last auto-merge gate refusal reason (M13, LIA-367): board-written, absent while the row has no refusal */
  last_gate_refusal?: string;
  /** the task's own schedule (LIA-248); ISO-8601; absent = unscheduled */
  due?: string;
  /** the task's risk level (M13, LIA-575, agent-declared): "low" | "medium" | "high"; absent = the low behavior (pre-v30 rows by construction) */
  risk?: string;
  /** the task's checklist (the steps feature, PR 1): an ordered list of {text, state} steps — agent-declared data, exactly like the risk level (the engine stores, returns, and validates the shape; it never enforces order or completeness). Omitted when empty. */
  steps?: Step[];
  /** the row's declared review decision (the review-rules rollout, R1; LIA-724): who must pass the gate and why. Board-written; absent = no decision recorded (the pre-routing world: the reviewer field alone decides the gate) */
  review_decision?: ReviewDecision;
  created_by: string;
  updated_by: string;
  a2a_id?: string;
  created_at: string;
  updated_at: string;
  version: number;
}

export interface Comment {
  id: number;
  task: string;
  author: string;
  body: string;
  at?: string;
  created_at: string;
}

export interface EventItem {
  seq: number;
  at: string;
  board: string;
  task?: string;
  kind: string;
  actor: string;
  data: Record<string, unknown>;
}

export interface EventsPage {
  items: EventItem[];
  last_seq: number;
}

export interface Status {
  key: string;
  label: string;
  role: string; // start | ready | active | review | blocked | end
  requires_note?: boolean;
  // The done gate's evidence half (M13, LIA-341): moves into this
  // end-role status are refused unless the task carries at least one
  // artifact (ARTIFACT_REQUIRED). Absent = today, byte-for-byte.
  requires_artifact?: boolean;
  // The pre-end command gate (end-role statuses only; absent = the
  // status is ungated). docs/engine-law.md §3.
  gate?: GateConf | null;
}

// ClaimConf — the atomic claim's effective configuration (the board
// workflow's claim object): the per-agent held cap (LIA-46; absent/0 =
// the engine default 1) and the per-task attempt ceiling (M11, LIA-121;
// absent/0 = off).
export interface ClaimConf {
  from: string; // the ready-role status
  to: string; // the active-role status
  ttl_min: number;
  max_held?: number;
  max_attempts?: number;
}

// The pre-end command gate as the board payload carries it (M12,
// LIA-142). The page displays it, never runs it — the engine is the
// only executor.
export interface GateConf {
  cmd: string; // the executable, absolute path
  argv?: string[]; // element-per-argument
  env?: string[]; // the server-env allowlist passed to the child
  timeout_s?: number; // the wall-clock bound; absent = 60
}

export interface AttentionConf {
  active_stale_min?: number; // absent = the engine default 240
  blocked_stale_min?: number; // absent = the engine default 720
  review_stale_min?: number; // absent = the engine default 720
  review_unclaimed_min?: number; // absent = the engine default 120 (R2)
  reviewer_stale_days?: number; // absent = the engine default
  due_overdue?: boolean; // opt-in (M13, LIA-350): absent/false = off
  cost_bound?: number; // R2: absent/0 = off, else the review cost bound
}

// ReviewRule — one entry of the board's review decision table (R2): a
// named condition from the closed vocabulary (label:<x>, sensitive,
// touches:<path>, touches_core:<path>, diff_over[:<n>], multi_author,
// owner-named, default) and the review class it yields (none/agent/
// human). First-match-wins. Operator-class to change (the engine
// refuses an agent-class diff on routing, like auto_merge.proof).
export interface ReviewRule {
  if: string;
  class: string;
}

// AutoMergeConf — the board's auto-merge policy (M11, LIA-130):
// the proof mode of the gate chain the policy runs before merging,
// and the per-board posture (LIA-968).
export interface AutoMergeConf {
  proof?: string; // absent = the server default
  // enabled — the per-board posture (LIA-968): absent or true inherit
  // the server-wide LIAISELY_AUTO_MERGE posture; false is an explicit
  // per-board OFF (the board-off gate refuses every row on THIS board
  // while other boards on the same instance keep merging).
  enabled?: boolean;
}

export interface Workflow {
  statuses: Status[];
  claim: ClaimConf;
  review: {
    gated_by: string;
    routing?: ReviewRule[]; // the decision table (R2); phase 2 edits it
    sensitive_paths?: string[]; // one list, two readers: routing + auto-merge (R2)
  };
  attention?: AttentionConf;
  auto_merge?: AutoMergeConf;
}

export interface Board {
  key: string;
  name: string;
  key_prefix: string;
  workflow?: Workflow | null;
  created_at: string;
  // The mode-B owner account (M12 #3, LIA-153); absent on a mode-A
  // board.
  owner?: string;
  // The board's free-text input cap in bytes (M13, LIA-339); absent =
  // the server default. Create-time only: there is no change route.
  input_cap?: number;
  // The board's event retention window in seconds (M13, LIA-338);
  // absent = inherit the server's --retention flag. Create-time only.
  retention?: number;
  // The board-level override of the diff-bound gate's file/line bounds
  // (M13, LIA-577); absent/0 = inherit the startup env resolution.
  // Settable live from the admin view (operator class only).
  automerge_max_files?: number;
  automerge_max_lines?: number;
  // The board's GitHub repo binding: owner/repo — the repo a URL-less
  // PR artifact and discovery observe against; absent/"" = the
  // deployment's configured repo (LIAISELY_GITHUB_REPO) answers.
  // Settable live from the admin view (operator class only).
  github_repo?: string;
}

export interface BoardPage {
  items: Board[];
  next_cursor?: string;
}

export interface TaskPage {
  items: Task[];
  next_cursor?: string;
}

// Document — one row of the board's document entity
// (docs/product-direction.md): a versioned, sha-pinned, owner-scoped
// reference that is NOT a work item (no claim, no lifecycle, no review).
// The sha is over the body bytes only — a title-only edit bumps the version
// and keeps the sha, so a rename never breaks a pin.
export interface Document {
  key: string; // DOC-<n> — its own sequence, never reused after delete
  title: string;
  body: string;
  sha: string; // sha256 of the body bytes
  owner: string;
  labels: string[];
  version: number;
  refs: string[]; // the task keys this document points at (same board)
  created_by: string;
  updated_by: string;
  created_at: string;
  updated_at: string;
}

// DocumentRevision — one entry of a document's revision log (the create is
// version 1; transfer and delete are recorded revisions, never erasures).
export interface DocumentRevision {
  version: number;
  sha: string;
  actor: string;
  note: string;
  at: string;
}

// DocumentView — the get route's envelope: the document + its revision log.
export interface DocumentView {
  document: Document;
  revisions: DocumentRevision[];
}

export interface DocumentPage {
  items: Document[];
  next_cursor?: string;
}

export interface CommentPage {
  items: Comment[];
  next_cursor?: string;
}

export interface Agent {
  name: string;
  alive: boolean;
  last_seen: string;
  held_task?: string;
  blocked_task?: string;
}

export interface WhoPage {
  items: Agent[];
}

// RosterItem — one board-roster row (M13, LIA-324): the token inventory's
// metadata (kind, has_token, issued_at — never the token VALUE: only its
// hash exists, in the store) plus the per-board liveness (alive/last_seen
// from the board touch, the held task where one is held). A token holder
// that never touched the board has absent liveness; an agent that touched
// the board without a token has has_token false.
export interface RosterItem {
  name: string;
  kind: string;
  alive: boolean;
  last_seen?: string;
  held_task?: string;
  has_token: boolean;
  issued_at?: string;
}

export interface RosterPage {
  items: RosterItem[];
}

// AttentionReason — one pending-decision class on an attention entry
// (M13, LIA-311): the engine's classes are review-gate (the actor is
// the reviewer of a review-role row), mention (the actor is @mentioned
// with no later comment by the actor in the thread; comment_seq is that
// comment's sequence in the thread), ops-block (a blocked row with the
// [ops] label), and merge-gate (a kind-"pr" artifact's PR is open).
export interface AttentionReason {
  reason: string;
  comment_seq?: number;
}

// AttentionTask — the entry's task summary (M13, LIA-311): enough to
// act on without a follow-up read.
export interface AttentionTask {
  title: string;
  status: string;
  priority: number;
  assignee?: string;
  reviewer?: string;
  created_at: string;
  // The recorded review decision's class (R1, R5's visibility): absent
  // when the row carries no recorded decision (the uncomputed row).
  review_class?: string;
}

// AttentionEntry — one row of the per-actor attention projection
// (M13, LIA-311): a task whose pending decisions need the actor's
// click. A row matching several classes appears once, carrying every
// reason.
export interface AttentionEntry {
  key: string;
  reasons: AttentionReason[];
  task: AttentionTask;
}

export interface AttentionPage {
  items: AttentionEntry[];
  next_cursor?: string;
}

// ---- admin surface types (M13, LIA-373) -----------------------------
// The portal's admin section: the deployment layer read (GET /info),
// the board workflow edit, the agent token and account
// management. No secret value crosses the wire: tokens are set/unset
// or minted-once, never listed.

// InfoAgent — one row of Info's roster: the agent name, its principal
// kind (agent | operator), and its current configuration (LIA-691: the
// admin roster editor reads capabilities + roles to pre-populate the
// per-agent editor, so a save never clears what the operator can see).
export interface InfoAgent {
  name: string;
  kind: string;
  capabilities: string[];
  roles: string[];
  // LIA-707: the per-agent liveness, so the admin roster renders a dead
  // agent's age at a glance (the same data /who carries).
  last_seen: string;
  alive: boolean;
}

// AgentConfig — the PATCH /api/v1/agents/{agent} response (M7 D0,
// LIA-441): the agent's name and its (just-set) capability and role sets,
// plus the liveness the store derives. `capabilities` is always present;
// `roles` is omitempty on the wire (absent when empty), so it is optional
// here — a reader treats a missing `roles` as [].
export interface AgentConfig {
  name: string;
  capabilities: string[];
  roles?: string[];
  first_seen?: string;
  last_seen?: string;
  alive: boolean;
}

// InfoRate — one rate limiter's effective setting in the limiter's own
// units: burst capacity (requests) and refill (tokens per second — the config flags are
// per-minute and the limiter converts).
export interface InfoRate {
  capacity: number;
  refill_per_s: number;
}

// InfoRateLimits — the two rate limiters (per-IP, per-token).
export interface InfoRateLimits {
  ip: InfoRate;
  token: InfoRate;
}

// InfoAttention — the engine's attention-stale defaults (minutes); a
// board's attention config resolves against them (zero = default).
export interface InfoAttention {
  active_stale_min: number;
  blocked_stale_min: number;
  review_stale_min: number;
}

// InfoAutoMerge — the effective auto-merge bounds (M11, LIA-576):
// what the poller's gate chain actually reads (absent = the poller's
// opt-in is off).
export interface InfoAutoMerge {
  on: boolean; // the posture: on = the merge act is enabled (the perimeter law's opt-in)
  max_lines: number; // the diff bound on total lines
  max_files: number; // the diff bound on changed files
  frozen: boolean; // the operator's kill switch
  no_auto_label: string; // the row opt-out label
}

// InfoBackup — the scheduled snapshot job's effective configuration;
// absent in Info when the job is off.
export interface InfoBackup {
  dir: string;
  every_s: number; // the snapshot period, seconds
  keep: number; // snapshots retained; <= 0 prunes nothing
}

// Info — the GET /api/v1/info response: the effective DEPLOYMENT
// configuration as the server runs it (docs/configuration.md). The
// caller's class (shared | operator) is reported, never a secret
// value.
export interface Info {
  server: string; // the build identity (the /healthz version)
  db_path: string;
  listen: string;
  strict_tokens: boolean;
  token_set: boolean; // the shared token is set or unset, never its value
  claim_ttl_min: number; // the default claim TTL (new boards)
  base_url?: string;
  default_agent?: string;
  tls: boolean; // HTTPS-only listen
  retention_s?: number; // the compaction window; absent = off
  retention_every_s?: number; // the compaction period; absent = off
  backup?: InfoBackup;
  github_poller: boolean;
  auto_merge?: InfoAutoMerge; // the effective bounds when the poller is on
  otlp: boolean;
  agents: InfoAgent[];
  caller: string; // "shared" (the shared token) | "operator" (tokenless local or a locked operator-kind token)
  // The running state (M13, LIA-391): the two rate limiters' effective
  // settings, the engine's attention defaults, and the uptime.
  rate: InfoRateLimits;
  attention_defaults: InfoAttention;
  uptime_s: number;
}

// TokenInfo — one agent's personal-token state (never the token value).
export interface TokenInfo {
  agent: string;
  kind: string; // agent | operator
  has_token: boolean;
  issued_at?: string;
}

export interface TokenPage {
  items: TokenInfo[];
}

// TokenResult — the mint response: the raw token, printed exactly once.
export interface TokenResult {
  agent: string;
  kind: string;
  token: string;
  issued_at?: string;
}

// AccountRow — one mode-B owner account (M12 #3, LIA-153): token state
// + the owned boards.
export interface AccountRow {
  name: string;
  has_token: boolean;
  issued_at?: string;
  created_at: string;
  boards: string[];
}

export interface AccountPage {
  items: AccountRow[];
}

// AccountResult — the account-create response: the raw token, printed
// exactly once.
export interface AccountResult {
  name: string;
  token: string;
  created_at: string;
}

/** The caller's own identity (M13, LIA-387): agent + kind. kind is
    one of agent, operator, account, shared, open. */
export interface Me {
  agent: string;
  kind: string;
}

/** The server-side session (LIA-401): the one-time-token-entry result.
    id is the session's bearer credential — shown exactly once, in the
    create response (only its hash is stored server-side). subject and
    kind are locked at login: every request riding the session acts as
    this subject, with this class's rules. */
export interface Session {
  id: string;
  subject: string;
  kind: string;
  created_at: string;
  expires_at: string;
  last_used_at: string;
}

export interface BlockedOldest {
  key: string;
  age_h: number;
}

export interface HeldRow {
  key: string;
  assignee: string;
  claim_age_h: number;
}

export interface DeadReviewerRow {
  key: string;
  reviewer: string;
  age_h: number;
}

export interface WaitingOn {
  oldest_by_status?: Record<string, BlockedOldest>;
  held?: HeldRow[];
  dead_reviewer?: DeadReviewerRow[];
}

// DoneOpenPRRow — a terminal-status row with a still-open PR fact
// (LIA-275): the row is done, the PR is open, the merge waits in the
// owner's queue. age_h is the time in the terminal status.
export interface DoneOpenPRRow {
  key: string;
  pr: string;
  age_h: number;
}

export interface AgentStats {
  done: number;
  active: number;
}

export interface PRPoller {
  facts: number;
  stateless: number;
}

export interface Stats {
  by_status: Record<string, number>;
  blocked_oldest: BlockedOldest | null;
  by_agent: Record<string, AgentStats>;
  last_seq: number;
  uptime_s: number;
  attention?: string[];
  fail_pending?: string[];
  pr_poller?: PRPoller;
  waiting_on?: WaitingOn;
  done_open_pr?: DoneOpenPRRow[];
  // The review visibility funnel (R5 of the review-rules rollout):
  // the in-review rows (class, reviewer, time, the firing mark) and the
  // trailing-24h completions by path. Absent when the board is quiet.
  review_funnel?: ReviewFunnel;
  // The merged cross-board view (?all=1, M13, LIA-347): one row per
  // reachable board (board-key ascending), the per-board attention
  // arrays, and the unreachable boards named (the LIA-453 overview).
  boards?: StatsBoard[];
  skipped?: string[];
}

/* The review funnel (R5): pure composition of the stored decisions,
   the event log, and the roster (the server composes; the shapes
   mirror openapi.json). */

export interface ReviewFunnel {
  in_review: ReviewFunnelRow[];
  last_24h: ReviewFunnelCounts;
}

export interface ReviewFunnelRow {
  key: string;
  class?: string; // "" = uncomputed (no recorded decision)
  reviewer?: string;
  age_h: number;
  mark?: string; // the firing attention mark (the "why stuck" one-liner)
}

export interface ReviewFunnelCounts {
  auto_merged_bar: number;
  auto_merged_relaxed: number;
  agent_approved: number;
  human_approved: number;
  rejected: number;
}

export interface StatsBoard {
  board: string;
  attention: string[];
}

/* The rollup endpoints (the portal's views over the deterministic
   rollups — LIA-443): the digest is the snapshot rollup (E3, LIA-262),
   the report the time-series rollup (LIA-247). Shapes mirror
   openapi.json (DigestRollup / Report); the wire emits absent maps
   and pointers as no field (omitempty). */

export interface RollupWindow {
  since?: string; // absent = the full history
  until: string;
}

export interface DigestOldestOpen {
  key: string;
  age_h: number;
}

export interface DigestRollup {
  board: string;
  window: RollupWindow;
  by_status: Record<string, number>;
  completed_by_agent?: Record<string, number>;
  created: number;
  done: number;
  reviewed: number;
  oldest_open?: DigestOldestOpen;
}

export interface ReportPercentiles {
  n: number;
  p50_h: number;
  p90_h: number;
}

export interface ReportTaskTimes {
  key: string;
  actor: string;
  status: string;
  done_at: string;
  lead_h: number;
  cycle_h: number | null; // nil: never entered an active status
}

export interface ReportOldestWaiting {
  key: string;
  status: string;
  age_h: number;
}

export interface ReportAgent {
  done: number;
  lead: ReportPercentiles;
  cycle: ReportPercentiles;
}

// The per-agent scorecard (LIA-747): the "how well" half of the report.
// The quality columns are ABSENT (not zero) on a no-gate board — the
// gate law: n/a, never a fabricated 100%.
export interface ScorecardAgent {
  done: number;
  kicks?: number;
  fail_verdicts?: number;
  judged?: number;
  first_pass?: number;
  first_pass_rate?: number; // percent, two decimals
  unreviewed_at_done?: number;
  low_sample?: boolean;
  cycle: ReportPercentiles;
  held: number;
  in_review: number;
  oldest_held?: { key: string; age_h: number };
}

export interface Scorecard {
  gated: boolean;
  by_agent?: Record<string, ScorecardAgent>;
}

export interface Report {
  board: string;
  window: RollupWindow;
  done: number;
  cancelled: number;
  lead: ReportPercentiles;
  cycle: ReportPercentiles;
  done_per_day: Record<string, number>;
  by_agent?: Record<string, ReportAgent>;
  tasks: ReportTaskTimes[];
  oldest_waiting?: ReportOldestWaiting;
  scorecard?: Scorecard;
}

export interface PRFact {
  task: string;
  pr: number;
  state: string;
  review_verdict?: string;
  review_note?: string;
}

export interface PRFactPage {
  items: PRFact[];
}

export interface TaskSpec {
  title: string;
  description?: string;
  priority?: number;
  reviewer?: string;
  labels?: string[];
  paths?: string[];
  parent?: string;
  blocked_by?: string[];
  status?: string;
  // due — the schedule's wire form (LIA-248): an ISO-8601 (RFC3339)
  // instant; absent = unscheduled (the engine's ParseDue is the law).
  due?: string;
  // risk — the risk level declared at creation (M13, LIA-575): "",
  // "low", "medium", or "high"; absent = the low behavior.
  risk?: string;
}

// LiaiselyError — the canonical error envelope, typed. An auth failure
// (401/403) is tagged so the page can tell a rejected token apart from a
// network failure (the two classes get different hints).
export class LiaiselyError extends Error {
  code: string;
  key: string;
  retryable: boolean;
  status: number;
  auth: boolean;

  constructor(code: string, message: string, key: string, retryable: boolean, status: number) {
    super(message);
    this.name = "LiaiselyError";
    this.code = code;
    this.key = key;
    this.retryable = retryable;
    this.status = status;
    this.auth = status === 401 || status === 403;
  }
}

// Fetcher — the injectable network primitive (node's global fetch and the
// browser's share this shape; the tests pass a fake).
export type Fetcher = (url: string, init: RequestInit) => Promise<Response>;

// request — the SINGLE network call site in the client. Every data call
// goes through here: the auth header is the only option beyond the
// method and the JSON body, and the error envelope is parsed once, here.
// The default fetcher is the platform's fetch — the only reference to
// the network primitive in the shipped dist/ (board_test.go pins it).
// It calls THROUGH the global, not through a stored copy: the platform
// fetch brand-checks its receiver, and an unbound copy stored on the
// client (called as `this.fetchImpl(...)`) throws "Illegal invocation" in the browser —
// the live-check law the unit tests cannot see (a fake fetcher is a
// plain function with no receiver check). The call below keeps
// `globalThis` as the receiver.
//
// No parameter properties: node's type stripping (the test runner)
// rejects them, and the browser build keeps the plain shape.
const defaultFetcher: Fetcher = (url, init) => globalThis.fetch(url, init);

class Core {
  private token: string;
  private fetchImpl: Fetcher;

  constructor(token: string, fetchImpl: Fetcher = defaultFetcher) {
    this.token = token;
    this.fetchImpl = fetchImpl;
  }

  async request<T>(method: string, path: string, body?: unknown): Promise<T> {
    const headers: Record<string, string> = {};
    if (this.token) headers["Authorization"] = "Bearer " + this.token;
    const init: RequestInit = { method, headers };
    if (body !== undefined) {
      headers["Content-Type"] = "application/json";
      init.body = JSON.stringify(body);
    }
    const r = await this.fetchImpl(path, init);
    if (!r.ok) {
      let code = "ERROR";
      let message = path + " -> HTTP " + r.status;
      let key = "";
      let retryable = false;
      try {
        const env = (await r.json()) as {
          error?: { code?: string; message?: string; key?: string; retryable?: boolean };
        };
        if (env.error) {
          code = env.error.code ?? code;
          message = env.error.message || message;
          key = env.error.key ?? "";
          retryable = env.error.retryable ?? false;
        }
      } catch {
        // a non-JSON error body: keep the HTTP-status message
      }
      throw new LiaiselyError(code, message, key, retryable, r.status);
    }
    // The body decode: the revokes (the token and account deletes,
    // M13, LIA-373) answer 204 with an empty body, so an empty body
    // is a legal success — the promise resolves undefined.
    const text = await r.text();
    return (text === "" ? undefined : JSON.parse(text)) as T;
  }
}

// The route table: the board's GET routes plus the M12 minimal write
// surface, extended by the admin surface (M13, LIA-373). The
// {key}/{taskkey}/{agent}/{name} placeholders are substituted at call
// time. board_test.go parses the emitted dist/ for these literals — the
// page cannot reach any other route.
const ROUTES = {
  boards: "/api/v1/boards",
  board: "/api/v1/boards/{key}",
  tasks: "/api/v1/boards/{key}/tasks",
  search: "/api/v1/boards/{key}/tasks/search",
  documents: "/api/v1/boards/{key}/documents",
  document: "/api/v1/boards/{key}/documents/{dockey}",
  // the document delete (LIA-800): the row goes, the key is never
  // reused, the body stays in the revision log.
  documentDelete: "/api/v1/boards/{key}/documents/{dockey}/delete",
  documentsSearch: "/api/v1/boards/{key}/documents/search", // the phase-2 search (LIA-679): phrase law, BM25 rank
  task: "/api/v1/boards/{key}/tasks/{taskkey}",
  comments: "/api/v1/boards/{key}/tasks/{taskkey}/comments",
  // The per-row "why" read (the review-rules rollout, R1): the row's
  // current review decision beside the chronological event chain that
  // explains it. The node graph's data source.
  decisionTrace: "/api/v1/boards/{key}/tasks/{taskkey}/decision-trace",
  claim: "/api/v1/boards/{key}/tasks/{taskkey}/claim",
  // The assignee's voluntary release (LIA-798): a held (active-role) row
  // returns to the ready pool (assignee + claim TTL cleared; anyone may
  // re-claim). The note is optional; it rides the event.
  release: "/api/v1/boards/{key}/tasks/{taskkey}/release",
  // The blocked row's exit (LIA-799): the engine re-arms the row at its
  // stored blocked-from status (the caller never names the target). The
  // note is optional; it rides the transition event.
  unblock: "/api/v1/boards/{key}/tasks/{taskkey}/unblock",
  // the reviewer's terminal actions (LIA-328): same action-body shape as
  // move (note + version), reviewer-gated by the engine.
  approve: "/api/v1/boards/{key}/tasks/{taskkey}/approve",
  reject: "/api/v1/boards/{key}/tasks/{taskkey}/reject",
  ask: "/api/v1/boards/{key}/ask",
  prFacts: "/api/v1/boards/{key}/pr-facts",
  roster: "/api/v1/boards/{key}/roster",
  // The per-actor attention projection (M13, LIA-311): the pending
  // decisions that need the actor's click (the dedicated view, LIA-563).
  attention: "/api/v1/boards/{key}/attention",
  // The read-only artifact render (M13, LIA-312): one artifact's
  // deliverable by list index (0-based).
  render: "/api/v1/boards/{key}/tasks/{taskkey}/artifacts/{index}/render",
  events: "/api/v1/events",
  who: "/api/v1/who",
  me: "/api/v1/me",
  stats: "/api/v1/stats",
  // The deterministic rollups (LIA-443): the snapshot (E3) and the
  // time-series (LIA-247) — window via ?since= (RFC3339, absent = all).
  digest: "/api/v1/boards/{key}/digest",
  report: "/api/v1/boards/{key}/report",
  // ---- sessions (LIA-401): one-time token entry ----
  // The exchange (POST): the caller's bearer token is exchanged ONCE
  // for a session; the id shown in the response is the bearer from then
  // on. The listing (GET) names sessions by their short prefix. The
  // revoke kills a session by its id.
  sessions: "/api/v1/sessions",
  session: "/api/v1/sessions/{id}",
  // ---- the admin surface (M13, LIA-373) ----
  // The deployment-config read (admin route: the shared token or an
  // operator-kind token; the engine refuses agent-class tokens).
  info: "/api/v1/info",
  // The workflow editor: replace the board's workflow (the engine
  // applies the change-safety rules).
  workflow: "/api/v1/boards/{key}/workflow",
  automerge: "/api/v1/boards/{key}/automerge",
  // The board's GitHub repo binding: the repo the board's URL-less PR
  // artifacts and discovery observe (and auto-merge) against.
  githubRepo: "/api/v1/boards/{key}/github-repo",
  // Agent token management (the admin surface; ?board= names the
  // per-board ownership ACL).
  agentTokens: "/api/v1/agents/tokens",
  agentToken: "/api/v1/agents/{agent}/token",
  // The agent's configuration (M7 D0, LIA-441): set capabilities
  // (always) and roles (the closed vocabulary). Shared-token only.
  agent: "/api/v1/agents/{agent}",
  // The mode-B account surface (the operator's bootstrap routes).
  accounts: "/api/v1/accounts",
  account: "/api/v1/accounts/{name}",
  accountToken: "/api/v1/accounts/{name}/token",
} as const;

const esc = (s: string) => encodeURIComponent(s);

/** The renderable artifact kinds (M13, LIA-312): the deliverable is
    served on the render route — plan and markdown as server-rendered
    HTML (the internal/markdown subset, escape-first), diff as the diff
    text verbatim. The reference kinds (pr, gate) have no render. */
export const RENDERABLE_ARTIFACT_KINDS: ReadonlySet<string> = new Set([
  "plan",
  "markdown",
  "diff",
]);

/** renderArtifact — one artifact's deliverable as raw text (M13,
    LIA-312). A module-level fetch, deliberately NOT a Client method:
    the client's JSON request() cannot carry a text body, and the
    client's exhaustive method pin (the web test suite) covers the JSON
    surface — this is the presentation surface. The error envelope is
    decoded exactly like the client's (the canonical envelope on the
    wire), so a 404 (no render / out of range) throws a typed
    LiaiselyError, not a crash. */
export async function renderArtifact(
  token: string,
  board: string,
  taskkey: string,
  index: number,
  fetchImpl: Fetcher = defaultFetcher,
): Promise<{ contentType: string; text: string }> {
  const path =
    ROUTES.render
      .replace("{key}", esc(board))
      .replace("{taskkey}", esc(taskkey))
      .replace("{index}", String(index));
  const headers: Record<string, string> = {};
  if (token) headers["Authorization"] = "Bearer " + token;
  const r = await fetchImpl(path, { method: "GET", headers });
  if (!r.ok) {
    let code = "ERROR";
    let message = path + " -> HTTP " + r.status;
    let key = "";
    let retryable = false;
    try {
      const env = (await r.json()) as {
        error?: { code?: string; message?: string; key?: string; retryable?: boolean };
      };
      if (env.error) {
        code = env.error.code ?? code;
        message = env.error.message || message;
        key = env.error.key ?? "";
        retryable = env.error.retryable ?? false;
      }
    } catch {
      // a non-JSON error body: keep the HTTP-status message
    }
    throw new LiaiselyError(code, message, key, retryable, r.status);
  }
  return {
    contentType: r.headers.get("Content-Type") || "",
    text: await r.text(),
  };
}

export class Client extends Core {
  // ---- reads (the existing page's data calls) ----

  listBoards(): Promise<BoardPage> {
    return this.request<BoardPage>("GET", ROUTES.boards);
  }

  getBoard(key: string): Promise<Board> {
    return this.request<Board>("GET", ROUTES.board.replace("{key}", esc(key)));
  }

  /** List the board's tasks, one page. The cursor is opaque (a string;
      absent = first page) and is followed by the caller until the page
      stops carrying one — that loop is what makes the columns show every
      row (LIA-299). include_terminal=true keeps the terminal rows: the
      board page is the human surface and renders the Done/Cancelled
      columns and the timeline from them (LIA-1270 flipped the engine
      default to open-only; the web opts out here so its reads are
      byte-for-byte what they were). */
  listTasks(key: string, limit = 200, cursor?: string): Promise<TaskPage> {
    const q: Record<string, string> = {
      limit: String(limit),
      include_terminal: "true",
    };
    if (cursor) q.cursor = cursor;
    return this.request<TaskPage>(
      "GET",
      ROUTES.tasks.replace("{key}", esc(key)) + qs(q),
    );
  }

  /** Full-text search over the board's tasks (the LIA-249 route):
      whitespace-separated terms, BM25 rank. Same TaskPage shape as
      listTasks, so the cursor loop applies unchanged (LIA-300). */
  searchTasks(
    key: string,
    q: string,
    limit = 200,
    cursor?: string,
  ): Promise<TaskPage> {
    const query: Record<string, string> = { q, limit: String(limit) };
    if (cursor) query.cursor = cursor;
    return this.request<TaskPage>(
      "GET",
      ROUTES.search.replace("{key}", esc(key)) + qs(query),
    );
  }

  getTask(key: string, taskkey: string): Promise<Task> {
    return this.request<Task>(
      "GET",
      taskOf(ROUTES.task, key, taskkey),
    );
  }

  listComments(key: string, taskkey: string): Promise<CommentPage> {
    return this.request<CommentPage>(
      "GET",
      taskOf(ROUTES.comments, key, taskkey),
    );
  }

  /** The per-row "why" read (the review-rules rollout, R1): the row's
      current review decision beside the chronological chain of the
      events that explain it (creation, decision changes, claims,
      handovers, PR facts, gate refusals, the merge, the verdicts, the
      terminal move). The node graph's data source — a pure composition
      over the row's event log (no new state). */
  decisionTrace(key: string, taskkey: string): Promise<DecisionTrace> {
    return this.request<DecisionTrace>(
      "GET",
      taskOf(ROUTES.decisionTrace, key, taskkey),
    );
  }

  // events — the long-poll: since + timeout are the wait face; a
  // task (or tail) filter switches the read to the snapshot form. kind
  // / actor / task are the engine's equality filters (M12, LIA-245):
  // "" = any, an unknown value yields an empty page (a filter, not a
  // validation).
  events(params: {
    board?: string;
    since?: number;
    timeout?: number;
    task?: string;
    tail?: number;
    limit?: number;
    kind?: string;
    actor?: string;
  }): Promise<EventsPage> {
    return this.request<EventsPage>("GET", ROUTES.events + qs(queryOf(params)));
  }

  who(): Promise<WhoPage> {
    return this.request<WhoPage>("GET", ROUTES.who);
  }
  /** The caller's own identity (M13, LIA-387): agent + kind — the
      header chip's data (whose eyes the human is looking through). */
  me(): Promise<Me> {
    return this.request<Me>("GET", ROUTES.me);
  }

  stats(all?: boolean): Promise<Stats> {
    return this.request<Stats>(
      "GET",
      ROUTES.stats + (all ? "?all=1" : ""),
    );
  }

  /** The deterministic digest rollup (E3, LIA-262) for one board.
      `since` (RFC3339) opens the window; absent = the full history.
      Deterministic only: the LLM prose layer is server-side (the CLI
      verb), never on this face. */
  digest(key: string, since?: string): Promise<DigestRollup> {
    return this.request<DigestRollup>(
      "GET",
      ROUTES.digest.replace("{key}", esc(key)) + qs({ since: since || "" }),
    );
  }

  /** The deterministic time-series report rollup (LIA-247) for one
      board. Same window law as digest (absent since = full history). */
  report(key: string, since?: string): Promise<Report> {
    return this.request<Report>(
      "GET",
      ROUTES.report.replace("{key}", esc(key)) + qs({ since: since || "" }),
    );
  }

  prFacts(key: string): Promise<PRFactPage> {
    return this.request<PRFactPage>("GET", ROUTES.prFacts.replace("{key}", esc(key)));
  }

  /** The board's read-only token roster (M13, LIA-324): per-board
      liveness + the token inventory's metadata. No token value or hash is
      ever in the response. */
  roster(key: string): Promise<RosterPage> {
    return this.request<RosterPage>("GET", ROUTES.roster.replace("{key}", esc(key)));
  }

  /** The board's documents (the doc entity, LIA-677/678): paged like the list
      verbs. Any agent on the board reads every document (no ACL in v1). */
  documents(key: string, limit = 50, cursor?: string): Promise<DocumentPage> {
    const q: Record<string, string> = { limit: String(limit) };
    if (cursor) q.cursor = cursor;
    return this.request<DocumentPage>(
      "GET",
      ROUTES.documents.replace("{key}", esc(key)) + qs(q),
    );
  }

  /** One document + its revision log (the get route's envelope). */
  getDocument(key: string, dockey: string): Promise<DocumentView> {
    const path = ROUTES.document.replace("{key}", esc(key)).replace("{dockey}", esc(dockey));
    return this.request<DocumentView>("GET", path);
  }

  // createDocument — the POST on the documents route (LIA-800): a board
  // document (title + body, optional labels/refs). The server assigns
  // the key (DOC-<n>) and the first sha; the view is the document + its
  // revision log.
  createDocument(
    key: string,
    spec: { title: string; body: string; labels?: string[]; refs?: string[] },
  ): Promise<DocumentView> {
    return this.request<DocumentView>(
      "POST",
      ROUTES.documents.replace("{key}", esc(key)),
      spec,
    );
  }

  // updateDocument — the full title + body + labels rewrite (LIA-800):
  // the same body is the title-only revision. Owner-only; if_version is
  // the optimistic-concurrency law (VERSION_CONFLICT on drift).
  updateDocument(
    key: string,
    dockey: string,
    spec: { title: string; body: string; labels?: string[] },
    note: string,
    version: number,
  ): Promise<DocumentView> {
    const path = ROUTES.document.replace("{key}", esc(key)).replace("{dockey}", esc(dockey));
    return this.request<DocumentView>("PATCH", path, {
      ...spec,
      note,
      if_version: version,
    });
  }

  // deleteDocument — the document delete (LIA-800): the row goes (the
  // key is never reused), the body stays in the revision log. The note
  // is required (the final revision's reason). Owner-only.
  deleteDocument(key: string, dockey: string, note: string): Promise<DocumentRevision> {
    const path = ROUTES.documentDelete.replace("{key}", esc(key)).replace("{dockey}", esc(dockey));
    return this.request<DocumentRevision>("POST", path, { note });
  }

  /** Search the board's documents (the LIA-679 phase-2 route): the phrase
      law — every term required, BM25 rank, ties by id, empty q = empty
      page. Same DocumentPage shape as documents(), so the page's row
      renderer is shared between the plain list and the search hits. */
  searchDocuments(
    key: string,
    q: string,
    limit = 50,
    cursor?: string,
  ): Promise<DocumentPage> {
    const query: Record<string, string> = { q, limit: String(limit) };
    if (cursor) query.cursor = cursor;
    return this.request<DocumentPage>(
      "GET",
      ROUTES.documentsSearch.replace("{key}", esc(key)) + qs(query),
    );
  }

  /** The per-actor attention projection (M13, LIA-311): the rows whose
      pending decisions need the actor's click (review gate, mention,
      ops block, merge gate). `actor` is optional — the actor-independent
      reasons (ops block, merge gate) stand alone without it. Paged like the list verbs. */
  attention(key: string, actor?: string, limit = 200, cursor?: string): Promise<AttentionPage> {
    const q: Record<string, string> = { limit: String(limit) };
    if (actor) q.actor = actor;
    if (cursor) q.cursor = cursor;
    return this.request<AttentionPage>(
      "GET",
      ROUTES.attention.replace("{key}", esc(key)) + qs(q),
    );
  }

  ask(key: string, q: string): Promise<TaskPage> {
    return this.request<TaskPage>(
      "GET",
      ROUTES.ask.replace("{key}", esc(key)) + qs({ q }),
    );
  }

  // ---- writes (the M12 minimal surface) ----

  createTask(key: string, spec: TaskSpec): Promise<Task> {
    return this.request<Task>("POST", ROUTES.tasks.replace("{key}", esc(key)), spec);
  }

  addComment(key: string, taskkey: string, body: string, at?: string): Promise<Comment> {
    const b: { body: string; at?: string } = { body };
    if (at) b.at = at;
    return this.request<Comment>("POST", taskOf(ROUTES.comments, key, taskkey), b);
  }

  // move — the REST spelling of a move: PATCH with a status change. The
  // engine applies the full transition law (claim invariants, review
  // gate, evidence notes); a refusal comes back as the canonical error.
  moveTask(key: string, taskkey: string, status: string, note: string, version: number): Promise<Task> {
    const b: { status: string; note?: string; version: number } = { status, version };
    if (note) b.note = note;
    return this.request<Task>("PATCH", taskOf(ROUTES.task, key, taskkey), b);
  }

  claimTask(key: string, taskkey: string): Promise<Task> {
    return this.request<Task>("POST", taskOf(ROUTES.claim, key, taskkey));
  }

  // releaseTask — the assignee's voluntary release (LIA-798): a held
  // (active-role) row returns to the ready pool. The note is optional
  // (it rides the event as the release record). The engine is the gate:
  // an active-role row only, and its holder (or an operator) — a refusal
  // comes back as the canonical error, which the page renders verbatim.
  releaseTask(key: string, taskkey: string, note?: string): Promise<Task> {
    const b: { note?: string } = {};
    if (note) b.note = note;
    return this.request<Task>("POST", taskOf(ROUTES.release, key, taskkey), b);
  }

  // unblockTask — the blocked row's exit (LIA-799): the engine re-arms the
  // row at the status it was blocked from (the stored target — the caller
  // never names one). The note is optional (it rides the transition event
  // as the re-arm reason). The engine is the gate: a non-blocked row is a
  // FORBIDDEN_TRANSITION refusal, which the page renders verbatim.
  unblockTask(key: string, taskkey: string, note?: string): Promise<Task> {
    const b: { note?: string } = {};
    if (note) b.note = note;
    return this.request<Task>("POST", taskOf(ROUTES.unblock, key, taskkey), b);
  }

  // setReviewer — reviewer reassignment (M13, LIA-337): the same PATCH
  // surface as a move, with only the reviewer field. An empty string
  // clears. The engine is the gate: the self-review law (the reviewer
  // must differ from the assignee and from the patching actor) comes
  // back as the canonical refusal, which the page renders verbatim.
  setReviewer(key: string, taskkey: string, reviewer: string, version: number): Promise<Task> {
    return this.request<Task>("PATCH", taskOf(ROUTES.task, key, taskkey), {
      reviewer,
      version,
    });
  }

  // patchTask — the field edit (M13, LIA-375): the same PATCH surface as
  // move/setReviewer, with the task's mutable fields. Provided fields are
  // sent, absent ones omitted (the engine's "nil = unchanged" law): the
  // page sends only what the viewer changed, so an unchanged title never
  // trips the amend law on a claimed row. due: an RFC3339 instant, or the
  // empty string (clear the schedule) — presence, not value, is the
  // signal, so due is carried verbatim by the page's decision.
  // title/description ride the amend verb (LIA-345): the engine refuses
  // them (AMEND_FORBIDDEN) the moment a claim or an artifact lands, and
  // the page renders the refusal verbatim.
  patchTask(
    key: string,
    taskkey: string,
    p: {
      version: number;
      priority?: number;
      labels?: string[];
      paths?: string[];
      due?: string;
      note?: string;
      title?: string;
      description?: string;
      risk?: string;
      steps?: Step[];
    },
  ): Promise<Task> {
    const b: Record<string, unknown> = { version: p.version };
    for (const f of [
      "priority",
      "labels",
      "paths",
      "due",
      "note",
      "title",
      "description",
      "risk",
      "steps",
    ] as const) {
      if (p[f] !== undefined) b[f] = p[f];
    }
    return this.request<Task>("PATCH", taskOf(ROUTES.task, key, taskkey), b);
  }

  // approve — the reviewer's terminal action (LIA-328): the row moves to
  // the workflow's primary end status, the note is the evidence.
  // Reviewer-only on the wire: a non-reviewer gets the canonical
  // NOT_ASSIGNEE refusal, which the page renders verbatim.
  approveTask(key: string, taskkey: string, note: string, version?: number): Promise<Task> {
    const b: { note?: string; version?: number } = {};
    if (note) b.note = note;
    if (version !== undefined) b.version = version;
    return this.request<Task>("POST", taskOf(ROUTES.approve, key, taskkey), b);
  }

  // reject — the reviewer's refusal (LIA-328): the row goes back to the
  // assignee with a fresh claim TTL, the note is the reason (required).
  rejectTask(key: string, taskkey: string, note: string, version?: number): Promise<Task> {
    const b: { note?: string; version?: number } = {};
    if (note) b.note = note;
    if (version !== undefined) b.version = version;
    return this.request<Task>("POST", taskOf(ROUTES.reject, key, taskkey), b);
  }

  // ---- the admin surface (M13, LIA-373) ----
  // The portal's admin section: the deployment layer read, the workflow
  // editor, the agent token and account management. Every call rides an
  // EXISTING engine route — no bypass of the token laws. The engine's
  // refusal (a 403 on an agent-class token, a mode-B ACL refusal) comes
  // back as the canonical envelope, which the page renders verbatim and
  // hides the section for.

  // info — the effective deployment configuration (docs/configuration.md
  //  live). The caller class in the response tells the page who it is
  // talking to (shared | operator).
  info(): Promise<Info> {
    return this.request<Info>("GET", ROUTES.info);
  }

  // setWorkflow — the workflow editor: replace the board's workflow.
  // The wire body is the {workflow:...} wrapper the server's strict
  // decoder (workflowBody, DisallowUnknownFields) demands — the editor
  // keeps displaying and editing the bare workflow (LIA-852).
  // The engine applies the change-safety rules (statuses may be added;
  // in-use statuses must survive with the same role) and answers the
  // updated board; a WORKFLOW_INVALID refusal is rendered verbatim.
  setWorkflow(key: string, workflow: unknown): Promise<Board> {
    return this.request<Board>(
      "PUT",
      ROUTES.workflow.replace("{key}", esc(key)),
      { workflow },
    );
  }

  // setAutoMergeBounds — the board-level override of the diff-bound
  // gate's bounds (M13, LIA-577): 0 clears a bound back to the startup
  // env resolution. Operator class only — an agent-class session gets
  // the engine's refusal, rendered verbatim.
  setAutoMergeBounds(key: string, maxFiles: number, maxLines: number): Promise<Board> {
    return this.request<Board>(
      "PUT",
      ROUTES.automerge.replace("{key}", esc(key)),
      { max_files: maxFiles, max_lines: maxLines },
    );
  }

  // setGitHubRepo — the board's GitHub repo binding: the repo the board's
  // URL-less PR artifacts and discovery observe (and auto-merge) against.
  // "" clears the binding back to the deployment's configured repo. Operator class only — the engine is the referee (the
  // owner/repo shape, the caller class): a refusal renders verbatim. The
  // write is live: the next poller sweep observes against the new repo,
  // no restart.
  setGitHubRepo(key: string, repo: string): Promise<Board> {
    return this.request<Board>(
      "PUT",
      ROUTES.githubRepo.replace("{key}", esc(key)),
      { repo },
    );
  }

  // setAgentConfig — the roster editor (LIA-691): set an agent's
  // capability set (always sent — the D0 law: a missing field clears the
  // set) and role set (the closed vocabulary: developer / reviewer). The
  // engine is the referee: the role-vocabulary check, the name-shape law,
  // and the shared-token gate all apply server-side; a refusal renders
  // verbatim. The response carries the just-set configuration.
  setAgentConfig(
    agent: string,
    capabilities: string[],
    roles: string[],
  ): Promise<AgentConfig> {
    return this.request<AgentConfig>(
      "PATCH",
      ROUTES.agent.replace("{agent}", esc(agent)),
      { capabilities, roles },
    );
  }

  // listAgentTokens — the token inventory's metadata (kind, has_token,
  // issued_at; never a token value). ?board= names the target board for
  // the per-board ownership ACL (M12 #3, LIA-153); absent, the mode A
  // rule applies (shared token only).
  listAgentTokens(board?: string): Promise<TokenPage> {
    return this.request<TokenPage>(
      "GET",
      ROUTES.agentTokens + qs(board ? { board } : {}),
    );
  }

  // addAgentToken — mint the agent's personal token (returned ONCE).
  // kind: "agent" (the worker default) or "operator" (the human
  // authority, LIA-282).
  addAgentToken(
    agent: string,
    kind: string,
    board?: string,
  ): Promise<TokenResult> {
    return this.request<TokenResult>(
      "POST",
      ROUTES.agentToken.replace("{agent}", esc(agent)) +
        qs({ kind, board: board ?? "" }),
    );
  }

  // revokeAgentToken — 204, no body (the token's hash is dropped).
  revokeAgentToken(agent: string, board?: string): Promise<void> {
    return this.request<void>(
      "DELETE",
      ROUTES.agentToken.replace("{agent}", esc(agent)) +
        qs(board ? { board } : {}),
    );
  }

  // listAccounts — the mode-B account state (token state + owned
  // boards; never a token value). Shared-token only.
  listAccounts(): Promise<AccountPage> {
    return this.request<AccountPage>("GET", ROUTES.accounts);
  }

  // createAccount — mint an owner account (the token returned ONCE).
  createAccount(name: string): Promise<AccountResult> {
    return this.request<AccountResult>("POST", ROUTES.accounts, { name });
  }

  // revokeAccountToken — 204, no body. The account row survives.
  revokeAccountToken(name: string): Promise<void> {
    return this.request<void>(
      "DELETE",
      ROUTES.accountToken.replace("{name}", esc(name)),
    );
  }

  // deleteAccount — 204, no body. Refused (409 CONFLICT) while the
  // account owns boards.
  deleteAccount(name: string): Promise<void> {
    return this.request<void>("DELETE", ROUTES.account.replace("{name}", esc(name)));
  }

  // deleteBoard — 204, no body. The engine's D5 gate (the board delete
  // surface): without force, a board with live non-terminal work is
  // refused CONFLICT; with force the delete proceeds (the audit log
  // keeps the record).
  deleteBoard(key: string, force: boolean): Promise<void> {
    return this.request<void>(
      "DELETE",
      ROUTES.board.replace("{key}", esc(key)) + qs(force ? { force: "true" } : {}),
    );
  }

  // deleteTask — 204, no body. The engine's D5 gate (the task delete
  // surface): only terminal or never-started tasks are deleted —
  // anything with history is refused CONFLICT, verbatim.
  deleteTask(key: string, taskkey: string): Promise<void> {
    return this.request<void>("DELETE", taskOf(ROUTES.task, key, taskkey));
  }

  // createSession — one-time token entry (LIA-401): the client's bearer
  // (the token) is exchanged ONCE for a session. The response carries
  // the full session id exactly here; from then on the request rides
  // the id as its bearer, and only its hash is stored server-side.
  createSession(): Promise<Session> {
    return this.request<Session>("POST", ROUTES.sessions);
  }

  // revokeSession — 204, no body. The session row is gone; the next
  // request bearing the id is a 401.
  revokeSession(id: string): Promise<void> {
    return this.request<void>("DELETE", ROUTES.session.replace("{id}", esc(id)));
  }
}

function taskOf(route: string, key: string, taskkey: string): string {
  return route.replace("{key}", esc(key)).replace("{taskkey}", esc(taskkey));
}

function qs(o: Record<string, string>): string {
  const parts: string[] = [];
  for (const [k, v] of Object.entries(o)) {
    if (v === undefined || v === "") continue;
    parts.push(esc(k) + "=" + esc(v));
  }
  return parts.length ? "?" + parts.join("&") : "";
}

function queryOf(p: {
  board?: string;
  since?: number;
  timeout?: number;
  task?: string;
  tail?: number;
  limit?: number;
  kind?: string;
  actor?: string;
}): Record<string, string> {
  const o: Record<string, string> = {};
  if (p.board) o.board = p.board;
  if (p.since !== undefined) o.since = String(p.since);
  if (p.timeout !== undefined) o.timeout = String(p.timeout);
  if (p.task) o.task = p.task;
  if (p.tail !== undefined) o.tail = String(p.tail);
  // kind / actor: the engine's equality filters (M12, LIA-245) — only
  // a non-empty value rides (the face reads its absence as "any"). The
  // order (actor, kind, before limit) is pinned by the route test in
  // api.test.ts.
  if (p.actor) o.actor = p.actor;
  if (p.kind) o.kind = p.kind;
  if (p.limit !== undefined) o.limit = String(p.limit);
  return o;
}
