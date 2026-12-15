/**
 * receipts.ts — the wake-chain receipt buffer + daily digest compiler
 * (LIA-990, the receipts half of the wake-chain observability row).
 *
 * The watcher EMITS receipt records (watcher.ts); this module is the pi
 * half's SINK side:
 *
 *   1. the local buffer — every record (per-episode receipts + start
 *      receipts) appends as one JSON line to <stateDir>/receipts.jsonl
 *      (rotated at ~1 MB, torn lines tolerated on read). The buffer is the
 *      watcher-side truth; the board digest is a compiled VIEW of it (the
 *      row keeps the attestations and the digests — append-only, both).
 *   2. the daily digest — ONE comment per agent per UTC day on the
 *      receipts row, headed by the one-line attention summary Greg would
 *      actually read (the difference between observability and an archive):
 *
 *        N delivered / M skipped / K failed · surfacing-unknowns: X ·
 *        build-skew episodes: Y
 *
 *      then the receipts in seq order. Per-episode comments would drown
 *      the row; the digest is small enough to READ, not just queryable.
 *   3. the surfacing attestation — the THIRD hop (opencode's addition,
 *      grounded in LIA-976/1545): the watcher verdict records the WATCHER
 *      decision; whether the thought-unit reached the session is a
 *      separate fact the watcher cannot know. A skip:stamped deferral is
 *      correct behavior, but the hook carrier's surfacing is unverifiable
 *      from the watcher side. The session attests by posting a line on
 *      the receipts row — `surfacing: confirmed seq 12470` (optionally
 *      with `episode <key>`) — and the digest compiler folds every
 *      attestation posted so far into the view. "skipped but surfaced"
 *      (fine) and "skipped and never surfaced" (needs attention) read
 *      differently as a result.
 *
 * Build-skew episodes: a receipt whose `build` differs from the agent's
 * CURRENT build (the newest start receipt's build in the buffer) — events
 * handled by a build other than the one running now. That is the 2026-12-14
 * 15:29 class in one count: the fix was merged, the event predated the
 * deploy, and no board-visible fact said so.
 *
 * Fail-safe direction throughout: a buffer write failure costs at most a
 * digest line (the debug log still holds the decision); an attestation
 * parse that does not match is not an attestation (never a guess).
 */

import { appendFileSync, closeSync, mkdirSync, openSync, readFileSync, readdirSync, renameSync, statSync, unlinkSync, writeFileSync } from "node:fs";
import { join } from "node:path";
import type { Receipt, ReceiptSurfacing, StartReceipt } from "./watcher.js";

export const RECEIPTS_FILE = "receipts.jsonl";
export const DIGEST_MARKER_FILE = "receipts-digest.json";

// --- the §5 overflow cap (LIA-1001) -------------------------------------------------

/** The board caps comment bodies at 65536 UTF-8 BYTES (MaxInputLen, LIA-318;
 *  checkInputLen counts bytes, not runes — logic.go). The digest caps BELOW
 *  that with a margin (the hermes DIGEST_BODY_CAP precedent, PR #20) and
 *  reserves room for the overflow note, so a busy day's digest can never
 *  breach the cap — the POST stops failing-forever and the overflow rides the
 *  next digest (§5). pi measures in UTF-8 bytes (Buffer.byteLength): the
 *  receipt lines carry ·/…/— (multi-byte), so .length (UTF-16) would undercount. */
export const DIGEST_BODY_CAP = 60000;
/** Room reserved for the overflow note at the cap (fixed-format, ~100 bytes
 *  + the count). */
const OVERFLOW_RESERVE = 220;

// --- the local buffer ---------------------------------------------------------

/** Append one record (receipt or start receipt) as a JSON line. Best-effort. */
export function appendReceipt(dir: string, rec: Receipt | StartReceipt): void {
  try {
    mkdirSync(dir, { recursive: true });
    const f = join(dir, RECEIPTS_FILE);
    try {
      if (statSync(f).size > 1024 * 1024) renameSync(f, f + ".1"); // one generation, like the debug log
    } catch {
      // no file yet (or stat failed) — nothing to rotate
    }
    appendFileSync(f, JSON.stringify(rec) + "\n");
  } catch {
    /* best-effort: the debug log still holds the decision */
  }
}

/** Read the buffer. Torn/unparseable lines are skipped (a crash mid-append
 *  must not cost the whole digest). Returns [] when the buffer is missing. */
export function readReceiptBuffer(dir: string): (Receipt | StartReceipt)[] {
  const out: (Receipt | StartReceipt)[] = [];
  let text: string;
  try {
    text = readFileSync(join(dir, RECEIPTS_FILE), "utf8");
  } catch {
    return out;
  }
  for (const line of text.split("\n")) {
    const s = line.trim();
    if (!s) continue;
    try {
      const o = JSON.parse(s) as Record<string, unknown>;
      if (typeof o?.seq === "number" && typeof o.verdict === "string") out.push(o as unknown as Receipt);
      else if (typeof o.instance === "string" && typeof o.wakeFilter === "string") out.push(o as unknown as StartReceipt);
    } catch {
      /* torn line — skip */
    }
  }
  return out;
}

// --- the surfacing attestation (the third hop) ---------------------------------

export type Attestation = {
  seq: number;
  surfacing: ReceiptSurfacing;
  episode?: string;
};

// The attestation line shape: `surfacing: confirmed seq 12470`, optionally
// `surfacing: recovered-by-pull episode pi|LIA-976 seq 12470`. An
// unrecognized shape is NOT an attestation (never a guess — the fail-safe
// direction: a misread surfacing is worse than an unknown one).
const SURFACING_VALUES = new Set(["confirmed", "recovered-by-pull", "not-reached"]);

export function parseAttestation(text: string): Attestation | null {
  const m = /surfacing:\s*([a-z-]+)(?:\s+episode\s+(\S+))?\s+seq\s+(\d+)/i.exec(text ?? "");
  if (!m) return null;
  const surfacing = m[1].toLowerCase();
  if (!SURFACING_VALUES.has(surfacing)) return null;
  return {
    surfacing: surfacing as ReceiptSurfacing,
    ...(m[2] ? { episode: m[2] } : {}),
    seq: parseInt(m[3], 10),
  };
}

/** Fold attestations into receipts (match by seq; an episode-guarded
 *  attestation only applies to its episode's receipts). Non-mutating. */
export function applyAttestations(receipts: Receipt[], attestations: Attestation[]): Receipt[] {
  const bySeq = new Map<number, Attestation[]>();
  for (const a of attestations) {
    const list = bySeq.get(a.seq);
    if (list) list.push(a);
    else bySeq.set(a.seq, [a]);
  }
  return receipts.map((r) => {
    const cands = bySeq.get(r.seq);
    if (!cands) return r;
    // An attestation WITH an episode guard applies only to that episode;
    // an unguarded one applies to the seq regardless of episode.
    const match = cands.find((a) => !a.episode || a.episode === r.episode);
    return match ? { ...r, surfacing: match.surfacing } : r;
  });
}

// --- the digest compiler ---------------------------------------------------------

/** True for a start receipt (instance+build, no verdict) — the buffer holds
 *  both record kinds; the digest consumes the receipts. Exported so the
 *  wiring can partition the buffer. */
export function isStartReceipt(rec: Receipt | StartReceipt): rec is StartReceipt {
  return (rec as StartReceipt).instance !== undefined && (rec as Receipt).verdict === undefined;
}

function isStart(rec: Receipt | StartReceipt): rec is StartReceipt {
  return isStartReceipt(rec);
}

/** The attention summary — the one line the operator surface needs:
 *  `N delivered / M skipped / K failed · surfacing-unknowns: X · build-skew episodes: Y` */
export function attentionSummary(receipts: Receipt[], currentBuild: string): string {
  const delivered = receipts.filter((r) => r.verdict === "delivered").length;
  const skipped = receipts.filter((r) => r.verdict === "skipped-stamped" || r.verdict === "skipped-same-turn").length;
  const failed = receipts.filter((r) => r.verdict === "failed").length;
  const suppressed = receipts.filter((r) => r.verdict === "suppressed-filter").length;
  const unknowns = receipts.filter((r) => r.surfacing === "unknown").length;
  const skew = receipts.filter((r) => r.build !== currentBuild).length;
  // DOC-3 §5 shape: the verdict counts slash-joined as one group, then the
  // diagnostic counters after a middle dot. suppressed-filter rides the
  // group when non-zero (an amendment noted at sign-off — the count is real
  // data the operator surface should see; DOC-3's draft line omitted it).
  const verdicts = [`${delivered} delivered`, `${skipped} skipped`, `${failed} failed`];
  if (suppressed > 0) verdicts.push(`${suppressed} suppressed`);
  const counters = [`surfacing-unknowns: ${unknowns}`, `build-skew episodes: ${skew}`];
  return verdicts.join(" / ") + " · " + counters.join(" · ");
}

/** The CURRENT build: the newest start receipt's build in the buffer
 *  (the attestation of what is running now). Falls back to "unknown". */
export function currentBuild(buffer: (Receipt | StartReceipt)[]): string {
  for (let i = buffer.length - 1; i >= 0; i--) {
    const rec = buffer[i];
    if (isStart(rec) && typeof rec.build === "string" && rec.build && rec.build !== "unknown") return rec.build;
  }
  return "unknown";
}

/** Render one receipt's digest line (the §5 line shape — unchanged by the cap). */
function renderReceiptLine(r: Receipt, currentBuild: string): string {
  const t = (r.at ?? "").slice(11, 19); // HH:MM:SS
  const extras: string[] = [];
  if (r.verdict === "skipped-stamped") {
    extras.push(
      `${r.completed ? "completed" : "in-flight"}${typeof r.ageMs === "number" ? `, ageMs ${r.ageMs}` : ""}`,
    );
  }
  if (r.reason) extras.push(r.reason.length > 80 ? r.reason.slice(0, 77) + "..." : r.reason);
  if (r.surfacing !== "unknown") extras.push(`surfacing: ${r.surfacing}`);
  const skew = r.build !== currentBuild ? ` · SKEW (ran on ${r.build})` : "";
  return `- ${t}Z seq ${r.seq} · ${r.episode} · ${r.verdict}${extras.length ? ` (${extras.join("; ")})` : ""} · build ${r.build}${r.session ? ` · session ${r.session}` : ""}${skew}`;
}

export type DigestPlan = {
  /** The postable body — guaranteed <= DIGEST_BODY_CAP UTF-8 bytes. */
  body: string;
  /** The receipts that fit (seq order). The watermark is the max seq here. */
  listed: Receipt[];
  /** The receipts that did not fit — they ride the NEXT digest (§5). */
  overflow: Receipt[];
};

/** The §5 overflow cap, measured in UTF-8 BYTES (the board counts bytes): reserve
 *  the overflow note's room, list receipts in seq order until the next line would
 *  breach the cap, report the remainder. The attention summary counts the WHOLE
 *  day (its format is unchanged — acceptance (iv)); only the LISTING is capped.
 *  Pure — the posting + the watermark are the wiring's job. */
function planDigest(
  agent: string,
  day: string,
  receipts: Receipt[],
  currentBuild: string,
): DigestPlan {
  const header = `**Watcher receipts — ${agent} — ${day} (UTC)**`;
  const summary = attentionSummary(receipts, currentBuild);
  const base = `${header}\n\n${summary}\n\n`;
  const sorted = [...receipts].sort((a, b) => a.seq - b.seq);
  if (sorted.length === 0) {
    return { body: `${base}(no episode decisions this day)`, listed: [], overflow: [] };
  }
  let used = Buffer.byteLength(base, "utf8");
  let listed = 0;
  let firstOverflow = -1;
  for (let i = 0; i < sorted.length; i++) {
    const lineBytes = Buffer.byteLength(renderReceiptLine(sorted[i], currentBuild), "utf8");
    if (used + lineBytes + 1 > DIGEST_BODY_CAP - OVERFLOW_RESERVE) {
      firstOverflow = i;
      break;
    }
    used += lineBytes + 1;
    listed++;
  }
  const overflow = firstOverflow === -1 ? [] : sorted.slice(firstOverflow);
  const listedReceipts = sorted.slice(0, listed);
  let body = base + listedReceipts.map((r) => renderReceiptLine(r, currentBuild)).join("\n");
  if (overflow.length > 0) {
    body += `\n… ${overflow.length} more receipt(s) buffered — they ride the next digest (the overflow law, DOC-3 §5).`;
  }
  return { body, listed: listedReceipts, overflow };
}

/** Compile one agent's daily digest: the attention summary, then the
 *  receipts in seq order — CAPPED at DIGEST_BODY_CAP (the §5 overflow law,
 *  LIA-1001): a busy day's listing stops at the cap and the remainder is
 *  reported (it rides the next digest via the runner's watermark). `day` is
 *  the UTC date (YYYY-MM-DD) the receipts belong to; `currentBuild` is the
 *  build running at compile time (the build-skew reference). Pure — the
 *  posting is the wiring's job. Returns the body string; the runner uses
 *  planDigest for the listed/overflow split (the watermark). */
export function compileDigest(
  agent: string,
  day: string,
  receipts: Receipt[],
  currentBuild: string,
): string {
  return planDigest(agent, day, receipts, currentBuild).body;
}

// --- the daily digest runner (the pi wiring, made testable — LIA-999) ----------------

/** The atomic per-day claim (PR #20 precedent, hermes @ 8dd5485): O_EXCL
 *  on ``receipts-digest.json.<day>``. True when this process holds the
 *  day; false when another process (or an earlier tick) already holds it.
 *  A claim FAULT (anything but EEXIST) degrades to held — a wedged digest
 *  is worse than a possible double-post, and the marker JSON + the
 *  never-clear buffer still protect the common path. */
export function claimDigestDay(dir: string, day: string): boolean {
  try {
    mkdirSync(dir, { recursive: true });
    const fd = openSync(join(dir, `${DIGEST_MARKER_FILE}.${day}`), "wx");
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
    unlinkSync(join(dir, `${DIGEST_MARKER_FILE}.${day}`));
  } catch {
    /* never claimed (the degrade path) — nothing to release */
  }
}

/** Drop other days' claim files (best-effort — one tiny file per claimed
 *  day otherwise lingers forever). Today's claim stays. */
export function pruneDigestClaims(dir: string, day: string): void {
  try {
    for (const f of readdirSync(dir)) {
      if (f.startsWith(`${DIGEST_MARKER_FILE}.`) && f !== `${DIGEST_MARKER_FILE}.${day}`) {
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

export type DigestDeps = {
  stateDir: string;
  row: string;
  agent: string;
  /** The UTC day (YYYY-MM-DD) whose receipts the digest compiles — pi's
   *  law: the digest is the PREVIOUS day's (the current day is still
   *  being written; the marker gates re-posts of the same day). */
  day: string;
  isLeader: () => boolean;
  /** The receipts row's comments (the attestation fold source). */
  fetchRowComments: () => Promise<Array<{ body?: string }>>;
  /** Post the compiled digest to the receipts row. Throws on failure
   *  (the claim releases — the retry semantics). */
  postDigest: (body: string) => Promise<void>;
};

/** Run one day's digest (the §5 shape, pi half): leader-gated, day-marker
 *  gated, the day's buffered receipts compiled with the attestations
 *  folded from the row, posted to the receipts row. The ATOMIC DAY CLAIM
 *  (O_EXCL per-day file, PR #20 precedent) makes the once-per-day law
 *  process-safe: a leadership handover mid-window cannot double-post; a
 *  failed post RELEASES the claim (the next tick retries).
 *
 *  The buffer is NEVER cleared (pi's law — the at-day filter PLUS the
 *  overflow watermark are the listing paths; the buffer rotates at 1 MB).
 *  A receipt appended during the fold+post window is not lost: it stays in
 *  the buffer and rides the NEXT day's digest (its `at` is the next day); an
 *  OVERFLOW remainder (LIA-1001) rides the next digest via the watermark (the
 *  day filter alone would strand it). The claim comes
 *  AFTER the fold+compile (its window is the post itself): a crash
 *  between claim and post burns the day's digest — the receipts stay
 *  buffer-pullable (pi's at-day filter means they do not ride the next
 *  digest); strictly better than the read-check-post shape, which
 *  double-posts on the same crash.
 *
 *  Returns true when a digest posted. Empty days are silence (false),
 *  not an outage. */
export async function runDailyDigest(deps: DigestDeps): Promise<boolean> {
  if (!deps.isLeader()) return false;
  const { stateDir, day } = deps;
  const digestDayFile = join(stateDir, DIGEST_MARKER_FILE);
  let lastListedSeq: number | undefined;
  try {
    const st = JSON.parse(readFileSync(digestDayFile, "utf8")) as { postedDay?: string; lastListedSeq?: number };
    if (st.postedDay && st.postedDay >= day) return false; // this day is already posted
    if (typeof st.lastListedSeq === "number") lastListedSeq = st.lastListedSeq;
  } catch {
    /* no marker — first run for this day */
  }
  const buffer = readReceiptBuffer(stateDir);
  // The listing (§5 + LIA-1001): the day's receipts PLUS any prior day's
  // remainder (seq > the watermark) — the overflow rides the NEXT digest. The
  // buffer is NEVER cleared (pi's law); the watermark is what carries the
  // remainder across the at-day filter that would otherwise strand it.
  const receipts = buffer.filter(
    (r): r is Receipt => {
      if (isStartReceipt(r) || typeof r.at !== "string") return false;
      const d = r.at.slice(0, 10);
      if (d === day) return true;
      return lastListedSeq !== undefined && d < day && r.seq > lastListedSeq;
    },
  );
  if (receipts.length === 0) return false; // silence, not an outage
  // Fold in every attestation posted on the row so far (best-effort: an
  // unfetchable row digests unknowns).
  let attestations: Attestation[] = [];
  try {
    for (const c of await deps.fetchRowComments()) {
      const a = parseAttestation(c.body ?? "");
      if (a) attestations.push(a);
    }
  } catch {
    /* attestations are best-effort */
  }
  const plan = planDigest(
    deps.agent,
    day,
    applyAttestations(receipts, attestations),
    currentBuild(buffer),
  );
  if (!claimDigestDay(stateDir, day)) return false; // another process holds the day
  try {
    await deps.postDigest(plan.body);
  } catch (err) {
    releaseDigestDay(stateDir, day); // the retry semantics: the next tick may claim again
    throw err;
  }
  mkdirSync(stateDir, { recursive: true });
  // The watermark: the max seq LISTED — the next digest's remainder is the
  // seq > this (the overflow, if any, rides it). Held unchanged when nothing
  // fit (unreachable in practice — the first line always fits under the cap —
  // but the hold keeps the law honest).
  const watermark =
    plan.listed.length > 0 ? Math.max(...plan.listed.map((r) => r.seq)) : lastListedSeq;
  writeFileSync(digestDayFile, JSON.stringify({ postedDay: day, lastListedSeq: watermark }));
  pruneDigestClaims(stateDir, day);
  return true;
}