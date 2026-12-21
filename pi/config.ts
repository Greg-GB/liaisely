import { readFileSync } from "node:fs";

export interface LiaiselyConfig {
  /** Board server base URL, trailing slashes stripped. */
  url: string;
  /**
   * The boards the watcher holds (LIA-1243): one feed per board, each with
   * its own cursor and channel, under one leader lock. Resolved from
   * LIAISELY_BOARDS (comma-separated) > the file's `boards` array > the
   * legacy single `board` > empty (the legacy no-board shape).
   */
  boards: string[];
  /** Default board for the tool face. Optional: auto-resolved when the server holds exactly one board. */
  board?: string;
  /** Agent identity. Optional: scopes the actor on attention/summary reads. */
  agent?: string;
  /** The personal (locked-identity) bearer token. */
  token: string;
  /** Opt-in: run the resident watcher (push wakes). Default OFF — the watcher
   *  holds a long-poll and injects into the live session, so it starts only on
   *  an explicit watch:true (config) or a truthy LIAISELY_WATCH. */
  watch: boolean;
  /** Opt-in wake filter (LIA-978): "mention" injects ONLY wakes whose trigger
   *  event is a mention on a REAL comment (reason.kind === "mentioned" AND
   *  reason.data.comment_id > 0 — the engine's comment-mention shape);
   *  CARRIER mentions (comment_id 0 — review assignment / reviewer re-pick)
   *  and every other wake rung (claim/move, review moves, terminal facts,
   *  PR verdicts, fallback) are suppressed at the session boundary — NOT
   *  lost: suppressed wakes stay pull-visible (attention window,
   *  event_wait, the per-turn count in the context hook). Default "off":
   *  every delivered wake injects (the historical behavior). An
   *  UNRECOGNIZED value never suppresses — it warns and resolves to "off"
   *  (the fail-safe direction: an ambiguous filter must not silently
   *  swallow wakes). */
  wakeFilter: WakeFilterMode;
  /** The receipts row (LIA-990): the standing row the wake-chain receipts
   *  digest posts to (one comment per agent per UTC day, headed by the
   *  attention summary). Unset → receipts stay local (the jsonl buffer
   *  still fills; nothing posts) — the fail-safe direction: an unknown
   *  row key never posts to a guessed row. */
  receiptsRow?: string;
}

/** The wake filter modes (LIA-978). "off" = inject every delivered wake
 *  (historical); "mention" = inject only mention-triggered wakes. */
export type WakeFilterMode = "off" | "mention";

/** Shape of the optional JSON config file (LIAISELY_CONFIG). */
export interface ConfigSource {
  url?: string;
  /** The watcher's watch list (LIA-1243): an array of board keys. Validated strictly — a non-array or a non-string entry is a fail-closed config error. */
  boards?: unknown;
  /** Legacy single board (the tool-face default, and the watcher's board when `boards` is absent). */
  board?: string;
  agent?: string;
  /** Token value inline. */
  token?: string;
  /** Path to a file containing the token (the recommended secret home). */
  tokenFile?: string;
  /** Opt-in the resident watcher (see LiaiselyConfig.watch). */
  watch?: boolean;
  /** Opt-in wake filter (see LiaiselyConfig.wakeFilter): "mention" or "off". */
  wake_filter?: string;
  /** The receipts row (see LiaiselyConfig.receiptsRow): the standing row's key. */
  receipts_row?: string;
}

/**
 * Parse the LIAISELY_WATCH env value into a decision. Recognized truthy:
 * 1/true/on/yes; recognized falsy: 0/false/off/no (case-insensitive). Unset or
 * unrecognized returns undefined — "no decision from the env," so the config
 * file's `watch` (or the off default) decides. Fail-closed: the watcher never
 * starts on an ambiguous value.
 */
export function parseWatchFlag(v: string | undefined): boolean | undefined {
  const s = (v || "").trim().toLowerCase();
  if (!s) return undefined;
  if (s === "1" || s === "true" || s === "on" || s === "yes") return true;
  if (s === "0" || s === "false" || s === "off" || s === "no") return false;
  return undefined;
}

/**
 * Parse a wake_filter value (LIA-978) into a mode decision. Recognized:
 * "mention"/"mentions" → "mention"; "off"/"none"/"0"/"false" → "off".
 * Unset/empty or UNRECOGNIZED returns undefined — "no decision from this
 * source" (the same shape as parseWatchFlag), so the caller can fall
 * through to the next source and, on a non-empty unrecognized value, WARN.
 * The fail-safe polarity: an ambiguous value must never silently suppress
 * wakes — the final fallback is "off" (inject everything, the historical
 * behavior). This is the opposite ambiguity direction from the watch flag
 * (there, ambiguous never STARTS the watcher; here, ambiguous never STOPS
 * the wakes).
 */
export function parseWakeFilter(v: string | undefined): WakeFilterMode | undefined {
  // typeof guard: a non-string value in the JSON config (e.g. `true`) is
  // UNRECOGNIZED, not a crash — the caller warns and resolves "off" (the
  // fail-safe direction). `(v || "").trim()` would throw on a boolean.
  const s = typeof v === "string" ? v.trim().toLowerCase() : "";
  if (!s) return undefined;
  if (s === "mention" || s === "mentions") return "mention";
  if (s === "off" || s === "none" || s === "0" || s === "false") return "off";
  return undefined; // unrecognized — caller warns, resolves to "off"
}

/**
 * Resolve the board client config from environment variables and an optional
 * JSON config file. There are NO defaults anywhere: every value must come
 * from the environment (`LIAISELY_*`) or the config file (`LIAISELY_CONFIG`),
 * and a missing value is a fail-closed error that names the key.
 *
 * Precedence, per key: environment variable > config file.
 *
 *   LIAISELY_URL         board server base URL (required)
 *   LIAISELY_TOKEN       token value
 *   LIAISELY_TOKEN_FILE  path to a file containing the token
 *   LIAISELY_BOARDS      the watcher's watch list (LIA-1243): comma-separated
 *                        board keys (e.g. "liaisely,cursus"). Fail-closed on
 *                        an empty entry.
 *   LIAISELY_BOARD       default board key (optional; single-board servers auto-resolve)
 *   LIAISELY_AGENT       agent identity (optional)
 *   LIAISELY_WATCH       opt-in the resident watcher: "1"/"true"/"on"/"yes"
 *                        (default OFF — the watcher holds a long-poll and
 *                        injects into your live session; it must be asked for)
 *   LIAISELY_WAKE_FILTER opt-in wake filter (LIA-978): "mention" injects only
 *                        wakes triggered by a mention on a real comment
 *                        (comment_id > 0; carrier mentions — review
 *                        assignment — are suppressed); unset/"off" injects
 *                        every delivered wake. An unrecognized value warns
 *                        and degrades to "off" (never silently suppresses).
 *   LIAISELY_CONFIG      path to a JSON file: {url, boards, board, agent, token, tokenFile, watch, wake_filter}
 *
 * `readText` is injectable so the resolver is unit-testable without a disk.
 */
export function resolveConfig(
  env: Record<string, string | undefined> = process.env,
  readText: (path: string) => string = (p) => readFileSync(p, "utf8"),
): LiaiselyConfig {
  let file: ConfigSource = {};
  const fileSource = (env.LIAISELY_CONFIG || "").trim();
  if (fileSource) {
    try {
      file = JSON.parse(readText(fileSource)) as ConfigSource;
    } catch (err) {
      throw new Error(
        `LIAISELY_CONFIG (${fileSource}) is not valid JSON: ${(err as Error).message}`,
      );
    }
  }

  const pick = (e: string | undefined, f?: string): string | undefined => {
    const a = (e || "").trim();
    if (a) return a;
    const b = (f || "").trim();
    return b || undefined;
  };

  const url = pick(env.LIAISELY_URL, file.url);
  if (!url) {
    throw new Error(
      "LIAISELY_URL is not set — set the env var (or `url` in the LIAISELY_CONFIG file) " +
        "to the board server base URL, e.g. http://<board-host>:8790.",
    );
  }

  let token = pick(env.LIAISELY_TOKEN, file.token);
  const tokenFile = pick(env.LIAISELY_TOKEN_FILE, file.tokenFile);
  if (!token && tokenFile) {
    try {
      const t = readText(tokenFile).trim();
      if (t) token = t;
    } catch {
      throw new Error(
        `LIAISELY_TOKEN_FILE (${tokenFile}) is not readable — write the personal token there, or set LIAISELY_TOKEN.`,
      );
    }
  }
  if (!token) {
    throw new Error(
      "No board token — set LIAISELY_TOKEN, or LIAISELY_TOKEN_FILE to a file containing the " +
        "personal token (or `token` / `tokenFile` in the LIAISELY_CONFIG file).",
    );
  }

  // watch: opt-in, off by default. Precedence matches the other keys — the env
  // var wins when it carries a decision; else the config file's `watch`; else
  // off. The watcher injects into the live session, so an absent or ambiguous
  // value never starts it.
  const watchEnv = parseWatchFlag(env.LIAISELY_WATCH);
  const watch = watchEnv !== undefined ? watchEnv : file.watch === true;

  // wake_filter (LIA-978): opt-in, "off" by default. Same precedence as the
  // other keys (env wins when it carries a decision; else the config file's
  // `wake_filter`; else "off"). Fail-SAFE polarity: an unrecognized value
  // warns (to stderr — the extension's log channel) and degrades to "off",
  // never suppresses; a filter that swallows wakes on a typo is worse than
  // one that did not filter.
  let wakeFilter = parseWakeFilter(env.LIAISELY_WAKE_FILTER);
  if (wakeFilter === undefined) {
    wakeFilter = parseWakeFilter(file.wake_filter);
    if (wakeFilter === undefined) {
      const bad = (env.LIAISELY_WAKE_FILTER || "").trim() ? env.LIAISELY_WAKE_FILTER : file.wake_filter;
      if (bad) {
        console.error(
          `[liaisely] wake_filter "${bad}" is not recognized (expected "mention" or "off") — ignoring it, injecting every wake (the fail-safe direction).`,
        );
      }
      wakeFilter = "off";
    }
  }

  // boards (LIA-1243): the watcher's watch list. Precedence: LIAISELY_BOARDS
  // (comma-separated) > the file's `boards` array > the legacy single board
  // (LIAISELY_BOARD > file.board) > empty (the legacy no-board shape). The
  // tool face keeps using `board` as its default (unchanged). Fail-closed on
  // garbage: an empty entry, a non-string entry, or a non-array `boards` is
  // a config error naming the key — an ambiguous watch list must never
  // silently under-watch.
  const parseBoardsCsv = (raw: string): string[] => {
    const out: string[] = [];
    for (const part of raw.split(",")) {
      const t = part.trim();
      if (!t) {
        throw new Error(
          "LIAISELY_BOARDS has an empty board entry — fix the list (no empty commas, no trailing comma).",
        );
      }
      if (!out.includes(t)) out.push(t);
    }
    return out;
  };
  let boards: string[] | undefined;
  const boardsEnv = (env.LIAISELY_BOARDS || "").trim();
  if (boardsEnv) {
    boards = parseBoardsCsv(boardsEnv);
  } else if (file.boards !== undefined) {
    if (!Array.isArray(file.boards)) {
      throw new Error(
        "`boards` in the LIAISELY_CONFIG file must be an array of board keys — use `board` for a single board.",
      );
    }
    const out: string[] = [];
    for (const b of file.boards as unknown[]) {
      if (typeof b !== "string" || !b.trim()) {
        throw new Error(
          "`boards` in the LIAISELY_CONFIG file must be an array of non-empty board key strings.",
        );
      }
      const t = (b as string).trim();
      if (!out.includes(t)) out.push(t);
    }
    if (!out.length) {
      throw new Error(
        "`boards` in the LIAISELY_CONFIG file is empty — use `board` for a single board, or drop the key.",
      );
    }
    boards = out;
  }
  const board = pick(env.LIAISELY_BOARD, file.board);
  if (!boards) boards = board ? [board] : [];

  return {
    url: url.replace(/\/+$/, ""),
    boards,
    board,
    agent: pick(env.LIAISELY_AGENT, file.agent),
    token,
    watch,
    wakeFilter,
    receiptsRow: pick(env.LIAISELY_RECEIPTS_ROW, file.receipts_row),
  };
}
