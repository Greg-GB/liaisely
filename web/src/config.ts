// config.ts — the board's configuration view (M13, LIA-323): the
// renderer data for the workflow definition the page ALREADY fetches
// (board.workflow) — the status roles, the claim config, the review
// config, the attention thresholds, and the pre-end terminal gate on
// each end-role status. The gate is the system's most operator-hidden
// config (settable only by the operator class), so it is the view's
// point: nil = ungated is now visible as such.
//
// Read-only: the one workflow editor is the admin view's JSON block
// (LIA-569); the field-form editor and its pure form logic (M13,
// LIA-390) were removed with it.
//
// Pure: no DOM, no network — the main.ts caller renders the rows.
// Unit-tested in web/tests/config.test.ts (the due/moves pattern).

import type {
  AttentionConf,
  Board,
  GateConf,
  Workflow,
} from "./api.js";

export interface ConfigRow {
  text: string;
  cls?: string; // "" default, "dim", "att", "empty"
}

/* gateDesc — one line for a terminal gate: the command as it is
   executed (cmd + argv, element-per-argument), the wall-clock bound,
   and the env allowlist. Nothing here is a secret: the gate config
   already rides in the board payload the page's token receives. */
export function gateDesc(g: GateConf): string {
  const parts = [g.cmd, ...(g.argv || [])];
  let s = "gate: " + parts.join(" ");
  if (g.timeout_s) s += " · " + g.timeout_s + "s";
  if (g.env && g.env.length) s += " · env " + g.env.join(",");
  return s;
}

/* attentionDesc — the set thresholds only (absent = the engine
   default, so an empty config prints nothing at all). */
function attentionDesc(a: AttentionConf): string {
  const parts: string[] = [];
  if (a.active_stale_min) parts.push("active " + a.active_stale_min + "m");
  if (a.blocked_stale_min) parts.push("blocked " + a.blocked_stale_min + "m");
  if (a.review_stale_min) parts.push("review " + a.review_stale_min + "m");
  return parts.length ? "attention: " + parts.join(" / ") : "";
}

export function configLines(board: Board | null, wf: Workflow | null): ConfigRow[] {
  const rows: ConfigRow[] = [];
  if (board) {
    let meta = "board " + board.key;
    if (board.key_prefix) meta += " · prefix " + board.key_prefix;
    if (board.created_at)
      meta += " · created " + String(board.created_at).slice(0, 10);
    if (board.owner) meta += " · owner " + board.owner;
    rows.push({ text: meta, cls: "dim" });
  }
  if (!wf || !wf.statuses || !wf.statuses.length) {
    rows.push({ text: "no workflow definition", cls: "empty" });
    return rows;
  }
  for (const s of wf.statuses) {
    let t = s.label + " (" + s.key + ") — " + s.role;
    if (s.requires_note) t += " · note";
    rows.push({ text: t, cls: "dim" });
    if (s.gate) rows.push({ text: gateDesc(s.gate), cls: "att" });
  }
  if (wf.claim) {
    let c = "claim: " + wf.claim.from + " -> " + wf.claim.to;
    if (wf.claim.ttl_min) c += " · ttl " + wf.claim.ttl_min + "m";
    c += " · max_held " + (wf.claim.max_held || 1);
    rows.push({ text: c, cls: "dim" });
  }
  if (wf.review && wf.review.gated_by && wf.review.gated_by !== "none")
    rows.push({ text: "review: gated by " + wf.review.gated_by, cls: "dim" });
  if (wf.attention) {
    const a = attentionDesc(wf.attention);
    if (a) rows.push({ text: a, cls: "dim" });
  }
  return rows;
}
