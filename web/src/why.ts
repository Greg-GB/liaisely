// why.ts — the per-task progression node graph (the review-rules
// rollout, R1): the detail overlay's view over the row's
// decision trace — the current review decision beside the chronological
// chain of the events that explain it, drawn as a vertical node graph.
//
// The data source is the existing read call (client.decisionTrace — the
// server-side composer, internal/why); no new endpoints, no new state.
// The graph is a hand-rolled SVG (the no-new-deps law, the rollups.ts
// precedent) that reads the page's design tokens through var(--token)
// presentation attributes — theme-aware, self-contained, no external
// assets, no CSS to maintain in board.html (the no-external-assets law).
//
// Law: the layout/format helpers below are PURE — no DOM, no clock, no
// network — and unit-tested in web/tests/why.test.ts, per the node --test
// pattern (the rollups.ts precedent). The SVG string is a deterministic
// function of its nodes (the golden-export law in miniature). Each node
// carries the dwell from its predecessor (the time the row sat between
// one beat and the next, labeled on the spine). The DOM layer
// (renderWhy) is thin and untested, like the rest of the page.

import type { Client, DecisionTrace } from "./api.js";

/* ---- the node model (pure) --------------------------------------------- */

// WhyNode — one node of the progression graph. The decision node (the
// headline "why") leads; the chronological trace steps follow. tone is a
// design-token name (var(--<tone>)) so the graph tracks the page palette
// (tokens.json's role semantics) and stays theme-aware for free.
export interface WhyNode {
  /** the node's kind (the event kind, or "decision" for the head) */
  kind: string;
  /** the design-token name the node renders in (var(--<tone>)) */
  tone: string;
  /** the short kind label (the node's tag) */
  label: string;
  /** the one-line detail the composer derives */
  summary: string;
  /** the compact instant for the label row (compactAt) */
  time: string;
  /** the time from the previous node to this one (dwellFor; "" for the
      first node or an uncomputable gap) */
  dwell: string;
  /** true for the leading decision node (rendered as the ringed head) */
  isDecision: boolean;
}

// toneFor — the design-token name for an event kind, by tokens.json's
// role semantics: created → violet, the decision/claim (identity) → key,
// success (done/approved/merged) → emerald, fail (refused/rejected/
// deleted) → red, updated/moved → cyan, warning (expired/blocked) →
// amber, the agent change (handover) → pink. A kind outside the set
// renders faint (neutral). Deterministic.
export function toneFor(kind: string): string {
  switch (kind) {
    case "task-created":
      return "violet";
    case "review-decision":
      return "key";
    case "claimed":
      return "key";
    case "claim-expired":
      return "amber";
    case "task-handover":
      return "pink";
    case "pr-fact":
      return "cyan";
    case "gate-refusal":
      return "red";
    case "auto-merge":
      return "emerald";
    case "auto-merge-failed":
      return "red";
    case "build-broken":
      return "red";
    case "build-clean":
      return "emerald";
    case "approved":
      return "emerald";
    case "rejected":
      return "red";
    case "task-moved":
      return "cyan";
    case "task-deleted":
      return "red";
    default:
      return "faint";
  }
}

// kindLabel — the short human tag for an event kind (the node's label).
// A kind outside the set renders as-is (an unknown kind is legible, never
// dropped). Deterministic.
export function kindLabel(kind: string): string {
  switch (kind) {
    case "task-created":
      return "created";
    case "review-decision":
      return "decision";
    case "claimed":
      return "claimed";
    case "claim-expired":
      return "claim expired";
    case "task-handover":
      return "handover";
    case "pr-fact":
      return "PR";
    case "gate-refusal":
      return "gate refusal";
    case "auto-merge":
      return "auto-merge";
    case "auto-merge-failed":
      return "auto-merge failed";
    case "approved":
      return "approved";
    case "rejected":
      return "rejected";
    case "task-moved":
      return "moved";
    case "task-deleted":
      return "deleted";
    default:
      return kind;
  }
}

// compactAt — an ISO-8601 instant as a compact label
// ("2026-11-22T14:05:30Z" → "11-22 14:05"). A short/malformed string
// renders as-is (the row shows the raw instant, never garbage).
// Deterministic.
export function compactAt(at: string): string {
  if (at.length < 16) return at;
  return at.slice(5, 10) + " " + at.slice(11, 16);
}

// dwellFor — the human-readable time from one instant to the next
// (the spine's between-node labels): "45m", "3h 05m", "2d 5h". A
// sub-minute gap renders "0m"; an unparseable or out-of-order pair
// renders "" (no label — never a negative, never a crash). Pure.
// Deterministic.
export function dwellFor(prev: string, at: string): string {
  const a = Date.parse(prev);
  const b = Date.parse(at);
  if (Number.isNaN(a) || Number.isNaN(b) || b < a) return "";
  const min = Math.floor((b - a) / 60000);
  if (min < 60) return min + "m";
  const h = Math.floor(min / 60);
  if (h < 24) return h + "h " + String(min % 60).padStart(2, "0") + "m";
  return Math.floor(h / 24) + "d " + (h % 24) + "h";
}

// nodesFor — the trace as an ordered node list: the current decision
// (when recorded) leads as the ringed head, the chronological trace
// steps follow in the composer's seq order. The step that SET the
// current decision is de-duplicated into the head (same instant at the
// rendered second precision — the composer stamps the record and the
// event from two clock reads, so the match is on the truncated
// instant, never on raw string equality); older decision steps stay
// (they are history, not duplication). Each node carries the dwell
// from its predecessor. Empty input → no nodes.
// Pure: a function of the trace only. Deterministic.
export function nodesFor(trace: DecisionTrace): WhyNode[] {
  const nodes: WhyNode[] = [];
  const rawAt: string[] = [];
  if (trace.decision) {
    const d = trace.decision;
    nodes.push({
      kind: "decision",
      tone: toneFor("review-decision"),
      label: kindLabel("review-decision"),
      summary:
        d.class +
        (d.reviewer ? " (" + d.reviewer + ")" : "") +
        " — " +
        d.reason +
        (d.rule ? "  [rule: " + d.rule + "]" : ""),
      time: compactAt(d.decided_at),
      dwell: "",
      isDecision: true,
    });
    rawAt.push(d.decided_at);
  }
  for (const s of trace.trace) {
    // The head subsumes its own event: at the rendered precision the
    // step is the same beat as the head above it (see the law above).
    if (
      trace.decision &&
      s.kind === "review-decision" &&
      s.at.slice(0, 19) === trace.decision.decided_at.slice(0, 19)
    ) {
      continue;
    }
    nodes.push({
      kind: s.kind,
      tone: toneFor(s.kind),
      label: kindLabel(s.kind),
      summary: s.summary,
      time: compactAt(s.at),
      dwell: "",
      isDecision: false,
    });
    rawAt.push(s.at);
  }
  for (let i = 0; i < nodes.length; i++) {
    nodes[i].dwell = i === 0 ? "" : dwellFor(rawAt[i - 1], rawAt[i]);
  }
  return nodes;
}

/* ---- the SVG (pure, deterministic) ------------------------------------- */

const W = 340; // the graph width (the rollups chart width)
const SPINE_X = 16; // the vertical spine
const ROW_H = 42; // the per-node row height
const PAD_TOP = 12;
const PAD_BOT = 12;

const escXml = (s: string) =>
  s.replace(/&/g, "&amp;").replace(/</g, "&lt;").replace(/>/g, "&gt;").replace(/"/g, "&quot;");

// nodeGraphSvg — the nodes as a vertical node graph: a spine with one
// node per entry (the decision node ringed as the head), each node a
// colored dot + a label row (the tag left, the compact instant right) +
// the summary line. The colors read the page's design tokens through
// var(--token) presentation attributes — theme-aware, no external CSS.
// A deterministic string for a fixed input (golden-tested).
export function nodeGraphSvg(nodes: WhyNode[]): string {
  const H = PAD_TOP + nodes.length * ROW_H + PAD_BOT;
  const parts = [
    '<svg viewBox="0 0 ' +
      W +
      " " +
      H +
      '" width="' +
      W +
      '" height="' +
      H +
      '" role="img" aria-label="progression: ' +
      escXml(nodes.map((n) => n.label).join(", ")) +
      '">',
  ];
  // The spine: connects the first node's center to the last's (two or
  // more nodes; a lone node has nothing to connect).
  if (nodes.length > 1) {
    const y0 = PAD_TOP + 12;
    const y1 = PAD_TOP + (nodes.length - 1) * ROW_H + 12;
    parts.push(
      '<line x1="' +
        SPINE_X +
        '" y1="' +
        y0 +
        '" x2="' +
        SPINE_X +
        '" y2="' +
        y1 +
        '" stroke="var(--line-2)" stroke-width="2"/>',
    );
  }
  for (let i = 0; i < nodes.length; i++) {
    const n = nodes[i];
    const y = PAD_TOP + i * ROW_H + 12; // the node's center
    // The dwell from the previous node (on the spine, between the rows).
    if (i > 0 && n.dwell) {
      const yMid = PAD_TOP + (i - 0.5) * ROW_H + 12;
      parts.push(
        '<text x="26" y="' +
          yMid +
          '" font-size="9" fill="var(--faint)">' +
          escXml(n.dwell) +
          "</text>",
      );
    }
    if (n.isDecision) {
      // The head: a ringed node (the current decision — the "why").
      parts.push(
        '<circle cx="' +
          SPINE_X +
          '" cy="' +
          y +
          '" r="7" fill="none" stroke="var(--' +
          n.tone +
          ')" stroke-width="2"/>',
        '<circle cx="' +
          SPINE_X +
          '" cy="' +
          y +
          '" r="3" fill="var(--' +
          n.tone +
          ')"/>',
      );
    } else {
      parts.push(
        '<circle cx="' + SPINE_X + '" cy="' + y + '" r="4.5" fill="var(--' + n.tone + ')"/>',
      );
    }
    // The label row: the tag (left) + the compact instant (right).
    parts.push(
      '<text x="30" y="' +
        (y - 1) +
        '" font-size="11" font-weight="600" fill="var(--' +
        n.tone +
        ')">' +
        escXml(n.label) +
        "</text>",
      '<text x="' +
        (W - 10) +
        '" y="' +
        (y - 1) +
        '" text-anchor="end" font-size="10" fill="var(--faint)">' +
        escXml(n.time) +
        "</text>",
    );
    // The summary line (the one-line detail).
    parts.push(
      '<text x="30" y="' +
        (y + 15) +
        '" font-size="11" fill="var(--muted)">' +
        escXml(n.summary) +
        "</text>",
    );
  }
  parts.push("</svg>");
  return parts.join("");
}

/* ---- the page (DOM, thin) ------------------------------------------------ */

// renderWhy — fetch the row's decision trace and render it as the node
// graph into `box`. A failed fetch renders the reason (the page's shared
// error idiom, not a crash); an empty trace renders the empty state.
// Fire-and-forget (the caller does not await — the box fills when the
// fetch resolves, the artifact-render precedent in detail.ts).
export async function renderWhy(
  box: HTMLElement,
  client: Client,
  board: string,
  key: string,
): Promise<void> {
  let trace: DecisionTrace;
  try {
    trace = await client.decisionTrace(board, key);
  } catch (e) {
    box.textContent = "progression: " + (e instanceof Error ? e.message : String(e));
    return;
  }
  const nodes = nodesFor(trace);
  if (!nodes.length) {
    box.textContent = "no progression recorded yet";
    return;
  }
  box.innerHTML = nodeGraphSvg(nodes);
}
