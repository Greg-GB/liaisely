// overview.ts — the cross-board overview (LIA-453): the portal-level
// view over the two merged cross-board reads that already exist on
// the server (M13, LIA-347): the merged stats view (?all=1 — the
// per-board attention arrays, the unreachable boards named) and the
// cross-board task union (the board key * — board-tagged rows). No
// new endpoints; the page only formats and draws.
//
// Law: the layout and format helpers below are PURE — no DOM, no
// clock, no network — and unit-tested in web/tests/overview.test.ts,
// per the node --test pattern. The DOM layer is thin and untested,
// like the rest of the page.

import type { Client, Stats, Task } from "./api.js";
import { makeInteractive } from "./a11y.js";

export interface OverviewDeps {
  client: Client;
  el: (tag: string, text?: string | null, cls?: string) => HTMLElement;
  $: (id: string) => HTMLElement;
  // The drill-down: select the row's board and open its task detail.
  // main.ts wires it to the board select + openDetail.
  openBoardTask: (board: string, key: string) => void;
}

// boardLines — the merged stats view's per-board rows in the
// server's order (board-key ascending, the StatsAll law), each with
// its attention keys (the array is present for every reachable
// board, empty when quiet). Deterministic for a fixed input.
export function boardLines(s: Stats): { board: string; attention: string[] }[] {
  return (s.boards ?? []).map((b) => ({
    board: b.board,
    attention: b.attention ?? [],
  }));
}

// statusCounts — the union view's by_status as "status n" labels,
// status ascending (a stable read, zero counts kept — the by_status
// stability law, same as the rollups view). Deterministic.
export function statusCounts(byStatus: Record<string, number>): string[] {
  return Object.keys(byStatus)
    .sort()
    .map((k) => `${k} ${byStatus[k]}`);
}

// taskRowCells — one cross-board task row's cells in the table's
// column order: the board tag first (the LIA-347 law — a row says
// which board it is, the drill-down target), then the row's own
// fields. A missing assignee is the em dash, like the rest of the page
// renders an empty owner. Deterministic.
export function taskRowCells(t: Task): string[] {
  return [t.board, t.key, t.title, t.status, t.assignee || "—"];
}

// orderByBoardKey — the cross-board table's reading order (LIA-648):
// the board is the primary axis (one board's rows sit together — the
// eye scans a board, not a flat seq mix across boards), the key the
// stable tie-break within a board (plain string order, the timeline's
// key compare). A display sort over a copy — the API's rows are not
// mutated. Deterministic.
export function orderByBoardKey(tasks: Task[]): Task[] {
  return [...tasks].sort(
    (a, b) =>
      a.board < b.board ? -1 : a.board > b.board ? 1 : a.key < b.key ? -1 : a.key > b.key ? 1 : 0,
  );
}

// SortMode — the cross-board table's reading order (LIA-690): "newest"
// (the default — the owner's ask: the most recently touched row first) or
// "board" (the LIA-648 law: board is the primary axis, key the tie-break).
export type SortMode = "newest" | "board";

// The table's current reading order — the file's one piece of module state
// (a display preference, not board data). It survives the section re-renders
// a toggle click triggers, so the choice sticks while the overview is open.
let sortMode: SortMode = "newest";

// orderByUpdated — the cross-board table's newest-first reading order
// (LIA-690): updated_at descending (the most recently touched row first),
// with the LIA-648 order as the stable tie-break (board asc, then key asc)
// so equal — or missing — timestamps stay deterministic. A missing or
// unparsable updated_at sorts as the oldest (epoch 0). A display sort over a
// copy — the API's rows are not mutated. Deterministic.
export function orderByUpdated(tasks: Task[]): Task[] {
  const ts = (t: Task) => {
    const n = Date.parse(t.updated_at);
    return Number.isNaN(n) ? 0 : n;
  };
  return [...tasks].sort((a, b) => {
    const d = ts(b) - ts(a); // most recent first
    if (d !== 0) return d;
    return a.board < b.board ? -1 : a.board > b.board ? 1 : a.key < b.key ? -1 : a.key > b.key ? 1 : 0;
  });
}

// sortTasks — the mode dispatcher (pure): "newest" → orderByUpdated,
// "board" → orderByBoardKey (the LIA-648 law, unchanged).
export function sortTasks(tasks: Task[], mode: SortMode): Task[] {
  return mode === "board" ? orderByBoardKey(tasks) : orderByUpdated(tasks);
}

// skippedLine — the unreachable boards as one dim line (the
// reachability law: a locked-out board is named, not silent). Absent
// or empty → null (nothing to show). Deterministic.
export function skippedLine(s: Stats): string | null {
  const names = s.skipped ?? [];
  if (!names.length) return null;
  return "unreachable boards: " + [...names].sort().join(", ");
}

/* ---- the page (DOM, thin) ------------------------------------------------ */

function boardSection(d: OverviewDeps, s: Stats) {
  const sec = d.$("overview-boards");
  sec.replaceChildren();
  const lines = boardLines(s);
  if (!lines.length) {
    sec.appendChild(d.el("div", "no boards visible to this token", "dim"));
    return;
  }
  for (const l of lines) {
    const row = d.el("div", null, "ov-row");
    const b = d.el("button", l.board, "ov-board") as HTMLButtonElement;
    b.type = "button";
    b.title = "open the board page: " + l.board;
    b.onclick = () => d.openBoardTask(l.board, "");
    row.appendChild(b);
    const att = d.el("span", l.attention.length ? l.attention.join("  ") : "", "ov-att");
    att.title = l.attention.length ? "needs attention on " + l.board : "quiet";
    row.appendChild(att);
    sec.appendChild(row);
  }
  const skipped = skippedLine(s);
  if (skipped) sec.appendChild(d.el("div", skipped, "att"));
}

function taskSection(d: OverviewDeps, items: Task[]) {
  const sec = d.$("overview-tasks");
  // build() re-renders the whole section (the toggle + the table) from the
  // already-fetched rows — a toggle click re-runs it with no re-fetch
  // (LIA-690: the reading order is a display preference, not a new query).
  const build = () => {
    sec.replaceChildren();
    if (!items.length) {
      sec.appendChild(d.el("div", "no tasks on the reachable boards", "dim"));
      return;
    }
    // The reading-order toggle (LIA-690): newest (default — the owner's ask)
    // / by board (the LIA-648 law). The active mode is highlighted.
    const tog = d.el("div", null, "ov-sort");
    tog.appendChild(d.el("span", "sort: ", "dim"));
    for (const m of ["newest", "board"] as SortMode[]) {
      const b = d.el("button", m, "ov-sortbtn" + (sortMode === m ? " on" : "")) as HTMLButtonElement;
      b.type = "button";
      b.title =
        m === "newest"
          ? "most recently updated first"
          : "by board, then key (the LIA-648 order)";
      b.onclick = () => {
        sortMode = m;
        build();
      };
      tog.appendChild(b);
    }
    sec.appendChild(tog);

    // LIA-924: the task rows are flex — one row, one container (the
    // feed's LIA-537 pattern) — so the TITLE track packs to its text and
    // the trailing spacer absorbs the panel's slack: status and assignee
    // sit beside the title text instead of across an empty gutter. A
    // table cannot do this — its columns are shared across rows, so the
    // short-title rows carry the gutter no matter how the columns are
    // sized. The header names the fixed-position columns (board, key,
    // title); status and assignee carry their meaning in the row's own
    // values and cannot align across packing rows.
    const head = d.el("div", null, "ov-thead");
    for (const h of ["board", "key", "title"]) {
      head.appendChild(d.el("div", h, "ov-c-" + h));
    }
    sec.appendChild(head);
    const cellCls = ["ov-c-board", "ov-c-key", "ov-c-title", "ov-c-status", "ov-c-assignee"];
    for (const t of sortTasks(items, sortMode)) {
      const tr = d.el("div", null, "ov-trow ov-click");
      const cells = taskRowCells(t);
      for (let i = 0; i < cells.length; i++) {
        const cell = d.el("div", cells[i], cellCls[i]);
        cell.title = cells[i]; /* full text: the cell ellipsizes (LIA-565) */
        tr.appendChild(cell);
      }
      tr.appendChild(d.el("div", null, "ov-spacer")); // the slack lands here (LIA-924)
      tr.onclick = () => d.openBoardTask(t.board, t.key);
      makeInteractive(
        tr,
        () => d.openBoardTask(t.board, t.key),
        t.board + " " + t.key + " " + t.title,
      );
      sec.appendChild(tr);
    }
  };
  build();
}

// renderOverview — fetch both cross-board reads and render. The two
// reads are independent: one failing shows its section's error, the
// other still renders (the rollups view's allSettled pattern).
export async function renderOverview(d: OverviewDeps): Promise<void> {
  const [st, tp] = await Promise.allSettled([
    d.client.stats(true),
    d.client.listTasks("*"),
  ]);
  if (st.status === "rejected") {
    const box = d.$("overview-boards");
    box.replaceChildren(
      d.el("div", "stats: " + String((st.reason as Error)?.message ?? st.reason), "err"),
    );
  } else {
    boardSection(d, st.value);
    const box = d.$("overview-stats");
    box.replaceChildren();
    box.appendChild(
      d.el(
        "div",
        statusCounts(st.value.by_status).join(" · ") + " (reachable boards)",
        "dim",
      ),
    );
  }
  if (tp.status === "rejected") {
    const box = d.$("overview-tasks");
    box.replaceChildren(
      d.el("div", "tasks: " + String((tp.reason as Error)?.message ?? tp.reason), "err"),
    );
  } else taskSection(d, tp.value.items);
}
