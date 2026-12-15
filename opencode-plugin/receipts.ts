/**
 * liaisely — the wake-chain receipts (DOC-3, settled v1 — LIA-990).
 *
 * The contract in one paragraph: the watcher records every wake-chain
 * decision as a compact single-line JSON receipt (§1) with a CLOSED verdict
 * vocabulary (§2: delivered | skipped-stamped | skipped-same-turn |
 * suppressed-filter | failed); the build identity (§4) ends the
 * "which build was running at the event time" archaeology class in one
 * read; the carrier (§5) is a standing receipts row — start receipts and
 * surfacing attestations post IMMEDIATELY as their own comments, decision
 * receipts buffer (a jsonl file in the state dir) and ride ONE daily
 * digest per agent per UTC day, headed by the attention summary; a failed
 * verdict names a landing spot (§6) — a comment on the target row's own
 * thread, so the target can retry without a human.
 *
 * The carrier law: receipts carry NO secrets, tokens, or credential
 * material — ever (§10). The digest is convention, not an engine retention
 * promise. Adapters do not invent fields or verdict values; a new value is
 * a contract revision (DOC-3 + a note on LIA-990).
 *
 * This module is framework-agnostic and fully injectable (fetch, now,
 * stateDir) so the suite drives it with no network: the posting is
 * best-effort by the watcher's outage discipline — a receipt fault costs
 * the receipt, never the watcher (the two-line contract stands).
 */

import { appendFileSync, closeSync, mkdirSync, openSync, readFileSync, readdirSync, statSync, unlinkSync, writeFileSync } from "node:fs";
import { dirname, isAbsolute, join } from "node:path";
import { fileURLToPath } from "node:url";

// --- the contract shapes (DOC-3 §1–§4) --------------------------------------

/** The CLOSED verdict vocabulary (§2 — five values; no adapter invents one). */
export type ReceiptVerdict =
  | "delivered"
  | "skipped-stamped"
  | "skipped-same-turn"
  | "suppressed-filter"
  | "failed";

/** The session-side surfacing values (§3 — attested by the session, folded by the digest). */
export type ReceiptSurfacing = "unknown" | "confirmed" | "recovered-by-pull" | "not-reached";

/**
 * One episode decision (§1). Field order is the contract's field order:
 * receipt, episode, seq, verdict, completed, [ageMs], session, build, at,
 * reason. `ageMs` is present for skipped-stamped only; the digest may fold
 * a `surfacing` value in (reconciled from the row's attestations — §3).
 */
export type DecisionReceipt = {
  receipt: 1;
  episode: string;
  seq: number;
  verdict: ReceiptVerdict;
  completed: boolean;
  ageMs?: number;
  session: string | null;
  build: string;
  at: string;
  reason: string;
  surfacing?: ReceiptSurfacing;
};

/** The start receipt (§4): one per agent per watcher start, posted immediately. */
export type StartReceipt = {
  receipt: 1;
  kind: "start";
  agent: string;
  instance: string;
  pid: number;
  wakeFilter: string;
  build: string;
  board: string;
  at: string;
};

/** A parsed receipt line from a comment body (§3/§4 — start and surfacing kinds). */
export type ParsedReceipt = {
  receipt?: unknown;
  kind?: string;
  agent?: string;
  episode?: string;
  seq?: unknown;
  build?: string;
  at?: string;
  surfacing?: string;
  [k: string]: unknown;
};

// --- pure helpers (unit-tested) ----------------------------------------------

/** The UTC day key of a timestamp (the digest's day marker — §5: per UTC day). */
export function utcDay(ms: number): string {
  return new Date(ms).toISOString().slice(0, 10);
}

/**
 * The attention summary line (§5, as amended at sign-off — comment 1554):
 * the verdict group, then the surfacing and build-skew counts. The
 * `/ P suppressed` segment appears ONLY when P is non-zero: suppressed-
 * filter is a real verdict class and its count is operationally useful — a
 * suppression spike is signal (mentions stopped arriving, or the filter
 * misfired) — but a permanent zero segment is noise.
 */
export function attentionSummary(counts: {
  delivered: number;
  skipped: number;
  failed: number;
  suppressed: number;
  surfacingUnknowns: number;
  buildSkew: number;
}): string {
  const verdicts = [`${counts.delivered} delivered`, `${counts.skipped} skipped`, `${counts.failed} failed`];
  if (counts.suppressed > 0) verdicts.push(`${counts.suppressed} suppressed`);
  return `${verdicts.join(" / ")} · surfacing-unknowns: ${counts.surfacingUnknowns} · build-skew episodes: ${counts.buildSkew}`;
}

/** The verdict-group counts for a set of decision receipts (§5). */
export function verdictCounts(receipts: DecisionReceipt[]): {
  delivered: number;
  skipped: number;
  failed: number;
  suppressed: number;
} {
  const out = { delivered: 0, skipped: 0, failed: 0, suppressed: 0 };
  for (const r of receipts) {
    if (r.verdict === "delivered") out.delivered++;
    else if (r.verdict === "failed") out.failed++;
    else if (r.verdict === "suppressed-filter") out.suppressed++;
    else out.skipped++; // skipped-stamped | skipped-same-turn
  }
  return out;
}

/** Parse the receipt objects out of a comment body (fences and prose skip). */
export function parseReceiptLines(body: string): ParsedReceipt[] {
  const out: ParsedReceipt[] = [];
  let fenced = false;
  for (const line of (body ?? "").split("\n")) {
    const t = line.trim();
    // A fenced block is a quotation, not a live receipt (§5 — the fold
    // reads the row's comments; a receipt quoted in prose must not fold).
    if (t.startsWith("```")) {
      fenced = !fenced;
      continue;
    }
    if (fenced || !t.startsWith("{")) continue;
    try {
      const o = JSON.parse(t) as Record<string, unknown>;
      if (o && o["receipt"] === 1) out.push(o as ParsedReceipt);
    } catch {
      /* not a receipt line — prose, a fence, or a torn write */
    }
  }
  return out;
}

// The digest body cap: the board's comment body maxLength is 65536 (§5 —
// the digest is ONE comment). The reserve keeps the header, the summary,
// and the overflow note inside the cap even at the line budget.
const DIGEST_BODY_CAP = 60_000;

/**
 * Render the daily digest body (§5): header, the attention summary, then
 * the agent's receipts in seq order, one compact JSON line each — the
 * surfacing attestations folded in (the LATEST value per (episode, seq)
 * from the row's comments, §3). The overflow law: a digest too large for
 * one comment body lists the most recent receipts that fit and reports the
 * remainder — the overflow rides the NEXT digest (the buffer is not lost;
 * the row is the queryable surface, the digest the reading surface).
 *
 * ``listedReceipts`` are the receipt objects behind ``listed`` — the
 * digest clear subtracts exactly these keys and nothing else (the
 * truncation race, closed: an in-window append is NOT listed, so it
 * survives the clear).
 */
export function renderDigest(opts: {
  agent: string;
  day: string;
  receipts: DecisionReceipt[];
  surfacing: Map<string, { surfacing: ReceiptSurfacing; at?: string }>;
  latestStartBuild: string | null;
}): { body: string; listed: number; listedReceipts: DecisionReceipt[]; overflow: DecisionReceipt[] } {
  const { agent, day, surfacing, latestStartBuild } = opts;
  // Seq order (the contract's listing order).
  const sorted = [...opts.receipts].sort((a, b) => a.seq - b.seq);
  // The reconciled lines: the attestation (when the row carries one) rides
  // the receipt; without one the receipt stands as decided (surfacing
  // unknown — §3's default).
  const reconciled = sorted.map((r) => {
    const att = surfacing.get(`${r.episode}|${r.seq}`);
    return att ? { ...r, surfacing: att.surfacing } : r;
  });
  const counts = verdictCounts(reconciled);
  const surfacingUnknowns = reconciled.filter((r) => !r.surfacing || r.surfacing === "unknown").length;
  const buildSkew = latestStartBuild ? reconciled.filter((r) => r.build !== latestStartBuild).length : 0;
  const summary = attentionSummary({ ...counts, surfacingUnknowns, buildSkew });
  const header = `**Receipt digest — ${agent} · ${day}** (receipt schema 1, DOC-3 settled v1)`;
  const base = `${header}\n\n${summary}\n`;
  // The overflow law, measured: reserve the overflow note's room, then list
  // receipts until the next line would breach the cap.
  let listed = 0;
  let used = base.length;
  let firstOverflow = -1;
  for (let i = 0; i < reconciled.length; i++) {
    const line = JSON.stringify(reconciled[i]);
    if (used + line.length + 1 > DIGEST_BODY_CAP - 220) {
      firstOverflow = i;
      break;
    }
    used += line.length + 1;
    listed++;
  }
  const overflow = firstOverflow === -1 ? [] : reconciled.slice(firstOverflow);
  const listedReceipts = reconciled.slice(0, listed);
  let body = base;
  if (listed) body += "\n" + listedReceipts.map((r) => JSON.stringify(r)).join("\n") + "\n";
  if (overflow.length) {
    body += `\n… ${overflow.length} more receipt(s) buffered — they ride the next digest (the overflow law, DOC-3 §5).\n`;
  }
  return { body, listed, listedReceipts, overflow };
}

/**
 * The build identity resolver (§4): `<adapter>@<version>[+<vcs>]`, `+dev`
 * when the build carries no VCS stamp (the Go binary's own law). The
 * version is the nearest package.json walking up from `baseDir` (default:
 * this module's directory — the plugin's own); the VCS stamp is the HEAD
 * sha of the repository that contains the nearest `.git` (a directory, or
 * a worktree pointer file), loose ref or packed-refs. Best-effort by
 * design: anything unreadable degrades to `+dev` — the identity is an
 * attestation, not a build dependency.
 */
export function resolveBuildId(adapter: string, baseDir?: string): string {
  let dir = baseDir;
  if (!dir) {
    try {
      dir = dirname(fileURLToPath(import.meta.url));
    } catch {
      dir = process.cwd();
    }
  }
  let version = "";
  let repoRoot = "";
  let cur = dir;
  for (let i = 0; i < 8; i++) {
    if (!version) {
      try {
        const v = JSON.parse(readFileSync(join(cur, "package.json"), "utf8")).version;
        if (typeof v === "string" && v) version = v;
      } catch {
        /* no package.json here — keep walking */
      }
    }
    if (!repoRoot) {
      try {
        statSync(join(cur, ".git"));
        repoRoot = cur;
      } catch {
        /* not the repo root — keep walking */
      }
    }
    if (version && repoRoot) break;
    const parent = dirname(cur);
    if (parent === cur) break;
    cur = parent;
  }
  const vcs = repoRoot ? vcsStamp(repoRoot) : "";
  return `${adapter}@${version || "0.0.0"}${vcs ? "+" + vcs : "+dev"}`;
}

/** The HEAD sha (12 chars) of the repo at `root`, or "" when unreadable. */
function vcsStamp(root: string): string {
  const gitPath = join(root, ".git");
  let gitdir = gitPath;
  try {
    if (statSync(gitPath).isFile()) {
      // A worktree (or submodule) pointer: "gitdir: <path>".
      const m = /^gitdir:\s*(.+)$/m.exec(readFileSync(gitPath, "utf8"));
      if (!m) return "";
      gitdir = isAbsolute(m[1]) ? m[1] : join(root, m[1].trim());
    }
  } catch {
    return "";
  }
  let head = "";
  try {
    head = readFileSync(join(gitdir, "HEAD"), "utf8").trim();
  } catch {
    return "";
  }
  const ref = /^ref:\s*(.+)$/.exec(head);
  if (!ref) return head ? head.slice(0, 12) : ""; // detached: HEAD carries the sha
  try {
    return readFileSync(join(gitdir, ref[1].trim()), "utf8").trim().slice(0, 12);
  } catch {
    /* loose ref gone (packed or pruned) — packed-refs */
  }
  try {
    const packed = readFileSync(join(gitdir, "packed-refs"), "utf8");
    for (const line of packed.split("\n")) {
      const parts = line.trim().split(/\s+/);
      if (parts.length === 2 && parts[1] === ref[1].trim()) return parts[0].slice(0, 12);
    }
  } catch {
    /* no packed-refs — no stamp */
  }
  return "";
}

/**
 * The buffered decision receipts (the file's own words; torn lines skip —
 * a crash mid-append costs the line, never the buffer). Exported: the kit
 * (LIA-991) reads the same shape off the host, and the suite pins it.
 */
export function readReceiptBuffer(stateDir: string): DecisionReceipt[] {
  try {
    const text = readFileSync(join(stateDir, BUFFER_FILE), "utf8");
    const out: DecisionReceipt[] = [];
    for (const line of text.split("\n")) {
      const t = line.trim();
      if (!t) continue;
      try {
        const o = JSON.parse(t) as DecisionReceipt;
        if (o && o.receipt === 1 && typeof o.episode === "string" && typeof o.seq === "number") out.push(o);
      } catch {
        /* a torn line (a crash mid-append) costs the line, never the buffer */
      }
    }
    return out;
  } catch {
    return []; // no buffer file yet (or unreadable) — a fresh dir
  }
}

/** The digest's day marker (the §5 once-per-UTC-day gate), or null. */
export function readReceiptsMarker(stateDir: string): string | null {
  try {
    const o = JSON.parse(readFileSync(join(stateDir, MARKER_FILE), "utf8")) as { day?: unknown };
    return typeof o.day === "string" ? o.day : null;
  } catch {
    return null;
  }
}

// --- the atomic day claim (the PR #20 precedent, ported) -------------------------

/**
 * The atomic per-day claim (the §5 once-per-day law made process-safe):
 * O_EXCL on ``receipts-digest.json.<day>``. True when this process holds
 * the day; false when another process (or an earlier tick) already holds
 * it — a state dir can be shared by more than one watcher process, so the
 * marker JSON cannot be a read-check-post gate. A claim FAULT (anything
 * but EEXIST) degrades to held — a wedged digest is worse than a possible
 * double-post, and the marker JSON + the subtractive clear still protect
 * the common path.
 */
export function claimDigestDay(dir: string, day: string): boolean {
  try {
    mkdirSync(dir, { recursive: true });
    const fd = openSync(join(dir, `${MARKER_FILE}.${day}`), "wx");
    try {
      writeFileSync(fd, day);
    } finally {
      closeSync(fd);
    }
    return true;
  } catch (err) {
    if ((err as NodeJS.ErrnoException).code === "EEXIST") return false;
    return true; // degrade: proceed without the claim (the old shape)
  }
}

/** Release the day's claim after a failed post — the retry semantics
 *  (the next tick may claim again). */
export function releaseDigestDay(dir: string, day: string): void {
  try {
    unlinkSync(join(dir, `${MARKER_FILE}.${day}`));
  } catch {
    /* never claimed (the degrade path) — nothing to release */
  }
}

/** Drop other days' claim files (best-effort — one tiny file per claimed
 *  day otherwise lingers forever). Today's claim stays. */
export function pruneDigestClaims(dir: string, day: string): void {
  try {
    for (const f of readdirSync(dir)) {
      if (f.startsWith(`${MARKER_FILE}.`) && f !== `${MARKER_FILE}.${day}`) {
        try {
          unlinkSync(join(dir, f));
        } catch {
          /* best-effort */
        }
      }
    }
  } catch {
    /* best-effort */
  }
}

// --- the sink (the carrier mechanics; posting is best-effort) ----------------

export type ReceiptSinkOptions = {
  url: string;
  token: string;
  agent: string;
  board: string;
  /** the receipts row key (the carrier, §5 — e.g. LIA-993). */
  row: string;
  /** the build identity every receipt carries (§4). */
  build: string;
  /** the watcher instance id (the start receipt's identity, §4). */
  instance: string;
  /** the wake-filter mode the start receipt attests ("mention" | "none"). */
  wakeFilter: string;
  /** the state dir: the jsonl buffer + the day marker live here. */
  stateDir: string;
  /** injectable transport (the suite stubs the board). */
  fetch: typeof fetch;
  /** injectable clock (the digest's day boundary). */
  now: () => number;
  debug: (o: Record<string, unknown>) => void;
  /** per-request abort, ms (default 10000 — the posting must never hang the loop). */
  timeoutMs?: number;
};

const BUFFER_FILE = "receipts.jsonl";
const MARKER_FILE = "receipts-digest.json";
const COMMENT_PAGES_MAX = 5; // the fold read is bounded: 5 × 200 comments

/**
 * The receipt sink. Every method is best-effort: a fault is logged and
 * swallowed — the watcher's outage discipline applies to the carrier
 * exactly as it does to the feed (a receipt must never cost a wake).
 */
export class ReceiptSink {
  private readonly opts: ReceiptSinkOptions;

  constructor(opts: ReceiptSinkOptions) {
    this.opts = opts;
  }

  private get timeoutMs(): number {
    return Math.max(1000, this.opts.timeoutMs ?? 10_000);
  }

  /** The buffered decision receipts (the file's own words; torn lines skip). */
  loadBuffer(): DecisionReceipt[] {
    return readReceiptBuffer(this.opts.stateDir);
  }

  /**
   * Buffer a decision receipt for the daily digest (§5). Appended
   * synchronously (the decision point is the receipt's moment; a restart
   * mid-day must not lose it — the buffer is the staging area, the row is
   * the carrier).
   */
  emit(r: DecisionReceipt): void {
    try {
      mkdirSync(this.opts.stateDir, { recursive: true });
      appendFileSync(join(this.opts.stateDir, BUFFER_FILE), JSON.stringify(r) + "\n");
      this.opts.debug({ receipt: "buffered", episode: r.episode, seq: r.seq, verdict: r.verdict });
    } catch (err) {
      this.opts.debug({ receipt: "buffer-failed", error: String(err) });
    }
  }

  /**
   * The start receipt (§4): one per agent per watcher start, posted
   * IMMEDIATELY as its own comment — never digest-batched (the kit reads
   * it between digests: the "live at event time" property).
   */
  emitStart(): void {
    const r: StartReceipt = {
      receipt: 1,
      kind: "start",
      agent: this.opts.agent,
      instance: this.opts.instance,
      pid: process.pid,
      wakeFilter: this.opts.wakeFilter,
      build: this.opts.build,
      board: this.opts.board,
      at: new Date(this.opts.now()).toISOString(),
    };
    void this.postComment(this.opts.row, JSON.stringify(r)).then((ok) => {
      this.opts.debug({ receipt: ok ? "start-posted" : "start-post-failed", build: r.build, instance: r.instance });
    });
  }

  /**
   * The failed landing spot (§6): a comment on the TARGET ROW's own thread
   * — the seq, the error class, one line — so the target can retry without
   * a human. The digest counts the failure too (§5); this is the retry
   * path made visible where the retry happens.
   */
  landingSpot(rowKey: string, episode: string, seq: number, err: unknown): void {
    if (!rowKey) return; // no row named — nowhere to land (the digest still counts it)
    const e = err as { name?: string; message?: string };
    const line =
      `[liaisely receipt] failed delivery — episode ${episode}, event seq ${seq}, ` +
      `error class ${e?.name ?? "Error"}: ${String(e?.message ?? err).slice(0, 300)} — ` +
      `the target may retry without a human (the receipt rides the daily digest, DOC-3 §6).`;
    void this.postComment(rowKey, line).then((ok) => {
      this.opts.debug({ receipt: ok ? "landed" : "landing-failed", row: rowKey, seq });
    });
  }

  /**
   * The daily digest (§5): ONE comment per agent per UTC day — leader-only
   * (the caller gates on leadership; the day CLAIM is the process-safe
   * second gate), day-marker gated (the marker file is shared through the
   * state dir, so a handover cannot double-post), buffered receipts in seq
   * order, the attention summary at the head. The fold: the row's own
   * comments carry the surfacing attestations (§3) and the start-receipt
   * sequence (§4) — both are read back and folded (the LATEST value per
   * (episode, seq); the latest start build for the build-skew count). A
   * fold fault is degraded, not fatal: the digest posts with what the
   * buffer holds.
   *
   * The ATOMIC DAY CLAIM (O_EXCL per-day file) makes the once-per-day law
   * hold across processes and restarts: a second watcher on the shared
   * state dir cannot double-post the day; a failed post RELEASES the
   * claim (the next tick retries). The buffer clear is SUBTRACTIVE: after
   * the post the buffer is re-read and ONLY the listed (episode, seq) keys
   * drop — in-window arrivals, the overflow, other agents' lines, and torn
   * lines all survive (the truncation race, closed).
   */
  async maybeDigest(isLeader: boolean): Promise<void> {
    if (!isLeader) return;
    const day = utcDay(this.opts.now());
    const marker = this.loadMarker();
    if (marker === day) return; // already digested today (the day-marker law)
    const buffered = this.loadBuffer().filter((r) => r.episode.startsWith(`${this.opts.agent}|`));
    if (!buffered.length) return; // nothing to say — the digest is not a heartbeat
    // The fold: the row's comments (start receipts + surfacing attestations).
    let latestStartBuild: string | null = null;
    let latestStartAt = "";
    const surfacing = new Map<string, { surfacing: ReceiptSurfacing; at: string }>();
    try {
      for (const rec of await this.fetchRowReceipts()) {
        if (rec.kind === "start" && rec.agent === this.opts.agent && typeof rec.build === "string" && rec.build) {
          const at = typeof rec.at === "string" ? rec.at : "";
          // The comments read back newest-first: the first-seen start
          // receipt is the latest; only a strictly newer `at` supersedes.
          if (at > latestStartAt) {
            latestStartBuild = rec.build;
            latestStartAt = at;
          }
        }
        if (
          rec.kind === "surfacing" &&
          typeof rec.episode === "string" &&
          rec.episode.startsWith(`${this.opts.agent}|`) &&
          typeof rec.seq === "number" &&
          typeof rec.surfacing === "string"
        ) {
          // The LATEST value per (episode, seq) (§3) — the read is
          // newest-first, so a strictly newer `at` supersedes; ties keep
          // the first-seen (the newer page position).
          const k = `${rec.episode}|${rec.seq}`;
          const at = typeof rec.at === "string" ? rec.at : "";
          const prev = surfacing.get(k);
          if (!prev || at > prev.at) surfacing.set(k, { surfacing: rec.surfacing as ReceiptSurfacing, at });
        }
      }
    } catch (err) {
      this.opts.debug({ receipt: "fold-failed", error: String(err) });
      // Best-effort: the digest proceeds without the fold (surfacing reads
      // unknown, build-skew reads 0 — the honest degraded shape).
    }
    const { body, listed, overflow, listedReceipts } = renderDigest({
      agent: this.opts.agent,
      day,
      receipts: buffered,
      surfacing,
      latestStartBuild,
    });
    // The claim comes AFTER the fold+render (its window is the post itself):
    // a crash between claim and post burns the day's digest (the receipts
    // ride the next one) — strictly better than the read-check-post shape,
    // which double-posts on the same crash.
    if (!claimDigestDay(this.opts.stateDir, day)) return; // another process holds the day
    const ok = await this.postComment(this.opts.row, body);
    if (!ok) {
      releaseDigestDay(this.opts.stateDir, day);
      return; // the buffer stays; the next tick retries (the claim released)
    }
    this.writeMarker(day);
    pruneDigestClaims(this.opts.stateDir, day);
    // The buffer clear — SUBTRACTIVE, never a blind truncate: the fold+post
    // window is seconds of wall time, and the watcher's decision points (or
    // a second process on the shared state dir) append receipts inside it.
    // Re-read the buffer and drop ONLY the lines the digest listed (the
    // (episode, seq) keying — the replay-safe one, §5); everything else
    // stays: the overflow (rides the next digest), the in-window arrivals
    // (ride this agent's next digest), other agents' lines (not ours to
    // clear), torn lines (cost the line, never the buffer).
    try {
      const listedKeys = new Set(listedReceipts.map((r) => `${r.episode}|${r.seq}`));
      const kept: string[] = [];
      for (const line of readFileSync(join(this.opts.stateDir, BUFFER_FILE), "utf8").split("\n")) {
        const t = line.trim();
        if (!t) continue;
        try {
          const o = JSON.parse(t) as DecisionReceipt;
          if (o && o.receipt === 1 && listedKeys.has(`${o.episode}|${o.seq}`)) continue; // listed — the row carries it
        } catch {
          /* torn — the reader skips it anyway; the line stays */
        }
        kept.push(t);
      }
      writeFileSync(join(this.opts.stateDir, BUFFER_FILE), kept.length ? kept.join("\n") + "\n" : "");
    } catch (err) {
      this.opts.debug({ receipt: "buffer-clear-failed", error: String(err) });
      // A failed clear costs at most a re-list in the next digest — the
      // (episode, seq) keying is replay-safe (§5).
    }
    this.opts.debug({ receipt: "digest-posted", day, listed, overflow: overflow.length });
  }

  private loadMarker(): string | null {
    return readReceiptsMarker(this.opts.stateDir);
  }

  private writeMarker(day: string): void {
    try {
      mkdirSync(this.opts.stateDir, { recursive: true });
      writeFileSync(join(this.opts.stateDir, MARKER_FILE), JSON.stringify({ day }));
    } catch (err) {
      this.opts.debug({ receipt: "marker-failed", error: String(err) });
    }
  }

  /** The row's comments, parsed to receipt objects (bounded pages). */
  private async fetchRowReceipts(): Promise<ParsedReceipt[]> {
    const out: ParsedReceipt[] = [];
    let cursor = "";
    for (let page = 0; page < COMMENT_PAGES_MAX; page++) {
      const qs = `limit=200${cursor ? `&cursor=${encodeURIComponent(cursor)}` : ""}`;
      const res = await this.request(
        "GET",
        `/api/v1/boards/${encodeURIComponent(this.opts.board)}/tasks/${encodeURIComponent(this.opts.row)}/comments?${qs}`,
      );
      if (!res) break;
      const body = (await res.json().catch(() => null)) as { items?: Array<{ body?: string }>; next_cursor?: string } | null;
      if (!body || !Array.isArray(body.items)) break;
      for (const c of body.items) out.push(...parseReceiptLines(c.body ?? ""));
      const next = body.next_cursor;
      if (!next || typeof next !== "string") break;
      cursor = next;
    }
    return out;
  }

  /** POST one comment to the receipts row (or a named row — §6). */
  private async postComment(rowKey: string, body: string): Promise<boolean> {
    const res = await this.request(
      "POST",
      `/api/v1/boards/${encodeURIComponent(this.opts.board)}/tasks/${encodeURIComponent(rowKey)}/comments`,
      { body: JSON.stringify({ body }) },
    );
    return !!res && res.ok;
  }

  private async request(method: string, path: string, init?: { body?: string }): Promise<Response | null> {
    try {
      const headers: Record<string, string> = {
        Authorization: "Bearer " + this.opts.token,
        "Content-Type": "application/json",
      };
      if (this.opts.agent) headers["X-Agent"] = this.opts.agent;
      return await this.opts.fetch(this.opts.url + path, {
        method,
        headers,
        body: init?.body,
        signal: AbortSignal.timeout(this.timeoutMs),
      });
    } catch (err) {
      this.opts.debug({ receipt: "request-failed", method, error: String(err) });
      return null;
    }
  }
}
