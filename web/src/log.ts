// log.ts — the activity-log browser (LIA-448): the gapless event log as
// a full-page view over the existing REST events face (the snapshot
// reads — the face exists, the engine's filter law is M12 LIA-245).
// Read-only: the page offers no write surface.
//
// The feed page is the live tail (long-poll, last events tick in); this
// page is the HISTORY: filters by kind / actor / task, plus one of two
// read modes (LIA-544):
//
//   - the TAIL default (the since input empty): the page opens at the
//     NEWEST events — a tail read (the last N events of the filtered
//     stream), not the log's head. "Previous page" steps back one
//     window (the page size) from the current page; "next page" steps
//     forward by the cursor law. The page's position is the DEPTH — the
//     number of (filtered) events between the page's newest row and the
//     tail of the stream — and both step reads derive from it (the pure
//     helpers below).
//   - the SINCE range (an explicit since input): the existing range law
//     — events with seq > since, forward cursor paging, no back-page
//     (the face has no seq-before read).
//
// Cursor paging is the events snapshot law (the cursor is the page's
// last ROW's seq — the page's last_seq is the GLOBAL last, not the
// page's end), and the render is deterministic (pure row cells — no LLM,
// no server round-trip beyond the snapshot read).
import type { Client, EventItem, EventsPage } from "./api.js";
import { ago } from "./due.js";
import { evExtra, docKeyOf } from "./events.js";
import { makeInteractive } from "./a11y.js";

// The page's deps (the rollups/overview pattern): the client, the
// page's shared element helpers, and the task-detail opener (the
// clickable rows, LIA-567).
export interface LogDeps {
  client: Client;
  el: (tag: string, text?: string | null, cls?: string) => HTMLElement;
  $: (id: string) => HTMLElement;
  openTask: (key: string) => void;
  openDocument: (key: string) => void;
}

// LogFilters — the page's filter inputs, as the events face's
// parameters. Empty values mean "any" (the face's own law: a filter, not
// a validation). since is the seq range's start (the cursor); limit is
// the page size.
export interface LogFilters {
  board?: string;
  kind?: string;
  actor?: string;
  task?: string;
  since?: number;
  limit?: number;
}

// The engine's event kinds (the activity-log vocabulary, mirrored from
// the spec's kind enum): the datalist suggestions for the kind filter.
// The filter stays free-text — a kind missing from this list still
// queries (an unknown values yield an empty page, not an error).
export const LOG_KINDS: string[] = [
  "board-created",
  "board-owned",
  "account-created",
  "account-token-revoked",
  "workflow-set",
  "task-created",
  "task-moved",
  "claimed",
  "claim-expired",
  "ceiling-reset",
  "claim-exempted",
  "claim-exemption-ended",
  "commented",
  "mentioned",
  "mention-unresolved",
  "approved",
  "rejected",
  "rollup-ready",
  "gate-run",
  "task-patched",
  "task-amended",
  "task-handover",
  "pr-fact",
  "token-issued",
  "token-revoked",
  "agent-configured",
  "agent-deleted",
  "board-deleted",
  "task-deleted",
  "auto-merge",
  "auto-merge-failed",
  "build-broken",
  "build-clean",
  "retention-compact",
  "mutation-rejected",
];

// logQuery — filters → the events face's parameters: empties dropped
// (the face reads them as "any"), since/limit as non-negative integers
// (limit 0 = no page size). A since of 0 is meaningful (seq > 0 =
// everything) and rides the query.
export function logQuery(f: LogFilters): Record<string, string | number> {
  const q: Record<string, string | number> = {};
  if (f.board) q.board = f.board;
  if (f.kind) q.kind = f.kind;
  if (f.actor) q.actor = f.actor;
  if (f.task) q.task = f.task;
  if (typeof f.since === "number" && f.since >= 0) q.since = f.since;
  if (typeof f.limit === "number" && f.limit > 0) q.limit = f.limit;
  return q;
}

// nextCursor — the events snapshot law: the page carries the GLOBAL
// last seq (like the long-poll snapshot — stats.go: "the page carries
// the global last seq"), so the cursor for the next read is the page's
// LAST ROW's seq, not the page's last_seq. The engine returns seq >
// since, so a page never repeats its last row.
export function nextCursor(p: EventsPage): number {
  return p.items[p.items.length - 1].seq;
}

// hasMore — a full page may have a next: only when the page's last row
// is not the global last event (if it is, nothing comes after it — the
// range is done even though the page is full).
export function hasMore(p: EventsPage, limit: number): boolean {
  return (
    limit > 0 &&
    p.items.length === limit &&
    p.items[p.items.length - 1].seq < p.last_seq
  );
}

/* ---- the tail-mode page law (LIA-544) ---------------------------------
   The page's position in the (filtered) stream is the DEPTH: the number
   of events between the page's NEWEST row and the tail of the stream.
   A page of pageLen rows at depth d ends d rows below the newest
   event and begins d + pageLen rows below it.

   - A fresh tail page is the last `limit` events (depth 0).
   - "Previous page" is the `limit` rows strictly before the current
     page: one tail read of depth + pageLen + limit rows, sliced.
   - "Next page" is the forward cursor read (since = the page's last
     row's seq); a read of readLen rows moves the page readLen toward
     the tail.

   All four helpers are pure — the DOM layer is thin and untested, like
   the rest of the page. */

// The face's MaxEventBatch: the read cap when the limit input names no
// page size (limit 0 = no cap → the engine's 200).
export const LOG_PAGE_SIZE_DEFAULT = 200;

// pageSize — the page's window: the limit input when it names one, else
// the face's MaxEventBatch (both read forms get the same window).
export function pageSize(limit?: number): number {
  return typeof limit === "number" && limit > 0 ? limit : LOG_PAGE_SIZE_DEFAULT;
}

// tailRead — the snapshot parameters for the read that carries the
// current page (pageLen rows at `depth` below the tail) plus one
// previous window (limit rows). tail and limit ride the SAME value: the
// face's tail mode caps the read at its limit, so a deep back-page must
// send the whole window (the engine's 0-cap never applies here).
export function tailRead(
  depth: number,
  pageLen: number,
  limit: number,
): { tail: number; limit: number } {
  const t = depth + pageLen + limit;
  return { tail: t, limit: t };
}

// prevPage — the previous page within a tailRead: the rows strictly
// before the current page, chronological (the read's leading rows).
// Empty = the head of the (filtered) stream: the read could not reach
// beyond the current page's oldest row — the page is already at the
// head, not an error (the filter law).
export function prevPage(
  rows: EventItem[],
  depth: number,
  pageLen: number,
): EventItem[] {
  const n = rows.length - depth - pageLen;
  return n > 0 ? rows.slice(0, n) : [];
}

// prevDepth — the depth after a back-page: the previous page's newest
// row sits one full page span (pageLen rows) older than the current
// page's newest row.
export function prevDepth(depth: number, pageLen: number): number {
  return depth + pageLen;
}

// nextDepth — the depth after a forward (cursor) read of readLen rows:
// the page moves readLen rows toward the tail; a short read (fewer
// rows than the window) has arrived at the tail (depth 0).
export function nextDepth(depth: number, readLen: number): number {
  return Math.max(0, depth - readLen);
}

// LOG_HEADERS — the log table's column names, in the table's column
// order (LIA-567): every data column carries a named header — the
// sixth (the shared evExtra line: a move's from -> to, a created row's
// title, the handover's note) reads "detail", not an empty cell.
// One-to-one with eventRowCells' cells.
export const LOG_HEADERS = ["seq", "time", "kind", "task", "actor", "detail"];

// eventRowCells — the deterministic cells of one log row: seq, at
// (the absolute instant), kind, task (— when the event is board-level),
// actor, extra (the shared evExtra line: the move's from -> to, the
// created row's title, …).
export function eventRowCells(e: EventItem): string[] {
  return [
    String(e.seq),
    e.at,
    e.kind,
    e.task || "—",
    e.actor,
    evExtra(e),
  ];
}

// logRowOrder — the page's display order (LIA-648): newest first (the
// read's rows reversed — LIA-544's display-only reversal, the page's
// default) or oldest first (the read's rows as they are). Display only:
// the paging law walks the seq space (the cursor, the tail depth) and
// the caption reads the page's seq span — the order flips the rows and
// nothing else. The read's rows are not mutated (a copy is flipped).
export function logRowOrder(items: EventItem[], desc: boolean): EventItem[] {
  return desc ? [...items].reverse() : items;
}

// readFilters — the page's inputs → the filters: the text inputs
// trimmed (a whitespace-only filter is "any"), the numbers parsed
// (an unparsable/absent number is absent, not zero — a mistyped
// since must not silently become "everything").
export function readFilters(d: LogDeps): LogFilters {
  const txt = (id: string) =>
    (d.$(id) as HTMLInputElement).value.trim() || undefined;
  const num = (id: string): number | undefined => {
    const raw = (d.$(id) as HTMLInputElement).value.trim();
    if (!raw) return undefined;
    const n = Number(raw);
    return Number.isInteger(n) && n >= 0 ? n : undefined;
  };
  return {
    kind: txt("log-filter-kind"),
    actor: txt("log-filter-actor"),
    task: txt("log-filter-task"),
    since: num("log-filter-since"),
    limit: num("log-filter-limit"),
  };
}

// renderLogRows — one page's rows into the scroll body: a deterministic
// table (header + one row per event, in the display order — newest
// first by default, the toggle's flip LIA-648; the paging laws above
// are seq-order, the display is not). The scroll position is kept, like
// the feed's re-render. LIA-567: every column is named (LOG_HEADERS),
// the time cell renders relative (the absolute instant in its tooltip —
// the feed's LIA-299 law), and a row that references a task is
// clickable into it (the "clickable" class carries the affordance).
export function renderLogRows(d: LogDeps, items: EventItem[]) {
  const box = d.$("log-rows");
  const top = box.scrollTop;
  box.replaceChildren();
  if (!items.length) {
    box.appendChild(d.el("div", "no events match — clear a filter or widen the seq range", "dim"));
    return;
  }
  const table = d.el("table", null, "log-table");
  const head = d.el("tr", null, "log-headrow");
  for (const h of LOG_HEADERS) {
    head.appendChild(d.el("th", h, "log-th"));
  }
  const thead = d.el("thead");
  thead.appendChild(head);
  table.appendChild(thead);
  const tbody = d.el("tbody");
  for (const e of logRowOrder(items, logDesc)) {
    const cells = eventRowCells(e);
    const task = e.task;
    const docKey = docKeyOf(e);
    const tr = d.el("tr", null, task || docKey ? "clickable" : undefined);
    for (let i = 0; i < cells.length; i++) {
      const td = d.el("td", cells[i], "log-td" + (i === 1 ? " log-time" : i === 5 ? " log-extra" : ""));
      if (i === 0) {
        td.title = "seq " + e.seq + " · " + e.at;
      } else {
        // The full text under the ellipsis; the time cell renders
        // relative, the absolute instant in its tooltip.
        td.title = cells[i];
        if (i === 1) td.textContent = ago(cells[i]);
      }
      tr.appendChild(td);
    }
    if (task) {
      tr.onclick = () => d.openTask(task);
      makeInteractive(
        tr,
        () => d.openTask(task),
        "event " + e.seq + " on " + task,
      );
    } else if (docKey) {
      // A doc-* event references a document, not a task (the key rides
      // data.doc): the row opens the document's detail (LIA-695).
      tr.onclick = () => d.openDocument(docKey);
      makeInteractive(
        tr,
        () => d.openDocument(docKey),
        "open document " + docKey,
      );
    }
    tbody.appendChild(tr);
  }
  table.appendChild(tbody);
  box.appendChild(table);
  box.scrollTop = top;
}

/* ---- the page state ----------------------------------------------------
   depth — the current page's position in tail mode: the number of
   (filtered) events between the page's newest row and the tail of the
   stream. undefined = the since range (an explicit since input).
   cursor — the current page's last ROW's seq (the events snapshot law):
   the "next page" read's since.
   currentRows / pageFilters — the page and the filters that produced
   it: a step reads the page's OWN scope (a filter edit is a new query,
   not a re-scoped step).
   atHead — the current page includes the head of the (filtered) stream:
   "previous page" is disabled with it.
    logDesc — the display order (LIA-648): newest first (default —
    today's behavior, LIA-544's display-only reversal) or oldest first.
    A display flag only (the feed-sort idiom, nothing persisted): the
    paging law walks the seq space and the caption reads the seq span —
    the flag flips the rows' display order and nothing else. */
let depth: number | undefined;
let cursor: number | undefined;
let currentRows: EventItem[] = [];
let pageFilters: LogFilters | undefined;
let atHead = false;
let logDesc = true;

// setCaption — the page's caption: the seq span, the row count, the
// tail mark (the page ends at the newest matching event — the default
// view, LIA-544), and the "all events" mark (no active filter).
function setCaption(d: LogDeps, f: LogFilters, items: EventItem[]) {
  const from = items.length ? items[0].seq : (f.since ?? 0);
  const to = items.length ? items[items.length - 1].seq : (f.since ?? 0);
  const active = !!(f.kind || f.actor || f.task || (f.since !== undefined && f.since > 0));
  const tailMark = depth === 0 ? " · tail" : "";
  d.$("log-caption").textContent =
    "seq " + from + "…" + to + " · " + items.length + " rows" +
    tailMark + (active ? "" : " · all events");
}

// setButtons — the step controls:
//   "previous page" — tail mode only (the since range has no
//   seq-before read), disabled at the head of the (filtered) stream.
//   "next page" — a tail page ends at the newest matching event
//   (disabled); after back-paging, the forward cursor law resumes
//   (since = the page's last row's seq). The since range keeps the
//   existing page-end detection (a full page whose last row is not the
//   global last).
function setButtons(d: LogDeps, f: LogFilters, page: EventsPage) {
  const prev = d.$("log-prev") as HTMLButtonElement;
  const next = d.$("log-next") as HTMLButtonElement;
  prev.disabled = depth === undefined || atHead;
  next.disabled =
    depth === undefined ? !hasMore(page, f.limit ?? 0) : depth === 0;
}

// loadLog — one page read: a fresh query (the filters), or a step on
// the current page. A fresh query with an empty since input is the TAIL
// read — the newest page of the (filtered) stream, so the page opens at
// the most recent seq (LIA-544); an explicit since keeps the existing
// range law. The board scope comes from the deps (the page is
// board-scoped like the feed and rollups pages).
export async function loadLog(
  d: LogDeps,
  board: string,
  opts?: { fresh?: boolean; dir?: "prev" | "next" },
) {
  const f = readFilters(d);
  if (opts?.fresh) {
    cursor = undefined;
    pageFilters = f;
    if (f.since === undefined) {
      // The tail default: the newest page of the (filtered) stream.
      const L = pageSize(f.limit);
      const page = await d.client.events({
        board,
        kind: f.kind,
        actor: f.actor,
        task: f.task,
        tail: L,
        limit: L,
      });
      depth = 0;
      currentRows = page.items;
      atHead = page.items.length < L;
      cursor = page.items.length ? nextCursor(page) : undefined;
      setCaption(d, f, page.items);
      renderLogRows(d, page.items);
      setButtons(d, f, page);
      return;
    }
    // The since range: the existing law (seq > since, forward cursor).
    const page = await d.client.events({
      board,
      kind: f.kind,
      actor: f.actor,
      task: f.task,
      since: f.since,
      limit: f.limit,
    });
    depth = undefined;
    currentRows = page.items;
    atHead = false;
    cursor = page.items.length ? nextCursor(page) : undefined;
    setCaption(d, f, page.items);
    renderLogRows(d, page.items);
    setButtons(d, f, page);
    return;
  }
  // A step on the current page.
  if (opts?.dir === "prev") {
    // Tail mode only (the control is disabled otherwise): one window
    // back from the current page — the read carries the page plus the
    // window, on the page's own scope.
    const pf = pageFilters ?? f;
    const L = pageSize(pf.limit);
    const { tail, limit } = tailRead(depth!, currentRows.length, L);
    const page = await d.client.events({
      board,
      kind: pf.kind,
      actor: pf.actor,
      task: pf.task,
      tail,
      limit,
    });
    const prev = prevPage(page.items, depth!, currentRows.length);
    if (prev.length === 0) {
      // The head of the (filtered) stream: the read could not reach
      // beyond the current page's oldest row. Re-render the page; the
      // control now dies with it.
      atHead = true;
      renderLogRows(d, currentRows);
      setCaption(d, pf, currentRows);
      setButtons(d, pf, { items: currentRows, last_seq: page.last_seq });
      return;
    }
    depth = prevDepth(depth!, currentRows.length);
    currentRows = prev;
    atHead = prev.length < L;
    cursor = prev[prev.length - 1].seq;
    setCaption(d, pf, prev);
    renderLogRows(d, prev);
    setButtons(d, pf, { items: prev, last_seq: page.last_seq });
    return;
  }
  // "next page" (or the legacy call shape, no dir): the forward cursor
  // law, both modes — since = the page's last row's seq, the live
  // inputs (a mid-page filter edit re-scopes the forward read, the
  // existing law).
  if (typeof cursor !== "number") return;
  const page = await d.client.events({
    board,
    kind: f.kind,
    actor: f.actor,
    task: f.task,
    since: cursor,
    limit: f.limit,
  });
  currentRows = page.items;
  pageFilters = f;
  if (depth !== undefined) depth = nextDepth(depth, page.items.length);
  atHead = false;
  cursor = page.items.length ? nextCursor(page) : undefined;
  setCaption(d, f, page.items);
  renderLogRows(d, page.items);
  setButtons(d, f, page);
}

/* The log's date-order toggle (LIA-648): newest first (default —
   LIA-544's display-only reversal) and oldest first. The feed's idiom
   (initFeedSort, LIA-309): the label states the CURRENT order, the
   title states what the click does (LIA-402). The flip is display-only:
   the current page re-renders in the other order — the paging law (the
   cursor walks the seq space), the caption, and the filters are
   untouched. The choice survives re-queries, like the feed's; nothing
   is persisted. */
export function initLogSort(d: LogDeps) {
  const btn = d.$("log-sort") as HTMLButtonElement | null;
  if (!btn) return;
  const label = () => {
    btn.textContent = logDesc ? "newest first" : "oldest first";
    // The label states the current order; the title states what the
    // click does (the LIA-402 law, the feed's idiom).
    btn.title = logDesc
      ? "newest first — click to show oldest first"
      : "oldest first — click to show newest first";
  };
  btn.onclick = () => {
    logDesc = !logDesc;
    label();
    renderLogRows(d, currentRows);
  };
  label();
}
