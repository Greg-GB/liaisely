// attention.ts — the attention view (LIA-563): the board page's
// first-class answer to the owner's top question — "what needs my
// click right now?" — the per-actor pending-decision projection
// (M13, LIA-311, GET /boards/{key}/attention) as a dedicated view of
// the frame (the owner's decision 2026-11-25: a view, not a filter).
//
// The page fetches per render (the rollups/log treatment, not the
// feed page's live state): the projection is a read, and the board's
// state moves underneath a static render. Board-scoped and actor-
// scoped (the signed-in identity); a board or identity change
// re-queries (the hooks in main.ts).
//
// Law: the layout and format helpers below are PURE — no DOM, no
// clock, no network — and unit-tested in web/tests/attention.test.ts,
// per the node --test pattern. The DOM layer is thin and untested,
// like the rest of the page.

import type { AttentionEntry, AttentionReason, Client } from "./api.js";
import { makeInteractive } from "./a11y.js";

export interface AttentionDeps {
  client: Client;
  board: string;
  // The signed-in identity (M13, LIA-387): the actor the projection
  // is for. "" = the actor-independent reasons only (ops block,
  // merge gate).
  actor: string;
  el: (tag: string, text?: string | null, cls?: string) => HTMLElement;
  $: (id: string) => HTMLElement;
  // Row click: open the task detail (the overlay above the page).
  openTask: (key: string) => void;
  // The nav badge (hidden at zero): the render is the single writer.
  setBadge: (count: number) => void;
}

const EMPTY_TEXT = "nothing needs a click";

// reasonText — one pending-decision class as a chip label (the
// engine's classes, M13 LIA-311). A mention carries its comment
// sequence (the thread's newest unresolved @mention). An unknown
// class (a future engine class) renders verbatim — the page never
// hides a reason it does not know. Deterministic.
export function reasonText(r: AttentionReason): string {
  switch (r.reason) {
    case "review-gate":
      return "review gate";
    case "mention":
      return r.comment_seq !== undefined ? "mention #" + r.comment_seq : "mention";
    case "ops-block":
      return "ops block";
    case "merge-gate":
      return "merge gate";
    case "review-gate-empty":
      return "review gate empty";
    case "review-escalated":
      return "review escalated";
    default:
      return r.reason;
  }
}

// rowSub — the row's sublabels in display order: the priority, the
// status, the assignee ("→ name"), the reviewer ("reviewer name"), and
// the recorded review class (R5: the human-class row is the one-click
// approval — the owner's verdict is the pending decision; the
// agent-class row is the machine's lane, the review running in
// parallel with the merge). Empty owners are absent (the engine omits
// them). Deterministic.
export function rowSub(e: AttentionEntry): string[] {
  const out = ["p" + e.task.priority, e.task.status];
  if (e.task.assignee) out.push("→ " + e.task.assignee);
  if (e.task.reviewer) out.push("reviewer " + e.task.reviewer);
  if (e.task.review_class === "human") out.push("human class — your approve is the decision");
  else if (e.task.review_class === "agent") out.push("agent class");
  else if (e.task.review_class === "none") out.push("no review required");
  return out;
}

// byUrgency — the decision queue's reading order (LIA-648): the most
// urgent first — priority ascending (the board's priority law: the low
// number is the high urgency, the cross-review rows file at priority 1
// against the default 2) — and within a priority, the oldest created
// first (the longest-waiting click leads; ISO-8601 instants compare
// chronologically as strings). The key is the final tie-break, so the
// order is deterministic for any projection. A queue has one right
// order; the projection's order carries no such law, so the view
// orders it. A sort over a copy — the projection's rows are not
// mutated.
export function byUrgency(items: AttentionEntry[]): AttentionEntry[] {
  return [...items].sort(
    (a, b) =>
      a.task.priority - b.task.priority ||
      (a.task.created_at < b.task.created_at
        ? -1
        : a.task.created_at > b.task.created_at
          ? 1
          : 0) ||
      (a.key < b.key ? -1 : a.key > b.key ? 1 : 0),
  );
}

// The title law (LIA-952): on an http:// LAN origin the Notifications
// API is unavailable (insecure context), so the one signal that
// survives a backgrounded tab is document.title. count > 0 prefixes
// the base title with "(N)"; at zero the base returns unchanged. Pure:
// the caller passes the captured base, so repeated updates never
// stack prefixes.
export function attentionTitle(count: number, base: string): string {
  return count > 0 ? `(${count}) ${base}` : base;
}

// listAll — the projection's full page: the cursor loop to
// exhaustion (the list verbs' boards-are-small policy). Data only,
// no DOM.
export async function listAll(d: {
  client: Client;
  board: string;
  actor?: string;
}): Promise<AttentionEntry[]> {
  const items: AttentionEntry[] = [];
  let cursor: string | undefined;
  for (;;) {
    const p = await d.client.attention(d.board, d.actor, 200, cursor);
    items.push(...p.items);
    if (!p.next_cursor) break;
    cursor = p.next_cursor;
  }
  return items;
}

function row(d: AttentionDeps, e: AttentionEntry): HTMLElement {
  const r = d.el("div", null, "att-row");
  const main = d.el("div", null, "att-main");
  main.appendChild(d.el("div", e.key + " · " + e.task.title, "att-title"));
  const sub = d.el("div", null, "att-sub");
  for (const s of rowSub(e)) sub.appendChild(d.el("span", s, "dim"));
  main.appendChild(sub);
  r.appendChild(main);
  const reasons = d.el("div", null, "att-reasons");
  for (const rs of e.reasons) reasons.appendChild(d.el("span", reasonText(rs), "att-reason"));
  r.appendChild(reasons);
  r.onclick = () => d.openTask(e.key);
  makeInteractive(r, () => d.openTask(e.key), e.key + " " + e.task.title);
  return r;
}

export async function renderAttention(d: AttentionDeps): Promise<void> {
  const body = d.$("attention-body");
  const caption = d.$("attention-caption");
  if (!d.board) {
    caption.textContent = "";
    body.replaceChildren(d.el("div", "select a board", "dim"));
    d.setBadge(0);
    return;
  }
  caption.textContent = d.actor
    ? "for " + d.actor
    : "actor-independent reasons only";
  let items: AttentionEntry[];
  try {
    items = await listAll({
      client: d.client,
      board: d.board,
      actor: d.actor || undefined,
    });
  } catch (e) {
    body.replaceChildren(d.el("div", String((e as Error).message), "att"));
    d.setBadge(0);
    return;
  }
  d.setBadge(items.length);
  if (!items.length) {
    // The empty queue is a designed state (LIA-872): the glyph over
    // the centered message — not a plain dim sentence adrift in the
    // panel. No hint line: an empty queue's next action is nothing —
    // that is the point. The class vocabulary is the documents
    // view's (the CSS is shared, unscoped in LIA-872).
    const es = d.el("div", null, "empty-state");
    es.appendChild(d.el("div", "✓", "es-glyph"));
    es.appendChild(d.el("div", EMPTY_TEXT, "es-msg"));
    body.replaceChildren(es);
    return;
  }
  body.replaceChildren();
  for (const e of byUrgency(items)) body.appendChild(row(d, e));
}
