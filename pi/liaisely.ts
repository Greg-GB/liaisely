import type { ExtensionAPI } from "@earendil-works/pi-coding-agent";
import { Text } from "@earendil-works/pi-tui";
import { Type } from "typebox";
import { appendFileSync, mkdirSync, readFileSync, renameSync, statSync, writeFileSync } from "node:fs";
import { execSync } from "node:child_process";
import { dirname, join } from "node:path";
import { fileURLToPath } from "node:url";
import { resolveConfig, type LiaiselyConfig } from "./config.js";
import { createWatcher, readLockOwner, renderWake, stateDirFor, type Receipt, type StartReceipt } from "./watcher.js";
import {
  appendReceipt,
  runDailyDigest,
} from "./receipts.js";

// ---------------------------------------------------------------------------
// Liaisely board client — first-class pi tools over the board's REST face.
//
// The board is the law: claims are atomic, done requires an evidence note,
// the review gate is enforced in the engine, and the error envelope tells
// you why a move was refused and what to do instead. This extension
// registers the work-loop core as native tools so an agent works the board
// without codemode indirection:
//
//   liaisely_wait (for work) -> liaisely_claim -> work -> liaisely_done
//
// Configuration is env-only (see ./config.ts) — there are no defaults and
// no hardcoded values in this file:
//
//   LIAISELY_URL         board server base URL (required)
//   LIAISELY_TOKEN       personal token value
//   LIAISELY_TOKEN_FILE  path to a file containing the token
//   LIAISELY_BOARD       board key (optional; single-board servers auto-resolve)
//   LIAISELY_AGENT       agent identity (optional; scopes attention/summary)
//   LIAISELY_WATCH       opt-in the resident watcher: "1"/"true"/"on"/"yes"
//                        (default OFF — the watcher holds a long-poll and
//                        injects into your live session; it must be asked for)
//   LIAISELY_CONFIG      optional JSON file supplying any of the above
//
// A personal token is a LOCKED identity: the board authenticates the caller
// as its owner, so no separate identity header is sent.
// ---------------------------------------------------------------------------

const TIMEOUT_MS = 15_000;
const WAIT_CAP_S = 55; // server-side event long-poll cap

/** One board HTTP call. Throws with the board's error envelope (code + message) on non-2xx — the envelope is the protocol. */
async function call(
  cfg: LiaiselyConfig,
  method: "GET" | "POST" | "PATCH" | "PUT",
  path: string,
  body: unknown,
  signal?: AbortSignal,
  timeoutMs = TIMEOUT_MS,
): Promise<unknown> {
  const url = cfg.url + path;
  const headers: Record<string, string> = {
    Accept: "application/json",
    Authorization: `Bearer ${cfg.token}`,
  };
  if (body !== undefined) headers["Content-Type"] = "application/json";

  const controller = new AbortController();
  const timer = setTimeout(
    () => controller.abort(new Error(`liaisely timed out after ${timeoutMs}ms`)),
    timeoutMs,
  );
  if (signal) {
    if (signal.aborted) controller.abort(signal.reason);
    else signal.addEventListener("abort", () => controller.abort(signal.reason), { once: true });
  }

  try {
    const res = await fetch(url, {
      method,
      headers,
      body: body === undefined ? undefined : JSON.stringify(body),
      signal: controller.signal,
    });
    const text = await res.text();
    let data: unknown;
    try {
      data = text ? JSON.parse(text) : {};
    } catch {
      throw new Error(`liaisely returned non-JSON (HTTP ${res.status}): ${text.slice(0, 200)}`);
    }
    if (!res.ok) {
      const err = (data as { error?: { code?: string; message?: string; key?: string } })?.error;
      const where = err?.key ? ` (on ${err.key})` : "";
      const e = new Error(
        `LIAISELY ${err?.code ?? `HTTP ${res.status}`}${where}: ${err?.message ?? text.slice(0, 200)}`,
      );
      // The envelope's code rides the error too — the retry law (LIA-961)
      // matches on it; the message above stays the protocol's answer.
      (e as { liaiselyCode?: string }).liaiselyCode = err?.code;
      throw e;
    }
    return data;
  } finally {
    clearTimeout(timer);
  }
}

interface TaskView {
  key?: string;
  title?: string;
  status?: string;
  assignee?: string | null;
  reviewer?: string | null;
  version?: number;
  priority?: number;
  labels?: string[];
  [k: string]: unknown;
}

function asTask(data: unknown): TaskView | undefined {
  const d = data as Record<string, unknown> | null;
  if (d && typeof d === "object") {
    if (typeof d.key === "string" && typeof d.status === "string") return d as TaskView; // bare task (create/move/done/release/approve/reject)
    if (d.task && typeof d.task === "object") return d.task as TaskView; // {task} envelope (claim)
  }
  return undefined;
}

function taskLine(t: TaskView): string {
  const who = t.assignee ? ` @${t.assignee}` : "";
  const rev = t.reviewer ? ` (review: ${t.reviewer})` : "";
  const labels = t.labels?.length ? ` [${t.labels.join(", ")}]` : "";
  return `${t.key ?? "?"} [${t.status ?? "?"}]${who}${rev}${labels} — ${t.title ?? "(untitled)"}`;
}

function compactJson(data: unknown, max = 6000): string {
  const s = JSON.stringify(data);
  if (!s) return "(empty)";
  return s.length > max ? s.slice(0, max - 3) + "..." : s;
}

function textResult(text: string, details?: Record<string, unknown>) {
  return { content: [{ type: "text" as const, text }], details };
}

// -- bounded auto-retry on VERSION_CONFLICT (LIA-961) -------------------------
// The board's own actors (the review-routing reflex, the attention sweep,
// the awaiting-merge marker) bump a row's version between an agent's read
// and its write — the conflict is the race, not the agent's fault. On a
// conflict the row is re-read and the SAME operation retried, but only
// when the bump is board-authored (the newest event naming the row
// carries actor "board" and mutates the row) and the row is not terminal.
// A conflict whose newest event is a human's — or another agent's —
// surfaces immediately: a person may have changed the intent. Retries are
// bounded (RETRY_MAX) with a short backoff; when they exhaust, or the
// re-read cannot confirm a board-authored bump, the last conflict envelope
// surfaces verbatim — the protocol's answer is never swallowed.
const RETRY_MAX = 3;
const RETRY_BACKOFF_MS = 250;
// The row-mutating kinds a board actor writes; the named culprits (the
// review-decision recording, the attention sweep, the awaiting_merge_since
// marking) all ride task-patched / review-decision. Delivery bookkeeping
// (mentioned/delivered/wake-*) is board-actor but never bumps the row.
const BOARD_ROW_KINDS = new Set(["task-patched", "task-moved", "claimed", "claim-expired", "review-decision"]);

function isConflict(err: unknown): boolean {
  return (err as { liaiselyCode?: string })?.liaiselyCode === "VERSION_CONFLICT";
}

/** The board path builder (module level — conflictRetry reads it too). */
const boardPathStatic = (b: string) => `/api/v1/boards/${encodeURIComponent(b)}`;

// The build identifier (LIA-990): the version carrier + the git short sha +
// a dirty flag — the receipt's `build` field, and the runtime attestation
// the conformance kit asserts against ("which build was running at the
// event time" — the 2026-12-14 15:29 archaeology, in one read). Best-effort
// at every layer: no carrier → "unknown"; no git → version only; a dirty
// tree says so (the running code may be newer than HEAD — the 2026-12-14
// reload lesson: the believed-applied build was not the running one).
function buildIdFor(dir: string): string {
  let version = "unknown";
  try {
    version = String(
      (JSON.parse(readFileSync(join(dir, "package.json"), "utf8")) as { version?: unknown }).version ?? "unknown",
    );
  } catch {
    /* no carrier — version unknown */
  }
  let sha = "";
  let dirty = "";
  try {
    sha = execSync("git rev-parse --short HEAD", { cwd: dir, stdio: ["ignore", "pipe", "ignore"], timeout: 3000 })
      .toString()
      .trim();
    if (sha) {
      const porcelain = execSync("git status --porcelain", { cwd: dir, stdio: ["ignore", "pipe", "ignore"], timeout: 3000 })
        .toString()
        .trim();
      dirty = porcelain ? "-dirty" : "";
    }
  } catch {
    /* no git (or slow) — version only */
  }
  return sha ? `${version}+${sha}${dirty}` : version;
}

/** The newest event naming the row (the tail read — the last 200 board events). */
async function newestRowEvent(
  cfg: LiaiselyConfig,
  board: string,
  key: string,
  signal?: AbortSignal,
): Promise<{ actor?: string; kind?: string } | undefined> {
  const data = (await call(
    cfg,
    "GET",
    `/api/v1/events?board=${encodeURIComponent(board)}`,
    undefined,
    signal,
  )) as { items?: Array<{ task?: string | null; actor?: string; kind?: string }> };
  const named = (data.items ?? []).filter((e) => e.task === key);
  return named.length ? named[named.length - 1] : undefined;
}

/**
 * Run one board write, retrying a board-authored VERSION_CONFLICT up to
 * RETRY_MAX times (re-read the row, fresh version, short backoff). Any
 * other error — and any conflict the re-read does not confirm as a board
 * bump on a live row — surfaces verbatim. Returns the data plus the retry
 * count and the version the winning write rode, so the tool can log them.
 */
async function conflictRetry(
  cfg: LiaiselyConfig,
  board: string,
  key: string,
  method: "POST" | "PATCH",
  path: string,
  body: Record<string, unknown>,
  signal?: AbortSignal,
): Promise<{ data: unknown; retries: number; retriedVersion?: number }> {
  let last: unknown;
  let fresh = 0;
  for (let attempt = 0; attempt <= RETRY_MAX; attempt++) {
    try {
      const data = await call(cfg, method, path, body, signal);
      return { data, retries: attempt, ...(fresh ? { retriedVersion: fresh } : {}) };
    } catch (err) {
      if (!isConflict(err)) throw err; // not the version race — the envelope is the answer
      last = err;
      if (attempt === RETRY_MAX) break; // bounded: retries exhausted, surface verbatim
      let row: TaskView | undefined;
      try {
        row = asTask(
          await call(cfg, "GET", boardPathStatic(board) + `/tasks/${encodeURIComponent(key)}`, undefined, signal),
        );
      } catch {
        throw err; // the re-read failed — the conflict envelope is the answer we have
      }
      let ev: { actor?: string; kind?: string } | undefined;
      try {
        ev = await newestRowEvent(cfg, board, key, signal);
      } catch {
        ev = undefined; // an unconfirmed bump is not retried
      }
      const terminal = row?.status === "done" || row?.status === "cancelled";
      const boardAuthored = ev?.actor === "board" && BOARD_ROW_KINDS.has(ev?.kind ?? "");
      if (!row || row.version === undefined || terminal || !boardAuthored) throw err;
      fresh = row.version;
      body.version = row.version; // the same operation, on the fresh version
      await new Promise((r) => setTimeout(r, RETRY_BACKOFF_MS * (attempt + 1)));
    }
  }
  throw last;
}

/** The retry log line (LIA-961 acceptance: how many retries, final version). */
function retryNote(retries: number, retriedVersion?: number): string {
  return retries > 0
    ? ` (auto-retried ${retries}× after board version bumps; final version ${retriedVersion})`
    : "";
}

export default function (pi: ExtensionAPI) {
  const cfg = resolveConfig();

  // Board resolution: explicit per-call > configured > the server's single
  // board (the MCP face's single-board convention). Ambiguous servers refuse
  // loudly — there is no default board.
  let resolvedBoard: string | undefined;
  async function getBoard(explicit?: string): Promise<string> {
    if (explicit) return explicit;
    if (cfg.board) return cfg.board;
    if (resolvedBoard) return resolvedBoard;
    const data = (await call(cfg, "GET", "/api/v1/boards", undefined)) as {
      items?: Array<{ key: string }>;
    };
    const boards = data.items ?? [];
    if (boards.length === 1) {
      resolvedBoard = boards[0].key;
      return resolvedBoard;
    }
    throw new Error(
      `Cannot pick a board: the server has ${boards.length} boards ` +
        `(${boards.map((b) => b.key).join(", ") || "none"}) — set LIAISELY_BOARD (env or LIAISELY_CONFIG).`,
    );
  }

  const boardPath = boardPathStatic;
  const boardParam = Type.Optional(
    Type.String({ description: "Board key (defaults to the configured board, or the server's single board)" }),
  );
  const versionParam = Type.Integer({
    description: "The task's current version from your last read (if_version law)",
  });

  // -- the work loop --------------------------------------------------------

  pi.registerTool({
    name: "liaisely_claim",
    label: "Board: Claim",
    description:
      "Claim the best ready task on the liaisely board (idempotent: while you hold a task it returns that one and refreshes its TTL — that is your heartbeat), or — with `key` — a specific task by key. Returns task: null when nothing is ready (a success). Re-claim every ~15 min during long work (claim TTL is 30 min).",
    promptSnippet: "liaisely_claim: claim the best ready board task (or heartbeat a held one)",
    promptGuidelines: [
      "liaisely_claim is the work-loop entry: claim -> work -> liaisely_done. A null task means the pool is empty; do not re-claim in a loop — liaisely_wait is how you wait for work.",
      "Pass `key` to claim one specific row (e.g. to attach a PR artifact to its row) instead of the best-ready pool claim; label/caps are pool filters and do not apply to a keyed claim.",
    ],
    parameters: Type.Object({
      board: boardParam,
      key: Type.Optional(Type.String({ description: "Claim this specific task key (e.g. LIA-42) instead of the best ready row — routes to the engine's per-task claim. label/caps do not apply." })),
      label: Type.Optional(Type.String({ description: "Only claim ready rows carrying this label" })),
      caps: Type.Optional(Type.String({ description: "Comma-separated capability set: only rows whose labels intersect it" })),
    }),

    async execute(_id, params, signal) {
      const board = await getBoard(params.board);
      let path: string;
      if (params.key) {
        // Claim a specific row — the engine's ClaimTask route. label/caps are
        // pool-search filters; a keyed claim names the row, so they do not apply.
        path = boardPath(board) + `/tasks/${encodeURIComponent(params.key)}/claim`;
      } else {
        const qs = new URLSearchParams();
        if (params.label) qs.set("label", params.label);
        if (params.caps) qs.set("caps", params.caps);
        const q = qs.toString();
        path = boardPath(board) + `/claim${q ? `?${q}` : ""}`;
      }
      const data = (await call(
        cfg,
        "POST",
        path,
        {},
        signal,
      )) as { task?: TaskView | null; [k: string]: unknown };
      const t = data.task;
      if (!t) return textResult("Nothing ready on the board (task: null). Use liaisely_wait to wait for work.", { task: null });
      return textResult(`Claimed: ${taskLine(t)} (version ${t.version})`, { task: t });
    },

    renderCall(args, theme) {
      const a = args as { board?: string; key?: string; label?: string };
      const tag = a.key ? ` ${a.key}` : a.label ? ` [${a.label}]` : "";
      return new Text(theme.fg("toolTitle", "board claim") + (tag ? theme.fg("accent", tag) : ""), 0, 0);
    },
    renderResult(result, _opts, theme) {
      const t = (result.details as { task?: TaskView })?.task;
      return new Text(theme.fg(t ? "success" : "muted", t ? taskLine(t) : "nothing ready"), 0, 0);
    },
  });

  pi.registerTool({
    name: "liaisely_done",
    label: "Board: Done",
    description:
      "Finish a task you hold, with an evidence note (required: what proves the work is done). Pass the task's current version for if_version parity.",
    parameters: Type.Object({
      board: boardParam,
      key: Type.String({ description: "Task key, e.g. LIA-42" }),
      note: Type.String({ description: "The evidence note (required on done)" }),
      version: Type.Optional(versionParam),
    }),

    async execute(_id, params, signal) {
      const board = await getBoard(params.board);
      const body: Record<string, unknown> = { note: params.note };
      if (params.version !== undefined) body.version = params.version;
      const r = await conflictRetry(
        cfg,
        board,
        params.key,
        "POST",
        boardPath(board) + `/tasks/${encodeURIComponent(params.key)}/done`,
        body,
        signal,
      );
      const t = asTask(r.data);
      const note = retryNote(r.retries, r.retriedVersion);
      return textResult(
        t ? `Done: ${taskLine(t)}${note}` : `Done: ${params.key}${note}`,
        { task: t, ...(r.retries > 0 ? { retries: r.retries, retriedVersion: r.retriedVersion } : {}) },
      );
    },

    renderCall(args, theme) {
      const a = args as { key?: string };
      return new Text(theme.fg("toolTitle", "board done") + theme.fg("accent", ` ${a.key ?? ""}`), 0, 0);
    },
    renderResult(result, _opts, theme) {
      return new Text(theme.fg("success", String((result.content[0] as { text?: string })?.text ?? "")), 0, 0);
    },
  });

  pi.registerTool({
    name: "liaisely_move",
    label: "Board: Move",
    description:
      "Move a task to another status through the engine's workflow law (e.g. to review before a gated done; in_progress -> ready is refused — use liaisely_release). A note may be required by the target status.",
    parameters: Type.Object({
      board: boardParam,
      key: Type.String({ description: "Task key, e.g. LIA-42" }),
      to: Type.String({ description: "Target status (backlog|ready|in_progress|review|done|blocked|cancelled)" }),
      note: Type.Optional(Type.String({ description: "Note for the move (required where the target status demands one)" })),
      version: versionParam,
    }),

    async execute(_id, params, signal) {
      const board = await getBoard(params.board);
      const body: Record<string, unknown> = { status: params.to, version: params.version };
      if (params.note !== undefined) body.note = params.note;
      const r = await conflictRetry(
        cfg,
        board,
        params.key,
        "PATCH",
        boardPath(board) + `/tasks/${encodeURIComponent(params.key)}`,
        body,
        signal,
      );
      const t = asTask(r.data);
      const note = retryNote(r.retries, r.retriedVersion);
      return textResult(
        t ? `Moved: ${taskLine(t)}${note}` : `Moved ${params.key} -> ${params.to}${note}`,
        { task: t, ...(r.retries > 0 ? { retries: r.retries, retriedVersion: r.retriedVersion } : {}) },
      );
    },

    renderCall(args, theme) {
      const a = args as { key?: string; to?: string };
      return new Text(theme.fg("toolTitle", "board move") + theme.fg("accent", ` ${a.key ?? ""} -> ${a.to ?? "?"}`), 0, 0);
    },
    renderResult(result, _opts, theme) {
      return new Text(theme.fg("success", String((result.content[0] as { text?: string })?.text ?? "")), 0, 0);
    },
  });

  pi.registerTool({
    name: "liaisely_release",
    label: "Board: Release",
    description:
      "Release a held task back to the ready pool — the legal exit for a mis-claim (assignee + claim TTL cleared). The engine refuses everyone else on the row.",
    parameters: Type.Object({
      board: boardParam,
      key: Type.String({ description: "Task key, e.g. LIA-42" }),
      note: Type.Optional(Type.String({ description: "Why the row returns to the pool" })),
    }),

    async execute(_id, params, signal) {
      const board = await getBoard(params.board);
      const body: Record<string, unknown> = {};
      if (params.note !== undefined) body.note = params.note;
      const data = (await call(
        cfg,
        "POST",
        boardPath(board) + `/tasks/${encodeURIComponent(params.key)}/release`,
        body,
        signal,
      )) as Record<string, unknown>;
      const t = asTask(data);
      return textResult(t ? `Released: ${taskLine(t)}` : `Released ${params.key}`, { task: t });
    },

    renderCall(args, theme) {
      const a = args as { key?: string };
      return new Text(theme.fg("toolTitle", "board release") + theme.fg("accent", ` ${a.key ?? ""}`), 0, 0);
    },
    renderResult(result, _opts, theme) {
      return new Text(theme.fg("success", String((result.content[0] as { text?: string })?.text ?? "")), 0, 0);
    },
  });

  pi.registerTool({
    name: "liaisely_patch",
    label: "Board: Patch",
    description:
      "Amend a task's declared fields without moving it: artifacts (the deliverable refs — the PR wire: {kind: pr, ref, url}), priority, reviewer, labels, paths (the declared scope), due, title, description, risk. version is required (if_version law; stale → 409). A list passed is replaced WHOLESALE — labels/paths/artifacts: pass every entry that should remain, an empty list clears. This is how a review submission lands: the kind-pr artifact + the [review] label.",
    parameters: Type.Object({
      board: boardParam,
      key: Type.String({ description: "Task key, e.g. LIA-42" }),
      version: versionParam,
      artifacts: Type.Optional(
        Type.Array(
          Type.Object({
            kind: Type.String({ description: "Artifact kind (pr, plan, markdown, diff, doc, …)" }),
            ref: Type.String({ description: "The reference (a numeric PR number for kind pr)" }),
            url: Type.Optional(Type.String({ description: "The reference URL" })),
            note: Type.Optional(Type.String()),
            body: Type.Optional(Type.String({ description: "Inline deliverable text (the renderable kinds)" })),
            commit: Type.Optional(Type.String({ description: "Branch/SHA context (for kind diff: the base)" })),
            sha: Type.Optional(Type.String({ description: "Pinned-document sha256 (exactly 64 lowercase hex)" })),
          }),
          { description: "Replaces the task's artifact list wholesale (empty list clears)" },
        ),
      ),
      priority: Type.Optional(Type.Number({ description: "Priority 0..5 (higher = more urgent)" })),
      reviewer: Type.Optional(Type.String({ description: "Named reviewer (must differ from the assignee, the actor, and the creator; must be a registered agent with the reviewer role)" })),
      labels: Type.Optional(Type.Array(Type.String(), { description: "The label list, replaced wholesale (e.g. [review], [ops])" })),
      paths: Type.Optional(Type.Array(Type.String(), { description: "Declared scope globs, replaced wholesale (assignee only)" })),
      due: Type.Optional(Type.String({ description: "Due date, RFC3339" })),
      title: Type.Optional(Type.String({ description: "Amend the title (unclaimed, artifact-free rows only)" })),
      description: Type.Optional(Type.String({ description: "Amend the description (unclaimed, artifact-free rows only)" })),
      risk: Type.Optional(Type.String({ description: "Risk tier (low|medium|high)" })),
    }),

    async execute(_id, params, signal) {
      const board = await getBoard(params.board);
      const body: Record<string, unknown> = { version: params.version };
      if (params.artifacts !== undefined) body.artifacts = params.artifacts;
      if (params.priority !== undefined) body.priority = params.priority;
      if (params.reviewer !== undefined) body.reviewer = params.reviewer;
      if (params.labels !== undefined) body.labels = params.labels;
      if (params.paths !== undefined) body.paths = params.paths;
      if (params.due !== undefined) body.due = params.due;
      if (params.title !== undefined) body.title = params.title;
      if (params.description !== undefined) body.description = params.description;
      if (params.risk !== undefined) body.risk = params.risk;
      const data = (await call(
        cfg,
        "PATCH",
        boardPath(board) + `/tasks/${encodeURIComponent(params.key)}`,
        body,
        signal,
      )) as Record<string, unknown>;
      const t = asTask(data);
      return textResult(t ? `Patched: ${taskLine(t)}` : `Patched ${params.key}`, { task: t });
    },

    renderCall(args, theme) {
      const a = args as { key?: string };
      return new Text(theme.fg("toolTitle", "board patch") + theme.fg("accent", ` ${a.key ?? ""}`), 0, 0);
    },
    renderResult(result, _opts, theme) {
      return new Text(theme.fg("success", String((result.content[0] as { text?: string })?.text ?? "")), 0, 0);
    },
  });

  pi.registerTool({
    name: "liaisely_block",
    label: "Board: Block",
    description:
      "Block a task with a reason (the block-with-reason shape: the reason rides the move event and is the row's stall diagnosis). The blocked status key is resolved from the board's workflow (role: blocked) — you never guess it. The row keeps its assignee; liaisely_unblock returns it to the pre-block status.",
    parameters: Type.Object({
      board: boardParam,
      key: Type.String({ description: "Task key, e.g. LIA-42" }),
      reason: Type.String({ description: "Why it is blocked (names the exact action or the re-entry condition)" }),
      version: versionParam,
    }),

    async execute(_id, params, signal) {
      const board = await getBoard(params.board);
      const b = (await call(cfg, "GET", boardPath(board), undefined, signal)) as {
        workflow?: { statuses?: Array<{ key: string; role: string }> };
      };
      const st = b.workflow?.statuses?.find((s) => s.role === "blocked");
      if (!st) {
        throw new Error(`Board ${board}'s workflow has no blocked-role status — the row cannot be blocked`);
      }
      const data = (await call(
        cfg,
        "PATCH",
        boardPath(board) + `/tasks/${encodeURIComponent(params.key)}`,
        { status: st.key, note: params.reason, version: params.version },
        signal,
      )) as Record<string, unknown>;
      const t = asTask(data);
      return textResult(t ? `Blocked: ${taskLine(t)}` : `Blocked ${params.key}`, { task: t });
    },

    renderCall(args, theme) {
      const a = args as { key?: string };
      return new Text(theme.fg("toolTitle", "board block") + theme.fg("accent", ` ${a.key ?? ""}`), 0, 0);
    },
    renderResult(result, _opts, theme) {
      return new Text(theme.fg("warning", String((result.content[0] as { text?: string })?.text ?? "")), 0, 0);
    },
  });

  pi.registerTool({
    name: "liaisely_unblock",
    label: "Board: Unblock",
    description:
      "Unblock a blocked task: the engine returns it to the status it was blocked from (stored pre-block status — you never guess it). The optional note rides the unblock event. No version needed — this is not a move you steer.",
    parameters: Type.Object({
      board: boardParam,
      key: Type.String({ description: "Task key, e.g. LIA-42" }),
      note: Type.Optional(Type.String({ description: "Why the row re-armed (rides the unblock event)" })),
    }),

    async execute(_id, params, signal) {
      const board = await getBoard(params.board);
      const body: Record<string, unknown> = {};
      if (params.note !== undefined) body.note = params.note;
      const data = (await call(
        cfg,
        "POST",
        boardPath(board) + `/tasks/${encodeURIComponent(params.key)}/unblock`,
        body,
        signal,
      )) as Record<string, unknown>;
      const t = asTask(data);
      return textResult(t ? `Unblocked: ${taskLine(t)}` : `Unblocked ${params.key}`, { task: t });
    },

    renderCall(args, theme) {
      const a = args as { key?: string };
      return new Text(theme.fg("toolTitle", "board unblock") + theme.fg("accent", ` ${a.key ?? ""}`), 0, 0);
    },
    renderResult(result, _opts, theme) {
      return new Text(theme.fg("success", String((result.content[0] as { text?: string })?.text ?? "")), 0, 0);
    },
  });

  // -- the review gate ------------------------------------------------------

  pi.registerTool({
    name: "liaisely_approve",
    label: "Board: Approve",
    description:
      "Approve a task in review (review -> done). Only the named reviewer may act; self-approval is refused by the engine. Requires a note.",
    parameters: Type.Object({
      board: boardParam,
      key: Type.String({ description: "Task key, e.g. LIA-42" }),
      note: Type.String({ description: "The approval note (what was checked, what it showed)" }),
      version: Type.Optional(versionParam),
    }),

    async execute(_id, params, signal) {
      const board = await getBoard(params.board);
      const body: Record<string, unknown> = { note: params.note };
      if (params.version !== undefined) body.version = params.version;
      const r = await conflictRetry(
        cfg,
        board,
        params.key,
        "POST",
        boardPath(board) + `/tasks/${encodeURIComponent(params.key)}/approve`,
        body,
        signal,
      );
      const t = asTask(r.data);
      const note = retryNote(r.retries, r.retriedVersion);
      return textResult(
        t ? `Approved: ${taskLine(t)}${note}` : `Approved ${params.key}${note}`,
        { task: t, ...(r.retries > 0 ? { retries: r.retries, retriedVersion: r.retriedVersion } : {}) },
      );
    },

    renderCall(args, theme) {
      const a = args as { key?: string };
      return new Text(theme.fg("toolTitle", "board approve") + theme.fg("accent", ` ${a.key ?? ""}`), 0, 0);
    },
    renderResult(result, _opts, theme) {
      return new Text(theme.fg("success", String((result.content[0] as { text?: string })?.text ?? "")), 0, 0);
    },
  });

  pi.registerTool({
    name: "liaisely_reject",
    label: "Board: Reject",
    description:
      "Reject a task in review (sends it back to in_progress). Only the named reviewer may act. Requires a note naming what to change.",
    parameters: Type.Object({
      board: boardParam,
      key: Type.String({ description: "Task key, e.g. LIA-42" }),
      note: Type.String({ description: "What must change" }),
      version: Type.Optional(versionParam),
    }),

    async execute(_id, params, signal) {
      const board = await getBoard(params.board);
      const body: Record<string, unknown> = { note: params.note };
      if (params.version !== undefined) body.version = params.version;
      const r = await conflictRetry(
        cfg,
        board,
        params.key,
        "POST",
        boardPath(board) + `/tasks/${encodeURIComponent(params.key)}/reject`,
        body,
        signal,
      );
      const t = asTask(r.data);
      const note = retryNote(r.retries, r.retriedVersion);
      return textResult(
        t ? `Rejected: ${taskLine(t)}${note}` : `Rejected ${params.key}${note}`,
        { task: t, ...(r.retries > 0 ? { retries: r.retries, retriedVersion: r.retriedVersion } : {}) },
      );
    },

    renderCall(args, theme) {
      const a = args as { key?: string };
      return new Text(theme.fg("toolTitle", "board reject") + theme.fg("accent", ` ${a.key ?? ""}`), 0, 0);
    },
    renderResult(result, _opts, theme) {
      return new Text(theme.fg("success", String((result.content[0] as { text?: string })?.text ?? "")), 0, 0);
    },
  });

  // -- reads ----------------------------------------------------------------

  pi.registerTool({
    name: "liaisely_task",
    label: "Board: Task",
    description:
      "Read a task (key) — returns the task plus its last 20 comments, the resume context (the full thread pages through liaisely_comments; the event stream is liaisely_wait); or list tasks (status/assignee/label filters, cursor pagination). The default list read is open-only — terminal (done/cancelled) rows are excluded; include_terminal=true returns all rows. Key-read wire shape: text = the merged {task, comments} pack; details.data = the task row (unchanged shape), details.comments = the thread (additive), details.comments_error = a degraded-read marker.",
    parameters: Type.Object({
      board: boardParam,
      key: Type.Optional(Type.String({ description: "Task key to read (e.g. LIA-42); omit to list" })),
      status: Type.Optional(Type.String({ description: "List filter: status (backlog|ready|in_progress|review|done|blocked|cancelled)" })),
      assignee: Type.Optional(Type.String({ description: "List filter: assignee" })),
      label: Type.Optional(Type.String({ description: "List filter: label" })),
      include_terminal: Type.Optional(Type.Boolean({ description: "List reads exclude terminal (done/cancelled) rows by default; true = include them (all rows)" })),
      limit: Type.Optional(Type.Number({ description: "Page size (default 50, max 200)" })),
      cursor: Type.Optional(Type.String({ description: "Page cursor from next_cursor" })),
    }),

    async execute(_id, params, signal) {
      const board = await getBoard(params.board);
      if (params.key) {
        const data = await call(
          cfg,
          "GET",
          boardPath(board) + `/tasks/${encodeURIComponent(params.key)}`,
          undefined,
          signal,
        );
        // The resume context is task + thread: the REST getTask face serves
        // the slim row (the engine computes the full pack but writes only the
        // task), so the last-20 comments ride a second read of the comments
        // endpoint — the same page the full-thread tool pages (newest first).
        // Degrade-in-place (cross-review): a failed comments read leaves the
        // task half landing with a comments_error marker — the marker is what
        // separates "no comments" from "comments unavailable", so the two are
        // never silently confused.
        let comments: unknown[] = [];
        let commentsError: string | undefined;
        try {
          const commentsPage = (await call(
            cfg,
            "GET",
            boardPath(board) + `/tasks/${encodeURIComponent(params.key)}/comments?limit=20`,
            undefined,
            signal,
          )) as { items?: unknown[] } | null;
          comments = commentsPage?.items ?? [];
        } catch (e) {
          commentsError = e instanceof Error ? e.message : String(e);
        }
        // Wire-shape law (cross-review): details.data keeps its old meaning
        // (the task row) so a runtime consumer reading details.data.key does
        // not break silently; the thread rides an additive details.comments,
        // and the text leads with the merged {task, comments} pack.
        const pack = { task: data, comments };
        return textResult(compactJson(pack, 12000), { data, comments, comments_error: commentsError });
      }
      const qs = new URLSearchParams();
      if (params.status) qs.set("status", params.status);
      if (params.assignee) qs.set("assignee", params.assignee);
      if (params.label) qs.set("label", params.label);
      if (params.include_terminal) qs.set("include_terminal", "true");
      if (params.limit !== undefined) qs.set("limit", String(params.limit));
      if (params.cursor) qs.set("cursor", params.cursor);
      const data = (await call(
        cfg,
        "GET",
        boardPath(board) + `/tasks?${qs.toString()}`,
        undefined,
        signal,
      )) as { items?: TaskView[]; next_cursor?: string | null };
      const items = data.items ?? [];
      if (items.length === 0) return textResult("No tasks match.", { count: 0 });
      const text = items.map(taskLine).join("\n") + (data.next_cursor ? `\nnext_cursor: ${data.next_cursor}` : "");
      return textResult(text, { count: items.length, next_cursor: data.next_cursor ?? null });
    },

    renderCall(args, theme) {
      const a = args as { key?: string; status?: string };
      return new Text(
        theme.fg("toolTitle", "board task") + theme.fg("accent", a.key ? ` ${a.key}` : a.status ? ` [${a.status}]` : " (list)"),
        0,
        0,
      );
    },
    renderResult(result, _opts, theme) {
      const n = (result.details as { count?: number })?.count;
      return new Text(theme.fg("muted", n !== undefined ? `${n} task(s)` : "read"), 0, 0);
    },
  });

  pi.registerTool({
    name: "liaisely_comment",
    label: "Board: Comment",
    description:
      "Comment on a task thread. Your own comments on a held task refresh its 30-minute claim TTL. An 'at' names an agent and emits a mention wake for them.",
    parameters: Type.Object({
      board: boardParam,
      key: Type.String({ description: "Task key, e.g. LIA-42" }),
      body: Type.String({ description: "The comment text" }),
      at: Type.Optional(Type.String({ description: "Agent to @-mention (emits a mention event for them)" })),
    }),

    async execute(_id, params, signal) {
      const board = await getBoard(params.board);
      const body: Record<string, unknown> = { body: params.body };
      if (params.at) body.at = params.at;
      const data = (await call(
        cfg,
        "POST",
        boardPath(board) + `/tasks/${encodeURIComponent(params.key)}/comments`,
        body,
        signal,
      )) as Record<string, unknown>;
      const d = data as Record<string, unknown>;
      const comment = (d?.comment ?? (d && "body" in d ? d : null)) as Record<string, unknown> | null;
      return textResult(`Commented on ${params.key}${params.at ? ` (at ${params.at})` : ""}.`, { comment });
    },

    renderCall(args, theme) {
      const a = args as { key?: string; at?: string; body?: string };
      const display = (a.body ?? "").length > 48 ? (a.body ?? "").slice(0, 45) + "..." : (a.body ?? "");
      return new Text(
        theme.fg("toolTitle", "board comment") + theme.fg("accent", ` ${a.key ?? ""}${a.at ? ` @${a.at}` : ""} `) + theme.fg("muted", `"${display}"`),
        0,
        0,
      );
    },
    renderResult(result, _opts, theme) {
      return new Text(theme.fg("success", String((result.content[0] as { text?: string })?.text ?? "")), 0, 0);
    },
  });

  // The read surface for comment threads: a comment body reaches an agent
  // only through this read (or a wake that carries it), so the thread must
  // be pageable from the extension. The engine's comments endpoint already
  // serves it — newest first, integer-offset cursor — this tool is the face.
  pi.registerTool({
    name: "liaisely_comments",
    label: "Board: Comments",
    description:
      "Read a task's comment thread: one page, newest first (the latest comment leads). Page law (the engine's): default 50, max 200 per page; cursor is the integer offset from next_cursor (non-negative) — pass it to read the next page. The task read carries only the last 20; this tool pages the full thread. Each item: {id, comment_seq, task, author, body, at?, created_at}.",
    parameters: Type.Object({
      board: boardParam,
      key: Type.String({ description: "Task key to read the thread of (the key from a list read)" }),
      limit: Type.Optional(Type.Number({ description: "Page size (default 50, max 200)" })),
      cursor: Type.Optional(Type.String({ description: "Page cursor from next_cursor (integer offset)" })),
    }),

    async execute(_id, params, signal) {
      const board = await getBoard(params.board);
      const qs = new URLSearchParams();
      if (params.limit !== undefined) qs.set("limit", String(params.limit));
      if (params.cursor) qs.set("cursor", params.cursor);
      const q = qs.toString();
      const data = await call(
        cfg,
        "GET",
        boardPath(board) + `/tasks/${encodeURIComponent(params.key)}/comments${q ? `?${q}` : ""}`,
        undefined,
        signal,
      );
      return textResult(compactJson(data, 12000), { data });
    },

    renderCall(args, theme) {
      const a = args as { key?: string; cursor?: string };
      return new Text(
        theme.fg("toolTitle", "board comments") + theme.fg("accent", ` ${a.key ?? ""}`) + (a.cursor ? theme.fg("muted", ` @${a.cursor}`) : ""),
        0,
        0,
      );
    },
    renderResult(_result, _opts, theme) {
      return new Text(theme.fg("muted", "comments read"), 0, 0);
    },
  });

  // The read surface for board documents: list + fetch. Creation/update
  // stay on the engine's write face — the extension reads. The engine
  // enforces the pinned-document law on the read (a stored sha that no
  // longer matches the body is a named sha-mismatch refusal, never a
  // silent serve).
  pi.registerTool({
    name: "liaisely_doc",
    label: "Board: Doc",
    description:
      "Read board documents: omit dockey to list (creation order, newest last; default 50, max 200 per page; cursor is the integer offset from next_cursor); pass dockey to fetch one document — title, body, sha, labels, and revisions. A board doc read needs no wake that carries the body — this is the read path.",
    parameters: Type.Object({
      board: boardParam,
      dockey: Type.Optional(Type.String({ description: "Document key to fetch (from a list read); omit to list documents" })),
      limit: Type.Optional(Type.Number({ description: "List page size (default 50, max 200)" })),
      cursor: Type.Optional(Type.String({ description: "List page cursor from next_cursor (integer offset)" })),
    }),

    async execute(_id, params, signal) {
      const board = await getBoard(params.board);
      if (params.dockey) {
        const data = await call(
          cfg,
          "GET",
          boardPath(board) + `/documents/${encodeURIComponent(params.dockey)}`,
          undefined,
          signal,
        );
        return textResult(compactJson(data, 12000), { data });
      }
      const qs = new URLSearchParams();
      if (params.limit !== undefined) qs.set("limit", String(params.limit));
      if (params.cursor) qs.set("cursor", params.cursor);
      const q = qs.toString();
      const data = (await call(
        cfg,
        "GET",
        boardPath(board) + `/documents${q ? `?${q}` : ""}`,
        undefined,
        signal,
      )) as { items?: Array<Record<string, unknown>>; next_cursor?: string | null };
      const items = data.items ?? [];
      if (items.length === 0) return textResult("No documents.", { count: 0 });
      const text =
        items
          .map((d) => {
            const labels = Array.isArray(d.labels) && d.labels.length ? ` [${(d.labels as string[]).join(", ")}]` : "";
            return `${String(d.key ?? "")}  ${String(d.title ?? "")}  (${String(d.owner ?? "?")}, v${String(d.version ?? "?")})${labels}`;
          })
          .join("\n") + (data.next_cursor ? `\nnext_cursor: ${data.next_cursor}` : "");
      return textResult(text, { count: items.length, next_cursor: data.next_cursor ?? null });
    },

    renderCall(args, theme) {
      const a = args as { dockey?: string };
      return new Text(
        theme.fg("toolTitle", "board doc") + theme.fg("accent", a.dockey ? ` ${a.dockey}` : " (list)"),
        0,
        0,
      );
    },
    renderResult(result, _opts, theme) {
      const n = (result.details as { count?: number })?.count;
      return new Text(theme.fg("muted", n !== undefined ? `${n} doc(s)` : "read"), 0, 0);
    },
  });

  // The PR-fact verb (LIA-985): the board learns a task's PR state from the
  // agent that observes it. Exposed here so a cross-review verdict or a PR
  // state change is a first-class tool call, not a raw REST fallback. The
  // body carries EXACTLY one observation; the poller-only fields (check runs,
  // no-auto labels, the diff half) are deliberately NOT exposed — an agent
  // cannot make those observations, and setting them would claim one it did
  // not (the engine refuses those faces for non-poller callers).
  pi.registerTool({
    name: "liaisely_pr_report",
    label: "Board: PR Report",
    description:
      "Report the observed state of a task's referenced PR (the PR-fact verb). `pr` must match a kind=pr artifact on the task — the artifact is the identity, this report is its state. Report EXACTLY one observation: a state (open | merged | closed — merged needs merged_at + merge_commit), a query-failure class (unreachable | rate-limited | unauthorized | not-found — no state change, no wake), or your cross-review verdict (pass | fail — needs review_note, the reference to your findings). A merged or closed-unmerged transition wakes the task's assignee; the board NEVER auto-closes the row — that decision stays yours. Your identity is the reporting agent and is recorded on the fact.",
    parameters: Type.Object({
      board: boardParam,
      key: Type.String({ description: "Task key, e.g. LIA-42" }),
      pr: Type.String({ description: "The PR ref — must match a kind=pr artifact on the task" }),
      state: Type.Optional(Type.String({ description: "open | merged | closed (merged requires merged_at + merge_commit)" })),
      merged_at: Type.Optional(Type.String({ description: "RFC3339 merge timestamp (state=merged)" })),
      merge_commit: Type.Optional(Type.String({ description: "merge commit sha (state=merged)" })),
      error_class: Type.Optional(Type.String({ description: "unreachable | rate-limited | unauthorized | not-found — a query failure, no state change" })),
      review_verdict: Type.Optional(Type.String({ description: "pass | fail — your cross-review verdict" })),
      review_note: Type.Optional(Type.String({ description: "reference to your findings (required for a verdict)" })),
    }),

    async execute(_id, params, signal) {
      const board = await getBoard(params.board);
      const body: Record<string, unknown> = { pr: params.pr };
      if (params.state) body.state = params.state;
      if (params.merged_at) body.merged_at = params.merged_at;
      if (params.merge_commit) body.merge_commit = params.merge_commit;
      if (params.error_class) body.error_class = params.error_class;
      if (params.review_verdict) body.review_verdict = params.review_verdict;
      if (params.review_note) body.review_note = params.review_note;
      const fact = (await call(
        cfg,
        "POST",
        boardPath(board) + `/tasks/${encodeURIComponent(params.key)}/pr-facts`,
        body,
        signal,
      )) as Record<string, unknown>;
      const verdict = params.review_verdict ? ` (verdict ${params.review_verdict})` : params.state ? ` (state ${params.state})` : params.error_class ? ` (error ${params.error_class})` : "";
      return textResult(`Reported a PR fact on ${params.key}${verdict}.`, { fact });
    },

    renderCall(args, theme) {
      const a = args as { key?: string; pr?: string; state?: string; review_verdict?: string; error_class?: string };
      const obs = a.review_verdict ? `verdict:${a.review_verdict}` : a.state ? `state:${a.state}` : a.error_class ? `err:${a.error_class}` : "?";
      return new Text(
        theme.fg("toolTitle", "board pr-report") + theme.fg("accent", ` ${a.key ?? ""} pr ${a.pr ?? ""}`) + theme.fg("muted", ` (${obs})`),
        0,
        0,
      );
    },
    renderResult(result, _opts, theme) {
      return new Text(theme.fg("success", String((result.content[0] as { text?: string })?.text ?? "")), 0, 0);
    },
  });

  pi.registerTool({
    name: "liaisely_wait",
    label: "Board: Wait",
    description:
      "Long-poll the board's activity log (all events with seq > since, up to timeout_s; 0 = snapshot). THIS is how you wait for work — never poll task_list in a loop. Max timeout is 55 s.",
    promptSnippet: "liaisely_wait: long-poll the board's activity log (how you wait for work)",
    promptGuidelines: [
      "To wait for board work or changes, use liaisely_wait with your last seen seq — never poll task_list in a loop. An empty result means nothing new in the window.",
    ],
    parameters: Type.Object({
      board: boardParam,
      since: Type.Optional(Type.Number({ description: "Only events with seq greater than this (omit for the full recent stream)" })),
      timeout_s: Type.Optional(Type.Number({ description: "How long to wait, seconds (default 10, max 55; 0 = snapshot)" })),
      kind: Type.Optional(Type.String({ description: "Only events of this kind (e.g. task-moved, mentioned)" })),
      actor: Type.Optional(Type.String({ description: "Only events by this actor" })),
      task: Type.Optional(Type.String({ description: "Only events on this task key" })),
    }),

    async execute(_id, params, signal) {
      const board = await getBoard(params.board);
      const timeout_s = Math.min(Math.max(0, Math.floor(params.timeout_s ?? 10)), WAIT_CAP_S);
      const qs = new URLSearchParams();
      qs.set("board", board);
      if (params.since !== undefined) qs.set("since", String(params.since));
      qs.set("timeout", String(timeout_s));
      if (params.kind) qs.set("kind", params.kind);
      if (params.actor) qs.set("actor", params.actor);
      if (params.task) qs.set("task", params.task);
      const data = (await call(
        cfg,
        "GET",
        `/api/v1/events?${qs.toString()}`,
        undefined,
        signal,
        timeout_s * 1000 + 5000,
      )) as { items?: Array<Record<string, unknown>> };
      const items = data.items ?? [];
      if (items.length === 0) {
        return textResult(`No new board events in the ${timeout_s}s window.`, { count: 0, last_seq: params.since ?? null });
      }
      const lines = items.map((e) => {
        const d = e.data as Record<string, unknown> | undefined;
        const extra = [d?.from, d?.to].filter(Boolean).join("->");
        return `#${e.seq} ${e.at} ${e.kind}${e.task ? ` ${e.task}` : ""} by ${e.actor}${extra ? ` (${extra})` : ""}`;
      });
      return textResult(lines.join("\n"), { count: items.length, last_seq: items[items.length - 1]?.seq ?? null });
    },

    renderCall(args, theme) {
      const a = args as { since?: number; timeout_s?: number };
      return new Text(
        theme.fg("toolTitle", "board wait") + theme.fg("accent", a.since !== undefined ? ` since ${a.since}` : "") + theme.fg("muted", ` (${a.timeout_s ?? 10}s)`),
        0,
        0,
      );
    },
    renderResult(result, _opts, theme) {
      const n = (result.details as { count?: number })?.count ?? 0;
      return new Text(theme.fg(n ? "success" : "muted", n ? `${n} event(s)` : "no new events"), 0, 0);
    },
  });

  pi.registerTool({
    name: "liaisely_who",
    label: "Board: Who",
    description:
      "The agent roster: who is alive, what they hold, when they were last seen. Any authenticated board call refreshes your own last_seen, so this doubles as your liveness heartbeat.",
    parameters: Type.Object({}),

    async execute(_id, _params, signal) {
      const data = (await call(cfg, "GET", "/api/v1/who", undefined, signal)) as {
        items?: Array<{ name: string; alive: boolean; state?: string; last_seen?: string; held?: number }>;
      };
      const items = data.items ?? [];
      const lines = items.map((a) => {
        const state = a.alive
          ? `alive (${a.state ?? "active"})`
          : `dead (last seen ${a.last_seen ?? "?"})`;
        return `${a.name}: ${state}`;
      });
      return textResult(lines.join("\n") || "(empty roster)", { count: items.length });
    },

    renderCall(_args, theme) {
      return new Text(theme.fg("toolTitle", "board who"), 0, 0);
    },
    renderResult(result, _opts, theme) {
      const n = (result.details as { count?: number })?.count ?? 0;
      return new Text(theme.fg("muted", `${n} agent(s)`), 0, 0);
    },
  });

  pi.registerTool({
    name: "liaisely_attention",
    label: "Board: Attention",
    description:
      "The pending-decision window: rows needing a click — review-gate rows, @mentions, [ops]-blocked rows, and merge-gate rows (open PR artifact). Scoped to the configured agent when one is set; board-wide otherwise.",
    parameters: Type.Object({
      board: boardParam,
      limit: Type.Optional(Type.Number({ description: "Page size (default 50)" })),
      cursor: Type.Optional(Type.String({ description: "Page cursor from next_cursor" })),
    }),

    async execute(_id, params, signal) {
      const board = await getBoard(params.board);
      const qs = new URLSearchParams();
      if (cfg.agent) qs.set("actor", cfg.agent);
      if (params.limit !== undefined) qs.set("limit", String(params.limit));
      if (params.cursor) qs.set("cursor", params.cursor);
      const data = (await call(
        cfg,
        "GET",
        boardPath(board) + `/attention?${qs.toString()}`,
        undefined,
        signal,
      )) as {
        items?: Array<{ key: string; reasons: Array<{ reason: string }>; task?: TaskView }>;
        next_cursor?: string | null;
      };
      const items = data.items ?? [];
      if (items.length === 0) return textResult("Nothing needs attention right now.", { count: 0 });
      const text = items
        .map((i) => `${i.key} [${(i.reasons ?? []).map((r) => r.reason).join(", ")}] — ${i.task?.title ?? ""}`)
        .join("\n");
      return textResult(text, { count: items.length, items });
    },

    renderCall(_args, theme) {
      return new Text(theme.fg("toolTitle", "board attention"), 0, 0);
    },
    renderResult(result, _opts, theme) {
      const n = (result.details as { count?: number })?.count ?? 0;
      return new Text(theme.fg(n ? "warning" : "muted", n ? `${n} row(s) need attention` : "nothing pending"), 0, 0);
    },
  });

  pi.registerTool({
    name: "liaisely_summary",
    label: "Board: Summary",
    description:
      "The one-call board read: your active rows (the work queue), the pending-decision window, the roster, and the board's counts. Pure composition of existing reads — no state change.",
    parameters: Type.Object({
      board: boardParam,
    }),

    async execute(_id, params, signal) {
      const board = await getBoard(params.board);
      const qs = new URLSearchParams();
      if (cfg.agent) qs.set("actor", cfg.agent);
      const data = await call(cfg, "GET", boardPath(board) + `/summary?${qs.toString()}`, undefined, signal);
      return textResult(compactJson(data, 12000), { data });
    },

    renderCall(_args, theme) {
      return new Text(theme.fg("toolTitle", "board summary"), 0, 0);
    },
    renderResult(result, _opts, theme) {
      return new Text(theme.fg("muted", "board summary"), 0, 0);
    },
  });

  pi.registerTool({
    name: "liaisely_board",
    label: "Board: Board",
    description:
      "Read the board object: name, key, the full workflow (statuses with roles, the claim config, the review config, the auto-merge proof), and the board's counters. This is where you learn a board's workflow shape before steering rows through it.",
    parameters: Type.Object({
      board: boardParam,
    }),

    async execute(_id, params, signal) {
      const board = await getBoard(params.board);
      const data = (await call(cfg, "GET", boardPath(board), undefined, signal)) as Record<string, unknown>;
      return textResult(compactJson(data, 12000), { data });
    },

    renderCall(_args, theme) {
      return new Text(theme.fg("toolTitle", "board board"), 0, 0);
    },
    renderResult(result, _opts, theme) {
      return new Text(theme.fg("muted", "board read"), 0, 0);
    },
  });

  pi.registerTool({
    name: "liaisely_workflow",
    label: "Board: Workflow",
    description:
      "Get or replace the board's workflow. Without the workflow parameter: the current workflow (statuses + roles, claim/review/auto-merge config). With it: the FULL workflow JSON to install — change-safety is enforced by the engine (a status a task currently sits in must survive with the same role; routing/sensitive-paths/auto-merge edits are a gate decision, refused for agent-class tokens).",
    parameters: Type.Object({
      board: boardParam,
      workflow: Type.Optional(
        Type.String({
          description:
            "The full workflow as a JSON object string (statuses, claim, review, …) — omit to read the current one",
        }),
      ),
    }),

    async execute(_id, params, signal) {
      const board = await getBoard(params.board);
      if (params.workflow === undefined) {
        const b = (await call(cfg, "GET", boardPath(board), undefined, signal)) as { workflow?: unknown };
        const wf = b.workflow ?? null;
        return textResult(compactJson(wf, 12000), { workflow: wf });
      }
      let wf: unknown;
      try {
        wf = JSON.parse(params.workflow);
      } catch (e) {
        throw new Error(`workflow: not valid JSON: ${(e as Error).message}`);
      }
      if (typeof wf !== "object" || wf === null || Array.isArray(wf)) {
        throw new Error("workflow: must be a JSON object (the workflow shape)");
      }
      const data = (await call(
        cfg,
        "PUT",
        boardPath(board) + "/workflow",
        { workflow: wf },
        signal,
      )) as Record<string, unknown>;
      return textResult(`Workflow on ${board} updated.`, { data });
    },

    renderCall(args, theme) {
      const setting = (args as { workflow?: string })?.workflow !== undefined;
      return new Text(theme.fg("toolTitle", "board workflow") + (setting ? theme.fg("accent", " (set)") : " (get)"), 0, 0);
    },
    renderResult(result, _opts, theme) {
      return new Text(theme.fg("muted", String((result.content[0] as { text?: string })?.text ?? "")), 0, 0);
    },
  });

  // -- filing work ----------------------------------------------------------

  pi.registerTool({
    name: "liaisely_create",
    label: "Board: Create",
    description:
      "Create a task on the board (imperative title; description = context + acceptance criteria + required evidence). This is how work enters the board — every PR in the repo has a board task.",
    parameters: Type.Object({
      board: boardParam,
      title: Type.String({ description: "Imperative title, e.g. 'Fix the claim TTL expiry on blocked rows'" }),
      description: Type.Optional(
        Type.String({ description: "Context + acceptance criteria + the evidence a done note must carry" }),
      ),
      priority: Type.Optional(Type.Number({ description: "Priority (0..5, higher = more urgent; default 2)" })),
      labels: Type.Optional(Type.Array(Type.String(), { description: "Labels, e.g. [review], [ops]" })),
      reviewer: Type.Optional(Type.String({ description: "Named reviewer (a registered agent with the reviewer role; never yourself)" })),
      parent: Type.Optional(Type.String({ description: "Parent task key (makes the parent a container)" })),
    }),

    async execute(_id, params, signal) {
      const board = await getBoard(params.board);
      const body: Record<string, unknown> = { title: params.title };
      if (params.description !== undefined) body.description = params.description;
      if (params.priority !== undefined) body.priority = params.priority;
      if (params.labels !== undefined) body.labels = params.labels;
      if (params.reviewer !== undefined) body.reviewer = params.reviewer;
      if (params.parent !== undefined) body.parent = params.parent;
      const data = await call(cfg, "POST", boardPath(board) + `/tasks`, body, signal);
      const t = asTask(data);
      return textResult(t ? `Created: ${taskLine(t)}` : `Created a task on ${board}`, { task: t });
    },

    renderCall(args, theme) {
      const title = String((args as { title?: string })?.title ?? "");
      const display = title.length > 48 ? title.slice(0, 45) + "..." : title;
      return new Text(theme.fg("toolTitle", "board create") + theme.fg("accent", ` "${display}"`), 0, 0);
    },
    renderResult(result, _opts, theme) {
      const t = (result.details as { task?: TaskView })?.task;
      return new Text(theme.fg("success", t ? taskLine(t) : "created"), 0, 0);
    },
  });

  // -- the resident watcher (the engagement model's pi half) -------------------
  // Hold the board's long-poll for the life of the pi process; on a wake
  // addressed to this agent (LIAISELY_AGENT), inject the payload into the
  // live session — pi.sendUserMessage queues it and the agent acts on it in
  // its next turn. The watcher carries no board logic (the two-line
  // contract, docs/dispatcher-engagement.md §8); the fan-out lock in ./watcher.ts
  // elects ONE poller per state dir, so several pi sessions against one board
  // deliver through exactly one (the rest idle — their context hook is the
  // pull-side backstop).
  //
  // OPT-IN, off by default: the watcher is a resident poller that injects into
  // your live session, so it starts only when you ask for it — LIAISELY_WATCH
  // (or watch:true in LIAISELY_CONFIG) — AND an agent identity is set (the
  // wake target; without it the watcher would hold a channel that matches no
  // wake, a hollow reachability proof). A configured agent with watch off runs
  // context-only: the tools work, nothing is pushed. The extension's
  // child-process tests run without an agent and so never start a watcher
  // (their short-lived processes must exit cleanly).
  if (cfg.agent && cfg.watch) {
    // Diagnostic sink (LIA-979): the watcher's decisions (enqueue/skip/
    // deliver/fail/cursor) append as JSON lines to
    // <stateDir>/watcher-debug.log. The pi half previously had NO debug
    // sink (the OpenCode plugin wires one; pi did not), so skip/deliver
    // decisions were invisible — the LIA-978 wake diagnosis had no pi-side
    // log to read. Best-effort: a debug write must never break the
    // watcher, and the log is capped (rotate at ~2 MB) so a long-lived
    // process cannot grow it without bound.
    const stateDir = stateDirFor(undefined, cfg.url);
    const debugLog = join(stateDir, "watcher-debug.log");
    // The receipts half (LIA-990): every watcher decision appends to a local
    // jsonl buffer (receipts.ts); the board side is the DAILY DIGEST — one
    // comment per agent per UTC day on the receipts row (config:
    // receipts_row / LIAISELY_RECEIPTS_ROW), headed by the attention summary.
    // Unset row → the buffer still fills, nothing posts (fail-safe: an
    // unknown row key never posts to a guessed row).
    const receiptsRow = cfg.receiptsRow;
    const build = buildIdFor(dirname(fileURLToPath(import.meta.url)));
    const watcher = createWatcher({
      url: cfg.url,
      token: cfg.token,
      agent: cfg.agent,
      boards: cfg.boards,
      // The self-maintaining watch list: re-resolve the boards from
      // the same source (env + LIAISELY_CONFIG) on a timer, so a boards-list
      // edit reaches a live watcher within one cycle — no pi reload needed.
      // resolveConfig is fail-closed; the watcher's reconcile keeps the current
      // feeds untouched on any re-read error.
      reReadBoards: () => resolveConfig().boards,
      wakeFilter: cfg.wakeFilter,
      build,
      receiptSink: (r) => {
        appendReceipt(stateDir, r);
        // DOC-3 §6: a failed verdict lands on the TARGET row's own thread
        // (the row the episode names) so the target can retry without a
        // human. Best-effort — the buffer holds the receipt regardless and
        // the digest counts it; an unfetchable/unpostable row never breaks
        // the wake chain. The episode key is `<agent>|<row-key>`.
        if (r.verdict === "failed") {
          const rowKey = r.episode.split("|")[1];
          if (rowKey) {
            void (async () => {
              try {
                // The receipt names the board (LIA-1243): the failure comment
                // lands on the TARGET row's own board, not the tool-face default.
                const board = r.board ?? (await getBoard());
                await call(
                  cfg,
                  "POST",
                  boardPath(board) + `/tasks/${encodeURIComponent(rowKey)}/comments`,
                  {
                    body:
                      `**wake-delivery-failed** — seq ${r.seq} · ${r.reason ?? "unknown error"} · ` +
                      `episode ${r.episode} · build ${r.build}. The watcher could not inject this wake; ` +
                      `the target can retry from this thread (the receipt is in the buffer + the daily digest).`,
                  },
                );
              } catch {
                /* best-effort: the buffer + digest still carry the failure */
              }
            })();
          }
        }
      },
      startSink: (r) => {
        appendReceipt(stateDir, r);
        if (receiptsRow) {
          // The start receipt posts immediately (it is the runtime
          // attestation — "which build is live NOW" — not a digest line).
          void (async () => {
            try {
              const board = await getBoard();
              await call(
                cfg,
                "POST",
                boardPath(board) + `/tasks/${encodeURIComponent(receiptsRow)}/comments`,
                {
                  body:
                    `**Watcher start — ${r.agent}**\n\n` +
                    `instance ${r.instance} (pid ${r.pid}) · wake_filter=${r.wakeFilter} · boards ${(r.boards ?? []).join(", ") || "-"} · build ${r.build} · at ${r.at}`,
                },
              );
            } catch {
              /* best-effort: the buffer holds the start receipt regardless */
            }
          })();
        }
      },
      debug: (entry) => {
        try {
          mkdirSync(stateDir, { recursive: true });
          try {
            if (statSync(debugLog).size > 2 * 1024 * 1024) {
              renameSync(debugLog, debugLog + ".1"); // rotate: keep one generation
            }
          } catch {
            // no file yet (or stat failed) — nothing to rotate
          }
          appendFileSync(debugLog, JSON.stringify(entry) + "\n");
        } catch {
          // diagnostic-only: never let a debug write break the watcher
        }
      },
      deliver: (briefing) => {
        pi.sendUserMessage(renderWake(briefing), { deliverAs: "followUp" });
      },
    });
    watcher.start();

    // The daily digest (LIA-990): the LEADER compiles the previous UTC day's
    // receipts and posts ONE comment on the receipts row (a follower posts
    // nothing — one digest per agent-day, not per instance), gated by a
    // persisted day marker so a restart never re-posts a day AND an atomic
    // per-day claim (O_EXCL, PR #20 precedent via LIA-999) so a leadership
    // handover mid-window cannot double-post; a failed post releases the
    // claim (the retry semantics). Empty days are
    // silence, not an outage: a digest posts only when the day holds
    // receipts (the row stays readable; missing digests AND missing start
    // receipts are themselves the outage signal). Attestations (the third
    // hop) are folded in from the row's own comments — the row is the
    // truth, the digest a compiled view; an attestation posted after the
    // digest stays visible as a comment (append-only law). The flow lives
    // in receipts.ts (runDailyDigest) so the race laws are testable.
    if (receiptsRow) {
      const postDigest = async (): Promise<void> => {
        const yest = new Date(Date.now() - 24 * 3600 * 1000).toISOString().slice(0, 10);
        const board = await getBoard();
        const rowPath = `${boardPath(board)}/tasks/${encodeURIComponent(receiptsRow)}/comments`;
        await runDailyDigest({
          stateDir,
          row: receiptsRow,
          agent: cfg.agent ?? "?",
          day: yest,
          isLeader: () => watcher.isLeader(),
          fetchRowComments: async () => {
            const data = (await call(cfg, "GET", rowPath, undefined)) as
              { comments?: Array<{ body?: string }>; items?: Array<{ body?: string }> };
            return data.comments ?? data.items ?? [];
          },
          postDigest: async (body) => {
            await call(cfg, "POST", rowPath, { body });
          },
        });
      };
      setInterval(() => {
        void postDigest().catch(() => {
          /* best-effort: the next tick retries (the claim released, the marker unset) */
        });
      }, 10 * 60 * 1000);
    }
    console.error(
      `[liaisely] watcher: ON — holding the long-poll on board${cfg.boards.length === 1 ? "" : "s"} ${cfg.boards.join(", ") || "(none — global feed)"}; wakes for this agent are injected into the session` +
        (cfg.wakeFilter === "mention" ? ` (wake_filter=mention: only mention-triggered wakes inject; the rest are counted and pull-visible)` : ""),
    );

    // Resident watcher lifecycle (LIA-981): pi emits session_shutdown
    // BEFORE loading the replacement extension runtime — /reload, session
    // switches, and exit all route through it. A watcher that is not
    // stopped there survives the reload holding its old closure AND the
    // fan-out lock: the replacement watcher starts as a follower behind
    // the old leader, and the code update silently does not apply (the
    // 2026-12-14 lesson: a reload was believed to have applied PR #8 while
    // the old-code leader kept polling). Stopping here releases the lock
    // for an immediate handover (the lock's own law: "a graceful stop
    // releases it for an immediate handover") — the replacement watcher
    // acquires it and leads with the new code. The start fingerprint in
    // the debug log is the proof surface: a fresh `start` entry with a new
    // instance means the replacement is live.
    pi.on("session_shutdown", async () => {
      await watcher.stop();
    });

    // The per-turn backstop (LIA-978 decisions #2 + #5): the pi half's
    // "context hook" — a before_agent_start handler that surfaces the two
    // things the push path deliberately withholds from the session:
    //   1. the wake-filter suppression count (a filtered wake is not lost:
    //      the count names what the pull-side backstop — attention /
    //      event_wait — still carries; drained per turn, so the count is
    //      "since your last turn", not a running total);
    //   2. the elected poller's identity (the fan-out law means wakes land
    //      in ONE session per state dir; the 2026-12-14 lesson: the
    //      operator watched a follower in the TUI while the leader received
    //      every wake. Announced once per session, re-announced on change —
    //      a leader handover updates the line instead of spamming it).
    // Announce-only-when-there-is-something: an idle watcher with the
    // filter off injects NOTHING (no transcript noise, no prompt churn).
    let lastPollerLine = "";
    pi.on("before_agent_start", async () => {
      const lines: string[] = [];
      const sup = watcher.drainSuppressed();
      if (sup.count > 0) {
        const shown = sup.keys.slice(0, 5).join(", ");
        const more = sup.count > 5 ? `, +${sup.count - 5} more` : "";
        lines.push(
          `[liaisely] wake_filter=mention: ${sup.count} non-mention wake(s) suppressed since your last turn (${shown}${more}) — pull-visible via liaisely_attention / event_wait.`,
        );
      }
      const mine = watcher.isLeader();
      const owner = readLockOwner(stateDir);
      const pollerLine = mine
        ? "[liaisely] this session holds the watcher lock — wakes land here."
        : owner?.instance
          ? `[liaisely] elected poller: instance ${owner.instance}${typeof owner.pid === "number" ? ` (pid ${owner.pid})` : ""} — wakes land there; this session is a follower (pull-side backstop: liaisely_attention).`
          : "[liaisely] watcher running but no poller lock owner file — wakes may be undelivered; check the state dir.";
      if (pollerLine !== lastPollerLine) {
        lastPollerLine = pollerLine;
        lines.push(pollerLine);
      }
      if (lines.length === 0) return;
      return { message: { customType: "liaisely-context", content: lines.join("\n"), display: true } };
    });
  } else if (cfg.agent) {
    console.error("[liaisely] watcher: off (opt-in) — set LIAISELY_WATCH=1 (or watch:true in LIAISELY_CONFIG) to receive push wakes; running context-only");
  }
}
