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
 *  that with a margin (the hermes DIGEST_BODY_CAP precedent, PR #20), so a
 *  busy day's digest can never breach the cap — the POST stops failing-forever.
 *  A day that would breach the cap splits into the §5 NUMBERED SERIES
 *  ((1/N)…(N/N), same-day — DOC-3 §5 v4): every receipt of the day still
 *  posts, every part is postable, the split is visible. pi measures in UTF-8
 *  bytes (Buffer.byteLength): the receipt lines carry ·/…/— (multi-byte), so
 *  .length (UTF-16) would undercount. */
export const DIGEST_BODY_CAP = 60000;
/** Room reserved per series part for the position marker ("— part k of N")
 *  + the continuation note (~84 bytes worst case; the final part carries no
 *  note and only gains room). Sized with margin so every part is postable by
 *  construction. */
const PART_RESERVE = 192;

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

export type DigestPart = {
  /** The postable body — guaranteed <= DIGEST_BODY_CAP UTF-8 bytes. */
  body: string;
  /** The receipts this part lists (seq order). */
  receipts: Receipt[];
};

export type DigestPlan = {
  /** The bodies to post, in order. A normal day is ONE part (the classic
   *  single-comment shape, format unchanged); a day that would breach the cap
   *  splits into the §5 numbered series — (1/N)…(N/N), same-day, each part
   *  under the cap, the union the day's full receipt set. */
  parts: DigestPart[];
};

/** The §5 overflow law (LIA-1001), measured in UTF-8 BYTES (the board counts
 *  bytes): a day that would breach DIGEST_BODY_CAP splits into the numbered
 *  SAME-DAY series (DOC-3 §5 v4). The at-day filter makes a next-digest
 *  carry-over unsatisfiable (a day-D remainder is filtered out of day D+1 and
 *  strands), so there is NO cross-day watermark: the day posts as (1/N)…(N/N),
 *  each part under the cap, the attention summary in the first part only, the
 *  day's receipts in seq order across the series, the union the full set — the
 *  remainder is never silently dropped. The summary format, field order, and
 *  verdict vocabulary are unchanged (the amendment names the transport
 *  mechanism only). Pure — the posting is the wiring's job. */
function planDigest(
  agent: string,
  day: string,
  receipts: Receipt[],
  currentBuild: string,
): DigestPlan {
  const header = `**Watcher receipts — ${agent} — ${day} (UTC)**`;
  const summary = attentionSummary(receipts, currentBuild);
  const sorted = [...receipts].sort((a, b) => a.seq - b.seq);

  if (sorted.length === 0) {
    return { parts: [{ body: `${header}\n\n${summary}\n\n(no episode decisions this day)`, receipts: [] }] };
  }

  const lines = sorted.map((r) => renderReceiptLine(r, currentBuild));

  // The normal day: the whole listing fits one postable body — the classic
  // single-comment shape, format unchanged (acceptance (iii)/(iv)).
  const classicBody = `${header}\n\n${summary}\n\n${lines.join("\n")}`;
  if (Buffer.byteLength(classicBody, "utf8") <= DIGEST_BODY_CAP) {
    return { parts: [{ body: classicBody, receipts: sorted }] };
  }

  // Overflow — the §5 v4 numbered series. Each part: the header + its position
  // ("— part k of N"), the summary in the FIRST part only, its receipts in seq
  // order, the continuation note on every non-final part. Reserve the position +
  // note's room per part (the final part carries no note — it only gains room),
  // so every part is postable by construction.
  const headerBytes = Buffer.byteLength(header, "utf8");
  const summaryBytes = Buffer.byteLength(summary, "utf8");
  const partCapacity = DIGEST_BODY_CAP - headerBytes - PART_RESERVE - 2; // the blank-line separator
  const firstPartCapacity = partCapacity - summaryBytes - 2; // the blank lines after the summary

  const chunks: Receipt[][] = [];
  let i = 0;
  let first = true;
  while (i < sorted.length) {
    const capacity = first ? firstPartCapacity : partCapacity;
    const chunk: Receipt[] = [];
    let used = 0;
    while (i < sorted.length) {
      const lineBytes = Buffer.byteLength(lines[i], "utf8");
      const need = chunk.length === 0 ? lineBytes : used + 1 + lineBytes; // the line-join newline
      if (need > capacity) break;
      used = need;
      chunk.push(sorted[i]);
      i++;
    }
    if (chunk.length === 0) {
      // A single line larger than a whole part's capacity is pathological (the
      // reserve makes it unreachable for real receipt lines); park it alone so
      // the loop always advances.
      chunk.push(sorted[i]);
      i++;
    }
    chunks.push(chunk);
    first = false;
  }

  const n = chunks.length;
  const parts: DigestPart[] = chunks.map((chunk, k) => {
    let body = `${header} — part ${k + 1} of ${n}\n\n`;
    if (k === 0) body += `${summary}\n\n`;
    body += chunk.map((r) => renderReceiptLine(r, currentBuild)).join("\n");
    if (k < n - 1) body += `\n… continues in part ${k + 2} of ${n} (the overflow law, DOC-3 §5).`;
    return { body, receipts: chunk };
  });
  return { parts };
}

/** Compile one agent's daily digest: the attention summary, then the receipts
 *  in seq order — a SINGLE postable body for a normal day. A day that would
 *  breach the cap splits into the §5 numbered series (planDigest's parts); this
 *  returns the FIRST part's body (a normal day is one part, so this is the full
 *  digest). `day` is the UTC date (YYYY-MM-DD) the receipts belong to;
 *  `currentBuild` is the build running at compile time (the build-skew
 *  reference). Pure — the posting is the wiring's job. */
export function compileDigest(
  agent: string,
  day: string,
  receipts: Receipt[],
  currentBuild: string,
): string {
  return planDigest(agent, day, receipts, currentBuild).parts[0].body;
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
 *  The buffer is NEVER cleared (pi's law — the at-day filter is the only
 *  listing path; the buffer rotates at 1 MB). A receipt appended during the
 *  fold+post window is not lost: it stays in the buffer and rides the NEXT
 *  day's digest (its `at` is the next day). A day that would breach the cap
 *  posts as the §5 NUMBERED SERIES (planDigest's parts) — ONE claim window
 *  covers the whole series (claimDigestDay before part 1, NOT per part); the
 *  day marker (postedDay) writes only after the FINAL part lands, so a failed
 *  part can never leave the day reading as posted while the remainder is
 *  stranded (the hazard this row exists to fix); any part's failure releases
 *  the claim + rethrows, so the next tick retries the WHOLE series (the at-day
 *  filter lists the same deterministic set → the same parts → replay-safe,
 *  §5). The claim comes AFTER the fold+compile (its window is the post
 *  itself): a crash between claim and post burns the day's digest — the
 *  receipts stay buffer-pullable (pi's at-day filter means they do not ride
 *  the next digest); strictly better than the read-check-post shape, which
 *  double-posts on the same crash.
 *
 *  Returns true when a digest posted. Empty days are silence (false),
 *  not an outage. */
export async function runDailyDigest(deps: DigestDeps): Promise<boolean> {
  if (!deps.isLeader()) return false;
  const { stateDir, day } = deps;
  const digestDayFile = join(stateDir, DIGEST_MARKER_FILE);
  try {
    const st = JSON.parse(readFileSync(digestDayFile, "utf8")) as { postedDay?: string };
    if (st.postedDay && st.postedDay >= day) return false; // this day is already posted
  } catch {
    /* no marker — first run for this day */
  }
  const buffer = readReceiptBuffer(stateDir);
  // The listing (§5 + LIA-1001): the day's receipts ONLY — pi's at-day filter
  // is the sole listing path. The buffer is NEVER cleared; a day that would
  // breach the cap splits into a same-day numbered series (planDigest), so
  // there is no cross-day remainder to carry (the at-day filter would strand
  // one anyway).
  const receipts = buffer.filter(
    (r): r is Receipt => {
      if (isStartReceipt(r) || typeof r.at !== "string") return false;
      return r.at.slice(0, 10) === day;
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
    // The series posts as ONE claim window: every part, in order. The marker
    // writes only after the FINAL part (a marker after part 1 would read the
    // day as posted while the remainder never lands — the stranding hazard
    // this row exists to fix); any part's failure releases the claim + rethrows.
    for (const part of plan.parts) {
      await deps.postDigest(part.body);
    }
  } catch (err) {
    releaseDigestDay(stateDir, day); // the retry semantics: the next tick may claim again
    throw err;
  }
  mkdirSync(stateDir, { recursive: true });
  writeFileSync(digestDayFile, JSON.stringify({ postedDay: day }));
  pruneDigestClaims(stateDir, day);
  return true;
}