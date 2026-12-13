// timeline.ts — the due/age timeline (LIA-447): the board page's view
// over the row instants the data already carries (created_at,
// updated_at, the due schedule, attention_since) — "what is slipping"
// spatially. Pure client rendering over the existing read calls: the
// page renders the board's task list the feed already loaded
// (state.tasks); no new endpoints, no new auth, no fetch of its own.
//
// Design note (the task's "one, chosen in the design note"): the lanes
// are PER AGENT, not per status. The status dimension is already
// spatial on the page — the kanban columns ARE the status lanes. The
// question the columns cannot answer is time × owner: whose rows are
// old, whose rows are overdue, which rows carry the attention mark.
// Every lane therefore holds one agent's rows (unassigned rows sit in
// the "—" lane, always last), and each row's track marks its
// created/updated/due instants on the shared time axis.
//
// Law: the layout and format helpers below are PURE — no DOM, no
// clock, no network — and unit-tested in web/tests/timeline.test.ts,
// per the node --test pattern (the due.ts precedent). The renderers
// receive `nowMs` from the caller, so the tests can pin instants. The
// DOM layer is thin and untested, like the rest of the page.

import type { Task } from "./api.js";
import { dueDate } from "./due.js";
import type { RollupWindowKey } from "./rollups.js";
import { ROLLUP_WINDOWS, windowStartMs } from "./rollups.js";
import { makeInteractive } from "./a11y.js";

export interface TlDue {
  /** the due instant (ms) */
  at: number;
  /** the UTC calendar date for the chip text (dueDate) */
  text: string;
  /** past due while the row is in flight (the dueView law: red +
      overdue only for active/review-role rows) */
  overdue: boolean;
}

export interface TlRow {
  /** the lane: the assignee, or "—" for unassigned (always last) */
  lane: string;
  key: string;
  title: string;
  status: string;
  /** the created instant (ms) — the row's anchor on the axis */
  created: number;
  /** the last update instant (ms); null when absent/unparseable */
  updated: number | null;
  due: TlDue | null;
  /** the attention reason (the same mark data the card renders);
      null while quiet */
  attention: string | null;
}

// TlTask — the task fields a timeline row reads (the rest of the Task
// shape is irrelevant to the placement).
export type TlTask = Pick<
  Task,
  "key" | "title" | "status" | "assignee" | "attention_reason" | "due" | "created_at" | "updated_at"
>;

// parseInstant — an ISO-8601 instant as ms; null when absent or
// unparseable (the due.ts precedent: the row renders nothing rather
// than garbage). Deterministic.
export function parseInstant(iso?: string | null): number | null {
  if (!iso) return null;
  const t = Date.parse(iso);
  return Number.isNaN(t) ? null : t;
}

// ageText — a relative age ("3m ago") from a pinned now, not the
// clock (ago() in due.ts takes the clock; this twin takes nowMs so the
// tests can pin instants). A future instant reads as future ("in 5m").
// Deterministic.
export function ageText(at: number, nowMs: number): string {
  const s = (nowMs - at) / 1000;
  const a = Math.abs(s);
  const q = s >= 0 ? "ago" : "in";
  if (a < 90) return Math.round(a) + "s " + q;
  if (a < 5400) return Math.round(a / 60) + "m " + q;
  if (a < 172800) return Math.round(a / 3600) + "h " + q;
  return Math.round(a / 86400) + "d " + q;
}

// fmtTick — a compact UTC axis label ("MM-DD HH:MM"). The axis is UTC
// like the due chip: no local-timezone drift between surfaces.
// Deterministic.
export function fmtTick(at: number): string {
  const d = new Date(at);
  const p = (x: number) => String(x).padStart(2, "0");
  return (
    p(d.getUTCMonth() + 1) + "-" + p(d.getUTCDate()) + " " + p(d.getUTCHours()) + ":" + p(d.getUTCMinutes())
  );
}

// rowFor — one task as a timeline row. Returns null when the row has
// no usable created instant (an unplaceable row is not drawn — the
// caller counts it). The due chip follows the dueView law: overdue is
// true only while the row is in flight (active/review role), decided
// by the caller and passed in. Deterministic for a fixed now.
export function rowFor(t: TlTask, nowMs: number, inFlight: boolean): TlRow | null {
  const created = parseInstant(t.created_at);
  if (created === null) return null;
  const dueAt = parseInstant(t.due);
  return {
    lane: t.assignee || "—",
    key: t.key,
    title: t.title,
    status: t.status,
    created,
    updated: parseInstant(t.updated_at),
    due: dueAt === null ? null : { at: dueAt, text: dueDate(dueAt), overdue: inFlight && nowMs > dueAt },
    attention: t.attention_reason || null,
  };
}

// lanes — the lane order: agent names ascending, the unassigned "—"
// lane last (it is the catch-all, not a name to sort). Deterministic.
export function lanes(rows: TlRow[]): string[] {
  const s = new Set(rows.map((r) => r.lane));
  const rest = [...s].filter((l) => l !== "—").sort();
  return s.has("—") ? [...rest, "—"] : rest;
}

// sortRows — the deterministic row order within a lane: created
// ascending, then key ascending (a same-instant tie breaks on the
// stable key, not on the fetch order). Deterministic.
export function sortRows(rows: TlRow[]): TlRow[] {
  return [...rows].sort((a, b) => (a.created - b.created) || (a.key < b.key ? -1 : a.key > b.key ? 1 : 0));
}

// timelineWindow — the axis span: from the oldest created instant to
// the latest of every placed instant and `now` (the now-line is
// always inside the axis — "what is slipping" needs the present).
// No rows: [now, now] is degenerate, widened to a one-minute window
// so the axis still renders. Deterministic.
export function timelineWindow(rows: TlRow[], nowMs: number): [number, number] {
  let t0 = nowMs;
  let t1 = nowMs;
  for (const r of rows) {
    t0 = Math.min(t0, r.created);
    t1 = Math.max(t1, r.created, r.updated ?? 0, r.due ? r.due.at : 0);
  }
  if (t1 <= t0) t1 = t0 + 60_000; // degenerate: one minute
  return [t0, t1];
}

/* ---- the window law (LIA-545) -----------------------------------------
   The window presets are the rollups tab's own set (24h / 7d / 30d /
   all — shared key and order, one idiom across the views). "7d" is
   the default (the rollups and board-window twin); "all" reproduces
   the LIA-447 axis law exactly. A bounded window bounds BOTH the rows
   and the axis to the window's start instant (windowStartMs, the
   rollups twin). The helpers are pure — the clock is a parameter,
   like the rest of this file. */

// TlWindow — the timeline's window preset: the rollups tab's key
// (sharing the type keeps the two button rows in lockstep).
export type TlWindow = RollupWindowKey;

// rowsInWindow — the rows with a placed instant (created, updated, or
// due) at or after the window's start; a null start ("all") is every
// row. The max over the placed instants carries the OR: created is the
// row's oldest placed instant, so the max is at or after the start
// exactly when some placed instant is. Deterministic.
export function rowsInWindow(rows: TlRow[], startMs: number | null): TlRow[] {
  if (startMs === null) return rows;
  return rows.filter((r) => Math.max(r.created, r.updated ?? 0, r.due ? r.due.at : 0) >= startMs);
}

// windowedDone — the board view's windowable rollup (LIA-635): the
// per-agent count of rows sitting in an end role whose last change
// (updated_at) is at or after startMs; null start = all time. The
// window applies to the done count only — the per-agent ACTIVE count
// and every point-in-time board number stay unwindowed (windowing a
// present-tense number would misreport the board). An end-role row's
// last change is the move into the end role (done is terminal). The
// input type is the three fields the count reads (status, attribution,
// last change) — the full Task satisfies it. Pure: the clock is the
// caller's parameter. Deterministic.
export function windowedDone(
  tasks: readonly Pick<Task, "status" | "updated_by" | "updated_at">[],
  endKeys: Set<string>,
  startMs: number | null,
): Record<string, number> {
  const done: Record<string, number> = {};
  for (const t of tasks) {
    if (!endKeys.has(t.status) || !t.updated_by) continue;
    if (startMs !== null && Date.parse(t.updated_at) < startMs) continue;
    done[t.updated_by] = (done[t.updated_by] || 0) + 1;
  }
  return done;
}

// windowedAxis — the axis span under the window law: the window's
// start to the latest of every placed instant and `now` (the now-line
// stays inside the axis — "what is slipping" needs the present). A
// null start ("all") is the existing timelineWindow law, unchanged.
// For every input the guard keeps the span positive (a preset's start
// is always at or before now; the guard is the pure contract).
// Deterministic.
export function windowedAxis(rows: TlRow[], startMs: number | null, nowMs: number): [number, number] {
  if (startMs === null) return timelineWindow(rows, nowMs);
  let t1 = nowMs;
  for (const r of rows)
    t1 = Math.max(t1, r.created, r.updated ?? 0, r.due ? r.due.at : 0);
  if (t1 <= startMs) t1 = startMs + 60_000;
  return [startMs, t1];
}

// frac — an instant's position on the axis as 0..1, clamped (a due
// past the window end or a created before the start cannot run the
// layout off-screen). t1 <= t0 degenerates to 0. Deterministic.
export function frac(at: number, t0: number, t1: number): number {
  if (t1 <= t0) return 0;
  const f = (at - t0) / (t1 - t0);
  return f < 0 ? 0 : f > 1 ? 1 : f;
}

// axisLabels — the axis tick marks: n evenly spaced points from t0 to
// t1, each with its frac and UTC label. n < 1 → no ticks.
// Deterministic.
export function axisLabels(t0: number, t1: number, n: number): { frac: number; text: string }[] {
  if (n < 1) return [];
  const out: { frac: number; text: string }[] = [];
  for (let i = 0; i < n; i++) {
    const f = n === 1 ? 0 : i / (n - 1);
    out.push({ frac: f, text: fmtTick(t0 + (t1 - t0) * f) });
  }
  return out;
}

// TickAnchor — an axis tick label's edge: the label's LEFT edge sits at
// the mark (start), its CENTER (center, the default), or its RIGHT
// edge (end).
export type TickAnchor = "start" | "center" | "end";

// tickAnchors — the label anchor per axis tick (LIA-571): the end
// ticks edge-anchor outward (start at 0%, end at 100%) so a label at
// the panel edge never clips; middle ticks center on their mark. n < 1
// → none (the axisLabels degenerate law); n = 1 → the lone tick is the
// left one. Pure.
export function tickAnchors(n: number): TickAnchor[] {
  if (n < 1) return [];
  const out: TickAnchor[] = [];
  for (let i = 0; i < n; i++)
    out.push(n === 1 ? "start" : i === 0 ? "start" : i === n - 1 ? "end" : "center");
  return out;
}

/* ---- the page (DOM, thin) ------------------------------------------------ */

export interface TimelineDeps {
  el: (tag: string, text?: string | null, cls?: string) => HTMLElement;
  $: (id: string) => HTMLElement;
  // The role lookup, for the dueView law (overdue only in flight).
  roleOf: (status: string) => string;
  // A row's click: the existing task detail overlay.
  openTask: (key: string) => void;
  // A window button's click: set the window and re-render with the
  // caller's current task list (main.ts wires it — the page makes no
  // data call of its own, so the re-render reads state.tasks).
  onWindow: (w: TlWindow) => void;
}

// WINDOW — the current window preset (module state, like the rollups
// window: it persists for the page's life and re-renders on click).
// "7d" = the default (matching the rollups and board-window presets);
// "all" = the whole history — a preset, not the default.
let WINDOW: TlWindow = "7d";

export function setWindow(w: TlWindow): void {
  WINDOW = w;
}

// windowButtons — the window row in the page head: the rollups tab's
// own presets and .btn/.btn.on idiom, one button per preset, the
// active one marked.
function windowButtons(d: TimelineDeps) {
  const box = d.$("timeline-window");
  box.replaceChildren();
  for (const w of ROLLUP_WINDOWS) {
    const b = d.el("button", w, "btn" + (w === WINDOW ? " on" : "")) as HTMLButtonElement;
    b.type = "button";
    b.title = "the timeline window: " + w;
    b.onclick = () => d.onWindow(w);
    box.appendChild(b);
  }
}

function dot(d: TimelineDeps, cls: string, at: number, t0: number, t1: number, title: string) {
  const el = d.el("div", null, "tl-dot " + cls);
  // The dot's center clamps to half a dot width of each track edge
  // (LIA-579): a dot at the axis bound no longer clips its outer half.
  el.style.left = "clamp(4px, " + (frac(at, t0, t1) * 100).toFixed(2) + "%, calc(100% - 4px))";
  el.title = title;
  return el;
}

// renderTimeline — the board's rows as per-agent lanes over the
// shared time axis. Data: the task list the feed already loaded — the
// page makes no data call of its own (the feed-page law).
export function renderTimeline(d: TimelineDeps, tasks: Task[], nowMs: number): void {
  const body = d.$("timeline-body");
  body.replaceChildren();
  windowButtons(d);

  // The dot-color legend (LIA-571): every color and variant the view
  // uses, explained in one line above the axis.
  const legend = d.el("div", null, "tl-legend");
  const li = (cls: string, text: string) => {
    const it = d.el("span", null, "tl-li");
    it.appendChild(d.el("span", null, "tl-sw " + cls));
    it.appendChild(d.el("span", text));
    return it;
  };
  legend.appendChild(li("c", "created"));
  legend.appendChild(li("u", "updated"));
  legend.appendChild(li("d", "due"));
  legend.appendChild(li("od", "due · overdue"));
  body.appendChild(legend);

  // The window law (LIA-545): "all" (start null) leaves rows and axis
  // exactly as the LIA-447 law; a bounded preset bounds both to the
  // window's start.
  const start = windowStartMs(WINDOW, nowMs);

  const rows: TlRow[] = [];
  let unplaced = 0;
  for (const t of tasks) {
    const inFlight = d.roleOf(t.status) === "active" || d.roleOf(t.status) === "review";
    const r = rowFor(t, nowMs, inFlight);
    if (r) rows.push(r);
    else unplaced++;
  }
  const shown = rowsInWindow(rows, start);
  const [t0, t1] = windowedAxis(shown, start, nowMs);

  // The axis: the tick labels + the now-line, over the same label
  // column the rows use (grid-template alignment).
  const axis = d.el("div", null, "tl-axis");
  axis.appendChild(d.el("div", null, "tl-axis-label"));
  const axisTrack = d.el("div", null, "tl-track");
  const ticks = axisLabels(t0, t1, 5);
  const anchors = tickAnchors(ticks.length);
  for (let i = 0; i < ticks.length; i++) {
    const tick = d.el("div", ticks[i].text, "tl-tick a-" + anchors[i]);
    tick.style.left = (ticks[i].frac * 100).toFixed(2) + "%";
    axisTrack.appendChild(tick);
  }
  const now = d.el("div", null, "tl-now");
  // The 1px line clamps to the track edge (LIA-579): at the bound it
  // no longer renders past the panel.
  now.style.left = "clamp(0px, " + (frac(nowMs, t0, t1) * 100).toFixed(2) + "%, calc(100% - 1px))";
  now.title = "now: " + fmtTick(nowMs);
  axisTrack.appendChild(now);
  axis.appendChild(axisTrack);
  body.appendChild(axis);

  if (!shown.length) {
    // Two distinct empty states (LIA-545): an empty BOARD (no placed
    // rows at all) vs a window with no matching rows (the board has
    // rows — none in this window).
    body.appendChild(
      d.el("div", rows.length ? "no rows in this window" : "no tasks on this board", "dim"),
    );
    return;
  }

  const list = d.el("div", null, "tl-lanes");
  for (const lane of lanes(shown)) {
    const laneRows = sortRows(shown.filter((r) => r.lane === lane));
    const head = d.el("div", lane + " (" + laneRows.length + ")", "tl-lanehead");
    list.appendChild(head);
    for (const r of laneRows) {
      const row = d.el("div", null, "tl-row");
      // The label is a two-line column, not one flex row: a single row
      // squeezed the key/title to zero width against a due chip + a
      // long attention mark (the 220px label column).
      const label = d.el("div", null, "tl-rowlabel");
      const l1 = d.el("div", null, "tl-l1");
      const k = d.el("div", r.key + " · " + r.title, "tl-k");
      // LIA-903: the label column ellipsizes a long title — the full
      // text rides the tooltip, the same law as the cards and the
      // overview cells (LIA-565).
      k.title = r.key + " · " + r.title;
      l1.appendChild(k);
      if (r.due) {
        const dueChip = d.el(
          "span",
          "due " + r.due.text + (r.due.overdue ? " · overdue" : ""),
          "due" + (r.due.overdue ? " overdue" : ""),
        );
        dueChip.title = new Date(r.due.at).toISOString();
        l1.appendChild(dueChip);
      }
      label.appendChild(l1);
      if (r.attention) label.appendChild(d.el("div", "⚠ " + r.attention, "att"));
      row.appendChild(label);
      const track = d.el("div", null, "tl-track");
      // LIA-898: the dot's tooltip carries the exact instant, not just
      // the relative age — the axis label is compact by design, the
      // hover is where precision lives.
      track.appendChild(
        dot(d, "c", r.created, t0, t1,
          "created " + fmtTick(r.created) + " UTC · " + ageText(r.created, nowMs)),
      );
      if (r.updated !== null && r.updated > r.created)
        track.appendChild(
          dot(d, "u", r.updated, t0, t1,
            "updated " + fmtTick(r.updated) + " UTC · " + ageText(r.updated, nowMs)),
        );
      if (r.due)
        track.appendChild(
          dot(d, r.due.overdue ? "d overdue" : "d", r.due.at, t0, t1,
            "due " + fmtTick(r.due.at) + " UTC" + (r.due.overdue ? " · overdue" : "")),
        );
      row.appendChild(track);
      row.onclick = () => d.openTask(r.key);
      makeInteractive(row, () => d.openTask(r.key), r.key + " " + r.title);
      list.appendChild(row);
    }
  }
  body.appendChild(list);
  if (unplaced)
    body.appendChild(d.el("div", unplaced + " row(s) without a created instant are not placed", "dim"));
}
