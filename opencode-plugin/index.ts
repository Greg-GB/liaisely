/**
 * liaisely — per-turn board context for OpenCode.
 *
 * The per-turn-context pattern: a native V2 plugin
 * registered in opencode.json under `plugins`, loaded from this directory.
 * Every turn it fetches the board state over REST (one snapshot, bounded
 * timeout) and pushes a compact block into the model's system context:
 *
 *   - **surface truth** — what THIS connection is: the board (or the
 *     global feed), the identity it acts as (the token's owner for a
 *     per-agent token; the X-Agent name for a shared token), and that the
 *     REST face is reachable. No instruction the connection cannot honor
 *     (no "use the CLI" for an agent whose surface is this connection).
 *   - **wake topology + filter accounting** (LIA-978, when a watcher is
 *     configured): the elected poller's identity — the fan-out law elects
 *     ONE poller per state dir, so a non-elected session's backstop names
 *     who receives push wakes — and the wake-filter count ("N non-mention
 *     wakes suppressed since last turn": suppressed wakes ride the pull
 *     surface, never lost).
 *   - **your tasks** — split into actionable (the agent can move it:
 *     claimable, held, in review as reviewer) and parked (blocked on a
 *     human decision, or cancelled — a standing state, not a to-do, with
 *     its park reason).
 *   - **new since last turn** — a STORY, not a wire trace: events after a
 *     per-session cursor the plugin persists in its state dir, grouped by
 *     row (one line per touched row naming the transitions that matter —
 *     the agent's own rows first, then other rows with a terminal
 *     transition, then the rest) plus a board-wide tail. The cursor
 *     advances per turn over the RAW stream (grouping happens after the
 *     cursor math, so nothing is lost or double-counted); the raw
 *     per-event form stays available (opts.rawEvents), not the default.
 *
 * Complements the dispatcher: plugin = context every turn (proactive),
 * dispatcher = wake when idle (reactive). A layer-1 notification comment
 * from the dispatcher shows up in the next turn's "new since last turn".
 *
 * The mutating verbs (docs/llm-surfaces.md): task_move /
 * task_patch, registered as tools on the host's tool surface, under the
 * one-retry VERSION_CONFLICT policy — a stale version costs exactly one
 * re-read (the result carries retried: true), a second conflict surfaces
 * verbatim, every other refusal untouched. No engine change.
 *
 * Outage discipline (the whole point): the board must NEVER block a turn.
 * Every network call has a bounded timeout; on any failure the hook
 * injects nothing and the cursor does not advance (nothing is lost — the
 * events are durable and replay on the next turn). The hook swallows all
 * errors: the host session never sees a board failure.
 *
 * Credentials: options win, env (LIAISELY_URL / LIAISELY_TOKEN /
 * LIAISELY_AGENT / LIAISELY_BOARD) is the fallback. The token may be the
 * shared token (X-Agent honored) or a PER-AGENT token (the identity is
 * identity is locked to the token's owner — the plugin's own requests
 * then authenticate as exactly that agent, which also keeps its liveness
 * fresh as a side effect).
 *
 * opencode.json:
 *   { "plugins": [{ "package": "file:///<path-to-repo>/opencode-plugin",
 *                   "options": {
 *                     "url": "http://127.0.0.1:8790",
 *                     "token": "lia_...",
 *                     "agent": "opencode",
 *                     "board": "m6" } }] }
 *
 * Options:
 *   url         board REST base (default env LIAISELY_URL). Absent → inert.
 *   token       bearer token, shared or per-agent (default env LIAISELY_TOKEN).
 *               Absent → inert.
 *   agent       caller identity (default env LIAISELY_AGENT). With a shared
 *               token it is sent as X-Agent; with a per-agent token the
 *               server ignores it (identity locked).
 *   board       board key (default env LIAISELY_BOARD). Scoped: the task
 *               list and the event feed. Absent: the task section is
 *               skipped, the feed uses the global log.
 *   watch       opt-in the resident watcher (default env LIAISELY_WATCH).
 *               Default OFF: set true (or LIAISELY_WATCH=1) to hold the
 *               long-poll and start sessions on wakes. Absent/false runs
 *               context-only (the verbs work; nothing is pushed).
 *   wakeFilter  opt-in the mention-only wake filter (default env
 *               LIAISELY_WAKE_FILTER). Set "mention" to inject only wakes
 *               whose reason is a mention on a real comment; every other
 *               wake is suppressed — counted in the context hook, never
 *               lost. Absent/unknown: no filter (FAILS OPEN — the inverse
 *               of watch's fail-closed: an ambiguous value must never
 *               silently swallow wakes).
 *   receiptsRow the receipts row key (DOC-3 §5 — the wake-chain receipt
 *               contract, LIA-990; default env LIAISELY_RECEIPTS_ROW).
 *               When set (and board is set), the watcher emits a receipt
 *               at every decision point: start receipts post immediately,
 *               decision receipts ride the daily digest on the named row,
 *               a failed verdict lands on the target row's thread. Absent:
 *               the receipt machinery is inert (the debug log is the
 *               unchanged surface).
 *   stateDir    cursor persistence dir (default
 *               ~/.local/share/liaisely-plugin/<sha1(url)>).
 *   tasksLimit  max "your tasks" rows (default 10)
 *   eventsLimit max "new since last turn" rows (default 20; the feed's
 *               newest events win when a backlog larger than that)
 *   timeoutMs   per-fetch timeout (default 4000) — a hung board must
 *               never hang a turn.
 *   debug       one JSON line per hook run, appended to
 *               <stateDir>/plugin-debug.log (gate evidence; default off).
 *   rawEvents   render "new since last turn" as the raw per-event wire
 *               trace instead of the grouped story (default off: the
 *               story is the default, the raw form stays available).
 */
import { appendFileSync, mkdirSync, readFileSync, writeFileSync } from "node:fs";
import { join } from "node:path";
import { createHash } from "node:crypto";
import os from "node:os";
import { Schema } from "effect";
import { Plugin } from "@opencode/plugin";
import { taskMove, taskPatch, verbErrorText, type VerbClient } from "./verbs.ts";
import {
  createWatcher,
  renderWake,
  stateDirFor,
  readPollerOwner,
  type Watcher,
  type WakeFilterMode,
  type PollerOwner,
} from "./watcher.ts";

type Options = {
  url?: string;
  token?: string;
  agent?: string;
  board?: string;
  stateDir?: string;
  tasksLimit?: number;
  eventsLimit?: number;
  timeoutMs?: number;
  debug?: boolean;
  rawEvents?: boolean;
  // The resident watcher (the engagement model's push half, §8): hold the
  // long-poll for the life of the process and start a session on a wake.
  // OPT-IN, off by default: set true (or LIAISELY_WATCH=1) to run it; absent
  // or false runs context-only (the verbs work; nothing is pushed).
  watch?: boolean;
  // The wake filter (LIA-978 — opt-in): "mention" injects only wakes whose
  // reason is a mention on a real comment; every other wake is suppressed
  // (counted in the context hook, never lost). Default env
  // LIAISELY_WAKE_FILTER. Absent/unknown: no filter — fails OPEN (the
  // inverse of watch's fail-closed).
  wakeFilter?: WakeFilterMode;
  // The receipts row key (DOC-3 §5 — the wake-chain receipt contract,
  // LIA-990; default env LIAISELY_RECEIPTS_ROW): when set (and `board` is
  // set), the watcher emits a receipt at every decision point — start
  // receipts post immediately, decision receipts ride the daily digest on
  // the named row, a failed verdict lands on the target row's thread.
  // Absent: the receipt machinery is inert (the debug log is unchanged).
  receiptsRow?: string;
};

/**
 * The opt-in watch decision (LIA-861): the option wins when set (true runs the
 * watcher, false never does); else the LIAISELY_WATCH env value (1/true/on/yes,
 * case-insensitive) decides. Absent or ambiguous is off — the watcher injects
 * into live sessions, so it only runs when explicitly asked for.
 */
export function resolveWatchOpt(watch: boolean | undefined, envValue: string | undefined): boolean {
  if (watch !== undefined) return watch === true;
  const e = (envValue ?? "").trim().toLowerCase();
  return e === "1" || e === "true" || e === "on" || e === "yes";
}

/**
 * The opt-in wake-filter decision (LIA-978, owner decision 3): the option
 * wins when set; else the LIAISELY_WAKE_FILTER env value. ONLY "mention"
 * (trimmed, case-insensitive) enables the filter; absent, empty, or any
 * other value means NO filter — fail-open, deliberately the INVERSE of
 * watch's fail-closed: an ambiguous value must never silently swallow
 * wakes. (A set-but-invalid option wins over the env — the precedence law
 * — and resolves to no filter.)
 */
export function resolveWakeFilter(opt: unknown, envValue: string | undefined): WakeFilterMode | undefined {
  const raw = opt !== undefined ? opt : envValue;
  if (raw === undefined) return undefined;
  const s = typeof raw === "string" ? raw.trim().toLowerCase() : "";
  // The parse mirrors the pi adapter's settled semantics (LIA-978):
  // mention/mentions → on; everything else (off/none/0/false/unrecognized)
  // → no filter. The explicit off values need no branch: they resolve to
  // undefined (no filter) like every unrecognized value.
  return s === "mention" || s === "mentions" ? "mention" : undefined;
}

// Wire shapes (openapi.json, the board REST face).
type Task = {
  id: number;
  key: string;
  board: string;
  title: string;
  status: string;
  assignee: string;
  reviewer: string;
  version: number;
  // Wire fields the context pack now renders (the REST Task object,
  // one-for-one — no invented fields): labels is always an array (empty
  // when none); blocked_status / blocked_reason are present only while
  // the row is blocked.
  labels?: string[];
  blocked_status?: string;
  blocked_reason?: string;
};
type Event = {
  seq: number;
  at: string;
  board: string;
  task: string | null;
  kind: string;
  actor: string;
  data: Record<string, unknown>;
};

// --- pure rendering (unit-tested) ------------------------------------------------

const LINE_LIMIT = 120;

// The workflow's terminal statuses (the board's "end" roles): a move INTO
// one of these is a terminal transition. The default is the standard
// workflow's end roles; the hook passes the board's actual end-role set so
// a custom workflow's terminals are honored.
const DEFAULT_TERMINAL = ["done", "cancelled"];

function clip(s: string, limit: number): string {
  if (s.length <= limit) return s;
  return s.slice(0, limit - 1) + "…";
}

// One "your tasks" row. The raw status key is deliberate: the agent knows
// its own workflow, and the marker says exactly what the plugin knows.
// Labels ride the row (the standing [ops]/[review] labels are a glance),
// and a blocked row carries what it waits on — the block reason comes
// BEFORE the title: the title is clip-worthy, the reason is not.
export function taskLine(t: Task, agent: string): string {
  const roles: string[] = [];
  if (t.assignee === agent) roles.push("yours");
  if (t.reviewer === agent) roles.push("you review");
  const labels = Array.isArray(t.labels) ? t.labels : [];
  const labelPart = labels.length ? ` [${labels.join("; ")}]` : "";
  const waitPart = t.status === "blocked" && t.blocked_reason ? ` (waiting: ${t.blocked_reason})` : "";
  return clip(`- ${t.key} [${t.status}] (${roles.join("; ")})${labelPart}${waitPart} — ${t.title}`, LINE_LIMIT);
}

// A row is PARKED (a standing state, not a to-do) when the agent cannot
// act on it: blocked (on a human decision or a dependency) or cancelled.
// The parked group carries the park reason; the actionable group is what
// the agent can move.
function isParked(t: Task): boolean {
  return t.status === "cancelled" || t.status === "blocked";
}

// One raw event row, chronological (the wire trace). Available, not the
// default — the default is the grouped story (groupLine). Kind-specific
// extras stay terse (from→to, the mentioned agent, a title).
export function eventLine(e: Event): string {
  const t = (e.at ?? "").slice(11, 19) + "Z";
  let line = `#${e.seq} ${t} ${e.kind} ${e.task ?? e.board} (${e.actor})`;
  const d = e.data ?? {};
  if (typeof d.from === "string" && typeof d.to === "string") line += ` ${d.from}→${d.to}`;
  else if (typeof d.at === "string") line += ` @${d.at}`;
  else if (typeof d.title === "string") line += ` "${d.title}"`;
  return clip(line, LINE_LIMIT);
}

// The short phrase an event contributes to its row's story line, or null
// when it is churn that folds into the group (patched, commented,
// mentioned, ...). The law: a terminal transition (a move into an end
// role, a PR/issue reaching a terminal state) and a gate-refusal are
// NEVER churn — they always yield a phrase, so the story line (or the
// tail) names them and the lossy projection never drops them.
function eventPhrase(e: Event, terminal: Set<string>): string | null {
  const d = e.data ?? {};
  switch (e.kind) {
    case "task-created":
      return "created";
    case "claimed":
      return "claimed";
    case "claim-expired":
      return "claim lapsed";
    case "claim-exempted":
      return "claim exempted";
    case "claim-exemption-ended":
      return "exemption ended";
    case "task-moved": {
      const to = typeof d.to === "string" ? d.to : "";
      if (!to) return null;
      if (terminal.has(to)) return to; // done / cancelled — the terminal transition
      if (to === "blocked") return "blocked";
      if (to === "review") return "to review";
      const from = typeof d.from === "string" ? d.from : "?";
      return `moved ${from}→${to}`;
    }
    case "pr-fact": {
      const to = typeof d.to === "string" ? d.to : "";
      if (to === "merged") return "pr merged"; // terminal
      if (to === "closed") return "pr closed"; // terminal
      if (to === "open" && (d.from === null || d.from === "" || d.from === undefined)) return "pr observed";
      return null; // open→open churn (the face flipped)
    }
    case "issue-fact": {
      const to = typeof d.to === "string" ? d.to : "";
      if (to === "closed") return "issue closed";
      return null;
    }
    case "gate-refusal":
      return "gate refusal"; // never churn
    case "review-decision":
      return "verdict";
    case "auto-merge":
      return "auto-merged";
    case "auto-merge-failed":
      return "auto-merge failed";
    case "build-broken":
      return "build check RED"; // the merge result does not build (LIA-1213)
    case "build-clean":
      return "build check green";
    case "task-handover": {
      const from = typeof d.from === "string" ? d.from : "?";
      const to = typeof d.to === "string" ? d.to : "?";
      return `handed over ${from}→${to}`;
    }
    case "approved":
      return typeof d.to === "string" ? `approved→${d.to}` : "approved";
    case "rejected":
      return typeof d.to === "string" ? `rejected→${d.to}` : "rejected";
    case "task-recurred":
      return "recurring";
    default:
      return null; // churn: task-patched, task-amended, commented, mentioned,
      // mention-unresolved, mutation-rejected, gate-run, doc-*, board-*, ...
  }
}

// A terminal transition: a move into an end role, or a PR/issue reaching a
// terminal state. These are the events the lossy projection must never
// drop (the law).
function isTerminalEvent(e: Event, terminal: Set<string>): boolean {
  const d = e.data ?? {};
  if (e.kind === "task-moved" && typeof d.to === "string" && terminal.has(d.to)) return true;
  if (e.kind === "pr-fact" && (d.to === "merged" || d.to === "closed")) return true;
  if (e.kind === "issue-fact" && d.to === "closed") return true;
  return false;
}

// One story line per touched row: the key, then the transitions that
// matter in first-occurrence order, with repeats collapsed (×N). A row
// whose events are all churn names the count, not a transition.
function groupLine(key: string, evts: Event[], terminal: Set<string>): string {
  const order: string[] = [];
  const counts = new Map<string, number>();
  for (const e of evts) {
    const p = eventPhrase(e, terminal);
    if (p) {
      if (!counts.has(p)) order.push(p);
      counts.set(p, (counts.get(p) ?? 0) + 1);
    }
  }
  let summary: string;
  if (order.length) {
    summary = order.map((p) => (counts.get(p)! > 1 ? `${p} ×${counts.get(p)}` : p)).join(", ");
  } else {
    summary = `${evts.length} event${evts.length > 1 ? "s" : ""}`;
  }
  return clip(`${key}: ${summary}`, LINE_LIMIT);
}

// The board-wide tail: one line rolling up the window (created / moved /
// done / cancelled / merged / pr-closed / issue-closed / gate-refusals —
// the non-zero ones). The terminal counts and the gate-refusals always
// surface here, so even a terminal event with no row of its own is named
// (the lossy-projection law).
function tailLine(events: Event[]): string | null {
  let created = 0,
    moved = 0,
    done = 0,
    cancelled = 0,
    merged = 0,
    prClosed = 0,
    issueClosed = 0,
    gateRefusals = 0;
  for (const e of events) {
    const d = e.data ?? {};
    if (e.kind === "task-created") created++;
    else if (e.kind === "task-moved") {
      moved++;
      if (d.to === "done") done++;
      else if (d.to === "cancelled") cancelled++;
    } else if (e.kind === "pr-fact" && d.to === "merged") merged++;
    else if (e.kind === "pr-fact" && d.to === "closed") prClosed++;
    else if (e.kind === "issue-fact" && d.to === "closed") issueClosed++;
    else if (e.kind === "gate-refusal") gateRefusals++;
  }
  const parts: string[] = [];
  if (created) parts.push(`${created} created`);
  if (moved) parts.push(`${moved} moved`);
  if (done) parts.push(`${done} done`);
  if (cancelled) parts.push(`${cancelled} cancelled`);
  if (merged) parts.push(`${merged} merged`);
  if (prClosed) parts.push(`${prClosed} pr-closed`);
  if (issueClosed) parts.push(`${issueClosed} issue-closed`);
  if (gateRefusals) parts.push(`${gateRefusals} gate-refusals`);
  if (!parts.length) return null;
  return `board-wide: ${parts.join(", ")}`;
}

// The surface-truth header: what THIS connection is — the board (or the
// global feed), the identity it acts as, and that the REST face is
// reachable this turn. The identity is the token's owner for a per-agent
// token and the X-Agent name for a shared token; in a configured
// deployment both are the agent name, so the line states it once. No
// instruction the connection cannot honor (no "use the CLI" for an
// agent whose surface is this REST/MCP connection).
function surfaceLine(board: string | undefined, agent: string): string {
  const identity = agent ? `acting as ${agent}` : "acting as the bearer token";
  const scope = board ? `board ${board}` : "boards (global feed)";
  return `[liaisely] ${scope} — per-turn context, ${identity} over REST (reachable this turn)`;
}

// The cursor law: the cursor advances per turn over the RAW event stream
// (the durable log's head, `lastSeq`, and the max seq seen). Grouping
// happens AFTER this math (in renderBlock), so a grouping change can
// never lose or double-count an event.
export function nextCursor(cursor: number, lastSeq: number | null, events: Event[]): number {
  let last = cursor;
  if (typeof lastSeq === "number" && lastSeq > last) last = lastSeq;
  for (const e of events) if (typeof e.seq === "number" && e.seq > last) last = e.seq;
  return last;
}

// The injected block, or null when there is nothing to show. Sections,
// each a lossy-but-safe projection of the existing reads (the task list,
// the event feed) — no new state, no new events, no new endpoint:
//   - the surface-truth header (the connection's identity and shape)
//   - the wake topology + filter accounting (LIA-978): the elected
//     poller's identity (the fan-out law elects ONE poller per state dir)
//     and the suppressed-wake count ("N non-mention wakes since last
//     turn" — suppressed wakes ride the pull surface, never lost)
//   - "your tasks" split into actionable (the agent can move it) and
//     parked (blocked/cancelled — a standing state, not a to-do)
//   - "new since last turn" as a STORY: one line per touched row (the
//     transitions that matter, the agent's own rows first, then other
//     rows with a terminal transition, then the rest) plus a board-wide
//     tail — with the raw per-event form available (opts.rawEvents), not
//     the default.
// "New" keeps the NEWEST events (a backlog past eventsLimit shows its
// tail — the recent work matters most to the next turn); the cursor math
// runs on that raw window, before the grouping.
export function renderBlock(
  board: string | undefined,
  agent: string,
  tasks: Task[],
  events: Event[],
  tasksLimit: number,
  eventsLimit: number,
  opts?: {
    rawEvents?: boolean;
    terminalStatuses?: string[];
    note?: string;
    /** wakes the filter suppressed since the last turn (LIA-978, owner decision 2). */
    suppressedWakes?: number;
    /** the elected poller's identity line (LIA-978, owner decision 5). */
    pollerLine?: string | null;
  },
): string | null {
  const terminal = new Set(opts?.terminalStatuses?.length ? opts.terminalStatuses : DEFAULT_TERMINAL);
  const fresh = events.slice(-eventsLimit);
  const mine = tasks.filter((t) => t.assignee === agent || t.reviewer === agent);
  const actionable = mine.filter((t) => !isParked(t)).slice(0, tasksLimit);
  const parked = mine.filter((t) => isParked(t)).slice(0, tasksLimit);
  if (
    !actionable.length &&
    !parked.length &&
    !fresh.length &&
    !opts?.note &&
    !opts?.suppressedWakes &&
    !opts?.pollerLine
  )
    return null;

  const lines = [surfaceLine(board, agent)];
  if (opts?.note) lines.push(opts.note);
  if (opts?.pollerLine) lines.push(opts.pollerLine);
  if (opts?.suppressedWakes) {
    const n = opts.suppressedWakes;
    lines.push(
      `wake filter (mention-only): ${n} non-mention wake${n > 1 ? "s" : ""} suppressed since last turn — not lost: the rows ride the pull surface (the event story below)`,
    );
  }
  if (board && (actionable.length || parked.length)) {
    if (actionable.length) {
      lines.push("actionable:");
      lines.push(...actionable.map((t) => taskLine(t, agent)));
    }
    if (parked.length) {
      lines.push("parked:");
      lines.push(...parked.map((t) => taskLine(t, agent)));
    }
  }
  if (fresh.length) {
    if (opts?.rawEvents) {
      lines.push(`new since last turn (${fresh.length}):`);
      lines.push(...fresh.map(eventLine));
    } else {
      const byTask = new Map<string, Event[]>();
      for (const e of fresh) {
        if (e.task) {
          if (!byTask.has(e.task)) byTask.set(e.task, []);
          byTask.get(e.task)!.push(e);
        }
      }
      const ownKeys = new Set(mine.map((t) => t.key));
      const groups = [...byTask.entries()].map(([key, evts]) => ({
        key,
        evts,
        own: ownKeys.has(key),
        terminal: evts.some((e) => isTerminalEvent(e, terminal)),
        lastSeq: evts[evts.length - 1].seq,
      }));
      const rank = (g: { own: boolean; terminal: boolean }) => (g.own ? 0 : g.terminal ? 1 : 2);
      groups.sort(
        (a, b) => rank(a) - rank(b) || b.lastSeq - a.lastSeq || (a.key < b.key ? -1 : a.key > b.key ? 1 : 0),
      );
      lines.push(`new since last turn (${fresh.length}):`);
      for (const g of groups) lines.push(groupLine(g.key, g.evts, terminal));
      const tail = tailLine(fresh);
      if (tail) lines.push(tail);
    }
  }
  return lines.join("\n");
}

// The poller-identity line (LIA-978, owner decision 5): the fan-out law
// elects ONE poller per state dir, and the sessions that do NOT hold it
// need to know who does — the operator watching a follower session sees
// which session receives push wakes. Shapes: this session holds the lock;
// another session (or process) does — pid + instance + beat age from the
// lock's owner.json (the leader's heartbeat-written identity); or none
// elected (said only when a watcher is on — with watch off and no lock
// anywhere there is nothing to say). Structural on the watcher: the hook
// passes the live watcher or null (watch off / wiring failed).
export function pollerLineFor(
  watcher: Pick<Watcher, "isLeader"> | null,
  owner: PollerOwner | null,
  watchOn: boolean,
  nowMs: number,
): string | null {
  if (watcher?.isLeader()) return `[liaisely] push wakes: this session holds the poller lock (pid ${process.pid})`;
  if (owner) {
    const age =
      typeof owner.at === "number" ? ` — beat ${Math.max(0, Math.round((nowMs - owner.at) / 1000))}s ago` : "";
    const idle = watchOn
      ? " — this session idles by design (the fan-out law elects one poller per state dir)"
      : "";
    return `[liaisely] push wakes: elected poller pid ${owner.pid ?? "?"}, instance ${owner.instance ?? "?"}${age}${idle}`;
  }
  if (watchOn) return "[liaisely] push wakes: no poller elected (lock free — the watcher is acquiring, or failed)";
  return null;
}

// --- per-session cursor persistence ------------------------------------------------

type CursorFile = { sessions: Record<string, number> };

export function stateFileFor(stateDir: string | undefined, url: string): string {
  const dir =
    stateDir ??
    join(os.homedir(), ".local", "share", "liaisely-plugin", createHash("sha1").update(url).digest("hex"));
  return join(dir, "sessions.json");
}

export function loadCursors(path: string): Map<string, number> {
  const m = new Map<string, number>();
  try {
    const f: CursorFile = JSON.parse(readFileSync(path, "utf8"));
    for (const [k, v] of Object.entries(f.sessions ?? {})) if (typeof v === "number") m.set(k, v);
  } catch {
    /* first run (or a torn write) → start from 0: the full replay, capped */
  }
  return m;
}

// Best-effort: a failed write costs one turn's replay at worst (durable log).
export function saveCursors(path: string, m: Map<string, number>): void {
  try {
    mkdirSync(join(path, ".."), { recursive: true });
    writeFileSync(path, JSON.stringify({ sessions: Object.fromEntries(m) }, null, 0));
  } catch {
    /* the cursor simply restarts from the last persisted value */
  }
}

// --- REST fetch (bounded: a hung board must never hang a turn) ----------------------

async function getJSON(base: string, path: string, token: string, agent: string, timeoutMs: number): Promise<any | null> {
  const headers: Record<string, string> = { Authorization: "Bearer " + token };
  if (agent) headers["X-Agent"] = agent;
  const res = await fetch(base + path, { headers, signal: AbortSignal.timeout(timeoutMs) });
  if (!res.ok) throw new Error(`${res.status} ${res.statusText} for ${path}`);
  const text = await res.text();
  return text ? JSON.parse(text) : null;
}

// The last user message (chronological, provider-shaped): it is the
// per-turn key, so model calls within ONE turn
// (which re-dispatch the same message) fetch once, not per model call.
function lastUserText(messages: unknown[]): string {
  const texts = (messages as any[])
    .filter((m) => (m?.role ?? m?.type) === "user")
    .map((m) => {
      if (typeof m?.text === "string") return m.text;
      const parts = Array.isArray(m?.parts) ? m.parts : Array.isArray(m?.content) ? m.content : [];
      return (Array.isArray(parts) ? parts : [])
        .filter((p: any) => p?.type === "text")
        .map((p: any) => p.text ?? "")
        .join(" ");
    })
    .filter(Boolean);
  return texts.pop() ?? "";
}

export default Plugin.define({
  id: "liaisely-board-context",
  async setup(ctx) {
    const opts = (ctx.options ?? {}) as Options;
    const url = (opts.url ?? process.env.LIAISELY_URL ?? "").trim().replace(/\/+$/, "");
    const token = (opts.token ?? process.env.LIAISELY_TOKEN ?? "").trim();
    const agent = (opts.agent ?? process.env.LIAISELY_AGENT ?? "").trim();
    const board = (opts.board ?? process.env.LIAISELY_BOARD ?? "").trim();
    // watch: opt-in, off by default (resolveWatchOpt). The watcher injects
    // into live sessions, so absent or ambiguous never runs it.
    const watchOn = resolveWatchOpt(opts.watch, process.env.LIAISELY_WATCH);
    // wakeFilter: opt-in, FAILS OPEN (resolveWakeFilter). Absent or any
    // other value: every wake is delivered (the status quo) — an ambiguous
    // filter value must never silently swallow wakes.
    const wakeFilter = resolveWakeFilter(opts.wakeFilter, process.env.LIAISELY_WAKE_FILTER);
    // receiptsRow (DOC-3 §5 — opt-in the receipt carrier): the receipts
    // row key, from the option or the env; empty/absent = the machinery is
    // inert. The row must live on a board — without `board` the watcher
    // logs the inertness (watcher.ts).
    const receiptsRow = ((opts.receiptsRow ?? process.env.LIAISELY_RECEIPTS_ROW) ?? "").trim() || undefined;
    const timeoutMs = Math.max(100, opts.timeoutMs ?? 4_000);
    const tasksLimit = Math.max(1, opts.tasksLimit ?? 10);
    const eventsLimit = Math.max(1, opts.eventsLimit ?? 20);
    // rawEvents: render "new since last turn" as the raw per-event wire
    // trace instead of the grouped story (the default). The story is the
    // default; the raw form stays available.
    const rawEvents = opts.rawEvents === true;
    // Unconfigured → inert (the plugin must not slow a session down when
    // the board is not part of this deployment).
    if (!url || !token) return;

    const statePath = stateFileFor(opts.stateDir, url);
    const cursors = loadCursors(statePath);
    const lastTurn = new Map<string, string>();
    const cleanups: Array<() => void | Promise<void>> = [];
    // The watcher reference (null when watch is off or the wiring failed):
    // the context hook reads it for the wake-filter accounting (LIA-978,
    // owner decision 2) and the poller identity (decision 5). Declared here
    // (the hook is registered before the watcher block, but the hook's
    // callbacks run after setup completes).
    let watcher: Watcher | null = null;
    // The watcher's state dir (the fan-out law's home): the lock's
    // owner.json — the elected poller's identity — lives there.
    const watcherDir = stateDirFor(opts.stateDir, url);
    const dbg = (o: Record<string, unknown>) => {
      if (!opts.debug) return;
      try {
        appendFileSync(
          statePath.slice(0, statePath.lastIndexOf("/") + 1) + "plugin-debug.log",
          JSON.stringify({ at: new Date().toISOString(), ...o }) + "\n",
        );
      } catch {
        /* debug must never matter */
      }
    };
    if ((opts.wakeFilter !== undefined || process.env.LIAISELY_WAKE_FILTER !== undefined) && !wakeFilter) {
      // A filter value was asked for and did not resolve: say so once
      // (fail-open — the filter is OFF, and the log names why).
      dbg({
        wake_filter: "invalid",
        value: opts.wakeFilter ?? process.env.LIAISELY_WAKE_FILTER,
        resolved: "none (fail-open)",
      });
    }

    ctx.session.hook("context", async (event) => {
      const lastUser = lastUserText(event.messages);
      if (!lastUser) return;
      const turnKey = lastUser.slice(0, 200);
      // Mark BEFORE fetching: one fetch per user turn, and an outage must
      // not re-delay every later model call of the turn.
      if (lastTurn.get(event.sessionID) === turnKey) {
        // kind: host-provided on the request event, not in the public type.
        dbg({ session: event.sessionID, skip: "same-turn", kind: (event as any).kind });
        return;
      }
      lastTurn.set(event.sessionID, turnKey);
      try {
        const cursor = cursors.get(event.sessionID) ?? 0;
        const feedQs = (board ? `board=${encodeURIComponent(board)}&` : "") + `since=${cursor}&timeout=0`;
        // Board + events in parallel: the board carries the workflow
        // vocabulary the task fetches are scoped by.
        const [boardRes, eventsRes] = await Promise.allSettled([
          board ? getJSON(url, `/api/v1/boards/${encodeURIComponent(board)}`, token, agent, timeoutMs) : Promise.resolve(null),
          getJSON(url, `/api/v1/events?${feedQs}`, token, agent, timeoutMs),
        ]);
        // Cursor advances ONLY on a successful events fetch; on failure it
        // stays put, so the durable log replays the gap next turn. The
        // advance is nextCursor (the raw stream's head) — grouping happens
        // later, in renderBlock, and can never touch this math.
        let events: Event[] = [];
        let eventsLastSeq: number | null = null;
        if (eventsRes.status === "fulfilled" && eventsRes.value) {
          events = (eventsRes.value.items as Event[]) ?? [];
          eventsLastSeq = typeof eventsRes.value.last_seq === "number" ? (eventsRes.value.last_seq as number) : null;
          const newCursor = nextCursor(cursor, eventsLastSeq, events);
          if (newCursor > cursor) {
            cursors.set(event.sessionID, newCursor);
            saveCursors(statePath, cursors);
          }
        }
        // One task fetch per LIVE status (role !== "end"): the list face's
        // status filter is single-valued, and an unfiltered page is
        // consumed by terminal rows before live ones are seen (the
        // pagination trap). If the board fetch failed, the vocabulary is
        // unknown → fall back to the legacy single unfiltered page (a
        // degraded context beats none during a partial outage).
        let liveStatuses: string[] = [];
        let terminalStatuses: string[] = [];
        if (boardRes.status === "fulfilled" && boardRes.value?.workflow?.statuses) {
          const all = boardRes.value.workflow.statuses as Array<{ key: string; role: string }>;
          liveStatuses = all.filter((s) => s.role !== "end").map((s) => s.key);
          terminalStatuses = all.filter((s) => s.role === "end").map((s) => s.key);
        }
        const taskPaths = board
          ? liveStatuses.length
            ? liveStatuses.map((s) => `/api/v1/boards/${encodeURIComponent(board)}/tasks?status=${encodeURIComponent(s)}&limit=100`)
            : [`/api/v1/boards/${encodeURIComponent(board)}/tasks?limit=100`]
          : [];
        const tasksRes = await Promise.allSettled(
          taskPaths.map((p) => getJSON(url, p, token, agent, timeoutMs)),
        );
        let tasks: Task[] = [];
        for (const r of tasksRes) if (r.status === "fulfilled" && r.value) tasks = tasks.concat((r.value.items as Task[]) ?? []);
        // A partial read degrades to the sections that succeeded and says
        // so in one line (the outage-discipline law): name what failed so
        // the agent knows the block is incomplete, not authoritative.
        const failed: string[] = [];
        if (eventsRes.status === "rejected") failed.push("event feed");
        if (board && boardRes.status === "rejected") failed.push("board");
        if (taskPaths.length && tasksRes.some((r) => r.status === "rejected")) failed.push("task list");
        const note = failed.length ? `degraded: ${failed.join("; ")} unreachable this turn (those sections are omitted)` : undefined;
        // The wake-filter accounting + the poller identity (LIA-978, owner
        // decisions 2 + 5): the suppressed count is TAKEN (read-and-reset —
        // it renders once per turn, "N non-mention wakes since last turn"),
        // and the poller line names who receives push wakes (the fan-out
        // law: a follower session's context is pull-side by design).
        const suppressedWakes = watcher ? watcher.takeSuppressedCount() : 0;
        const pollerLine = pollerLineFor(watcher, readPollerOwner(watcherDir), watchOn, Date.now());
        const block = renderBlock(board || undefined, agent, tasks, events, tasksLimit, eventsLimit, {
          rawEvents,
          terminalStatuses: terminalStatuses.length ? terminalStatuses : undefined,
          note,
          suppressedWakes,
          pollerLine,
        });
        const sysBefore = event.system.length;
        if (block) event.system.push({ type: "text", text: block });
        dbg({
          session: event.sessionID,
          kind: (event as any).kind,
          cursorBefore: cursor,
          cursorAfter: cursors.get(event.sessionID) ?? cursor,
          eventsLastSeq,
          eventsFetched: events.length,
          eventsSeq: events.map((e) => e.seq),
          tasksFetched: tasks.length,
          statusFetches: taskPaths.length,
          blockBytes: block ? block.length : null,
          system: sysBefore + "->" + event.system.length,
          ok: true,
        });
      } catch (err) {
        // The board must never break model dispatch: unreachable → inject
        // nothing (the turn simply proceeds without the block).
        dbg({ session: event.sessionID, kind: (event as any).kind, ok: false, error: String(err) });
      }
    });

    // The mutating verbs (docs/llm-surfaces.md): task_move / task_patch with
    // the one-retry VERSION_CONFLICT policy (verbs.ts) — a stale
    // version costs the agent nothing but a transparent re-read (the
    // result carries retried: true). Registered as tools when the host
    // exposes the tool surface; a host without it (or a registration
    // failure) leaves the plugin context-only, as before — a verbs
    // problem must never break the context hook (outage discipline).
    if (typeof ctx.tool?.transform === "function") {
      try {
        const client: VerbClient = { url, token, agent: agent || undefined, timeoutMs };
        const reg = await ctx.tool.transform((tool: any) => {
          tool.add({
            name: "task_move",
            input: Schema.Struct({
              board: Schema.String,
              key: Schema.String,
              to: Schema.String,
              version: Schema.Number,
              note: Schema.optional(Schema.String),
            }),
            description:
              "Move a board task to a status (the spec's patchTask with status set; `note` rides note-gated targets). Optimistic concurrency: pass the row's current version. A single VERSION_CONFLICT is retried transparently against the fresh version (the result carries retried: true); a second conflict surfaces verbatim.",
            // The PROMISE entry's host contract (dist/promise/tool.d.ts Info):
            // execute is a plain function returning Promise<Tool.Result> — the
            // adapter wraps it with Promise.resolve + Effect.tryPromise. An
            // Effect returned from here is NOT thenable (effect v4), so
            // Promise.resolve passes it through unexecuted and the host reads
            // the Effect object as the result: the tool answers "undefined" and
            // the board is never called (observed live 2026-12-24; the mirror
            // fix is portcullis PR #3). The result rides the Tool.Result
            // content shape ({ content }). A thrown error rides the adapter's
            // catch — the plain Error carries the engine's envelope verbatim
            // (verbErrorText), so the host surfaces the board's error text.
            execute: async (input: any) => {
              try {
                const r = await taskMove(client, input.board, input.key, input.to, input.version, input.note);
                return { content: JSON.stringify(r) };
              } catch (e) {
                throw new Error(verbErrorText(e));
              }
            },
          } as any);
          tool.add({
            name: "task_patch",
            input: Schema.Struct({
              board: Schema.String,
              key: Schema.String,
              version: Schema.Number,
              status: Schema.optional(Schema.String),
              note: Schema.optional(Schema.String),
              priority: Schema.optional(Schema.Number),
              reviewer: Schema.optional(Schema.String),
              labels: Schema.optional(Schema.Array(Schema.String)),
              paths: Schema.optional(Schema.Array(Schema.String)),
              artifacts: Schema.optional(
                Schema.Array(Schema.Struct({ kind: Schema.String, ref: Schema.String, url: Schema.optional(Schema.String), body: Schema.optional(Schema.String) })),
              ),
              due: Schema.optional(Schema.String),
            }),
            description:
              "Patch a board task (status, note, priority, reviewer, labels, paths, artifacts, due — pass at least one field). Optimistic concurrency: pass the row's current version. A single VERSION_CONFLICT is retried transparently against the fresh version (the result carries retried: true); a second conflict surfaces verbatim.",
            // Same PROMISE-entry contract as task_move above: a plain async
            // function resolving to { content } — never an Effect.
            execute: async (input: any) => {
              try {
                const fields: Record<string, unknown> = {};
                for (const k of ["status", "note", "priority", "reviewer", "labels", "paths", "artifacts", "due"]) {
                  if (input[k] !== undefined) fields[k] = input[k];
                }
                const r = await taskPatch(client, input.board, input.key, fields, input.version);
                return { content: JSON.stringify(r) };
              } catch (e) {
                throw new Error(verbErrorText(e));
              }
            },
          } as any);
        });
        cleanups.push(() => reg.dispose());
      } catch (err) {
        dbg({ ok: false, tools: false, error: String(err) });
      }
    }

    // The resident watcher (the engagement model's push half, §8): a
    // long-poll held for the life of the process. On a wake
    // addressed to this agent, start an agent session with the payload as
    // its first message (the host's own session primitive). The two-line
    // contract: no board logic. Outage discipline: bounded calls, backoff,
    // cursor replay — a board outage costs the board nothing.
    if (watchOn) {
      try {
        watcher = createWatcher({
          url,
          token,
          agent,
          board: board || undefined,
          wakeFilter,
          receiptsRow,
          deliver: async (briefing) => {
            // The host's own session primitive (promise-based on this
            // ctx): create the session, send the wake payload as its
            // first message, then WAIT for the session to run to
            // completion. The deliverer resolving = the session is done —
            // that is what bounds concurrent wake sessions to one (the
            // watcher's delivery worker awaits each in turn; the poll
            // loop never blocks, so the channel stays held — the
            // decoupling law; the local model's throughput is the
            // constraint a pile-up would starve). Each delivery runs
            // under the watcher's watchdog ceiling (default 2h): on
            // expiry it is abandoned and logged — the context hook is
            // the pull-side backstop for the row. The resolved session id
            // is the delivered receipt's `session` field (DOC-3 §1).
            const session = await ctx.session.create({
              title: (briefing.task?.key ? `wake: ${briefing.task.key}` : "liaisely wake").trim(),
              metadata: { source: "liaisely-wake" },
            });
            await ctx.session.prompt({ sessionID: session.id, text: renderWake(briefing) });
            await ctx.session.wait({ sessionID: session.id });
            return session.id;
          },
          stateDir: opts.stateDir,
          debug: (o) => dbg(o),
        });
        watcher.start();
        dbg({ ok: true, watcher: true, watch: "on" });
        cleanups.push(() => {
          void watcher?.stop(); // the closure loses the assignment narrowing; the push only happens on a wired watcher
        });
      } catch (err) {
        // A watcher wiring problem must never break the context hook or
        // the verbs (outage discipline): the plugin degrades to
        // context-only.
        dbg({ ok: false, watcher: false, error: String(err) });
      }
    } else if (agent) {
      // Opt-in watcher is off (an agent is configured but watch was not asked
      // for): say so, so the opt-in is not a silent trap. dbg is this
      // plugin's log channel.
      dbg({ ok: true, watcher: false, watch: "off", hint: "set watch:true or LIAISELY_WATCH=1 for push wakes" });
    }

    return () => {
      lastTurn.clear();
      cursors.clear();
      for (const f of cleanups) f();
    };
  },
});
