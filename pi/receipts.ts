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

import { appendFileSync, mkdirSync, readFileSync, renameSync, statSync } from "node:fs";
import { join } from "node:path";
import type { Receipt, ReceiptSurfacing, StartReceipt } from "./watcher.js";

export const RECEIPTS_FILE = "receipts.jsonl";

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

/** Compile one agent's daily digest: the attention summary, then the
 *  receipts in seq order. `day` is the UTC date (YYYY-MM-DD) the receipts
 *  belong to; `currentBuild` is the build running at compile time (the
 *  build-skew reference). Pure — the posting is the wiring's job. */
export function compileDigest(
  agent: string,
  day: string,
  receipts: Receipt[],
  currentBuild: string,
): string {
  const lines: string[] = [];
  lines.push(`**Watcher receipts — ${agent} — ${day} (UTC)**`);
  lines.push("");
  lines.push(attentionSummary(receipts, currentBuild));
  lines.push("");
  if (receipts.length === 0) {
    lines.push("(no episode decisions this day)");
  } else {
    for (const r of [...receipts].sort((a, b) => a.seq - b.seq)) {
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
      lines.push(
        `- ${t}Z seq ${r.seq} · ${r.episode} · ${r.verdict}${extras.length ? ` (${extras.join("; ")})` : ""} · build ${r.build}${r.session ? ` · session ${r.session}` : ""}${skew}`,
      );
    }
  }
  return lines.join("\n");
}