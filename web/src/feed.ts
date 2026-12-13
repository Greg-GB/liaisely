// feed.ts — the board page's live event feed + ticker (LIA-301 ticker,
// LIA-309 the state-rendered feed window, LIA-398 the tail seed; split
// out of main.ts by LIA-422 stage 3): the one long-poll loop (the page
// owns one loop, one cursor), the feed window render (date-order
// toggle, scroll kept), the ticker ring (last four events, the
// LIA-298 tick-in keyframe). No module state of its own; the page
// state (the shared mutable object) and the page's helpers arrive as
// deps, the pure-helper discipline applied to a view module.
import type { Client, EventItem } from "./api.js";
import { ago } from "./due.js";
import { evExtra, evKindClass, docKeyOf } from "./events.js";
import { makeInteractive } from "./a11y.js";

// The deps the feed needs from the page: the state object (the feed
// owns the feed* fields, reads board/client), the shared DOM helper,
// the connection indicator, the page's sleep + auth-failure helpers
// (a rejected token stops the loop and re-asks for a token), the
// token form + its strict-note, the feed-page title (a board change
// re-names the open feed page), and the page-scope refreshers a
// landed event re-runs.
export interface FeedDeps {
  state: {
    client: Client;
    board: string;
    feed: { board: string | null; since: number };
    feedItems: EventItem[];
    feedDesc: boolean;
    feedNew: number;
    feedActive: boolean;
    ticker: EventItem[];
    tickerSeen: Set<number>;
  };
  el: (tag: string, text?: string | null, cls?: string) => HTMLElement;
  $: (id: string) => HTMLElement;
  setConn: (text: string, cls: string) => void;
  sleep: (ms: number) => Promise<unknown>;
  isAuthFail: (e: unknown) => boolean;
  statusOf: (e: unknown) => string;
  showTokenForm: (hint: string | null, fullNote: string) => void;
  strictTokenNote: string;
  setFeedPageTitle: () => void;
  refreshTasks: () => Promise<void>;
  refreshStats: () => Promise<void>;
  openTask: (key: string) => void;
  openDocument: (key: string) => void;
}

const MAX_FEED = 200;
const POLL_TIMEOUT = 25; // seconds; server ceiling is 55
const AT_BOTTOM_PX = 40; // close enough to the bottom to be "there"

// FEED_HEADERS — the feed row's column names, in the row's grid order
// (LIA-567): the header row shares the row's grid template, so the
// names sit over their columns. The extra (a move's from -> to, a
// created row's title) trails inside the task cell (the grid law), so
// it has no column of its own.
export const FEED_HEADERS = ["seq", "time", "kind", "task", "actor"];

/* The feed's day law (LIA-868): the board counts days in UTC (the
   rollups' "done per UTC day"), so the feed's dividers use the same
   day — a row never lands under the wrong divider. Both helpers are
   pure and exported: the pin suite drives them on the emitted dist. */

// feedDayKey — the UTC calendar day (YYYY-MM-DD) of an event instant.
// An unparseable instant yields "": it gets no divider of its own and
// rides with the previous day's group.
export function feedDayKey(at: string): string {
  const t = Date.parse(at);
  if (Number.isNaN(t)) return "";
  return new Date(t).toISOString().slice(0, 10);
}

// feedDayLabel — the divider label for a UTC day key: "today",
// "yesterday", or a short month-day ("Dec 9"). nowMs is the render
// instant, passed in so the label is deterministic under test.
export function feedDayLabel(dayKey: string, nowMs: number): string {
  const today = new Date(nowMs).toISOString().slice(0, 10);
  if (dayKey === today) return "today";
  const yesterday = new Date(nowMs - 86400000).toISOString().slice(0, 10);
  if (dayKey === yesterday) return "yesterday";
  const d = new Date(dayKey + "T00:00:00Z");
  return d.toLocaleDateString("en-US", {
    month: "short",
    day: "numeric",
    timeZone: "UTC",
  });
}

// evRow — one feed row as a fixed grid (LIA-537): seq, time, kind, task,
// actor each get their own column, so the columns line up vertically
// regardless of text length. The extra (a move's from -> to, a title)
// trails the task inside the task cell, so it never shifts the grid.
// LIA-567: a row that references a task is clickable into its detail
// (the "clickable" class carries the affordance; board-level events
// reference nothing and stay inert).
function evRow(d: FeedDeps, e: EventItem): HTMLElement {
  const row = d.el("div", null, "ev");
  const task = e.task;
  const docKey = docKeyOf(e);
  if (task) {
    row.classList.add("clickable");
    row.onclick = () => d.openTask(task);
    makeInteractive(
      row,
      () => d.openTask(task),
      "event " + e.seq + " on " + task,
    );
  } else if (docKey) {
    // A doc-* event references a document, not a task (the key rides
    // data.doc): the row opens the document's detail (LIA-695).
    row.classList.add("clickable");
    row.onclick = () => d.openDocument(docKey);
    makeInteractive(
      row,
      () => d.openDocument(docKey),
      "open document " + docKey,
    );
  }
  row.appendChild(d.el("span", "#" + e.seq, "s"));
  // Relative time, the absolute instant in the tooltip (LIA-299).
  const ts = d.el("span", ago(e.at), "t");
  ts.title = e.at;
  row.appendChild(ts);
  const kc = evKindClass(e.kind);
  row.appendChild(d.el("span", e.kind, "k" + (kc ? " " + kc : "")));
  const taskCell = d.el("span", e.task || "", "x");
  const extra = evExtra(e);
  if (extra) taskCell.appendChild(d.el("span", " " + extra, "e"));
  row.appendChild(taskCell);
  // The actor track is fixed-width (the feed grid, board.html): a long
  // name truncates with an ellipsis, the full name in its tooltip
  // (LIA-567).
  const actor = d.el("span", e.actor, "d");
  actor.title = e.actor;
  row.appendChild(actor);
  return row;
}

// feedAtBottom — is the reader at the feed's bottom (within
// AT_BOTTOM_PX)? A feed that does not scroll is always "at the bottom"
// (everything fits, nothing is off-screen).
function feedAtBottom(d: FeedDeps): boolean {
  const feed = d.$("feed");
  return feed.scrollHeight - feed.scrollTop - feed.clientHeight < AT_BOTTOM_PX;
}

// renderFeedNew — the "n new" chip (LIA-647). It shows only in
// oldest-first order with unseen arrivals: newest-first shows new
// events at the top for free, so there is nothing to signal.
function renderFeedNew(d: FeedDeps) {
  const chip = d.$("feed-new") as HTMLButtonElement | null;
  if (!chip) return;
  const show = !d.state.feedDesc && d.state.feedNew > 0;
  chip.hidden = !show;
  if (show) {
    chip.textContent = d.state.feedNew + " new ↓";
    chip.title = "new events at the bottom of the feed — click to scroll there";
  }
}

function pushFeed(d: FeedDeps, events: EventItem[]) {
  // The feed window (LIA-309): the rows render from state, in the
  // chosen date order — not appended to the DOM directly.
  // Oldest-first (LIA-647): the new rows land at the bottom. If the
  // reader is not there, count them — the chip says "n new" until a
  // click (or a scroll to the bottom) catches up.
  if (!d.state.feedDesc && !feedAtBottom(d)) d.state.feedNew += events.length;
  d.state.feedItems.push(...events);
  while (d.state.feedItems.length > MAX_FEED) d.state.feedItems.shift();
  renderFeed(d);
  // The ticker ring (LIA-301): the strip reads this, not a new data call.
  d.state.ticker.push(...events);
  if (d.state.ticker.length > 50)
    d.state.ticker.splice(0, d.state.ticker.length - 50);
  renderTicker(d);
}

/* The event feed render (LIA-309): state.feedItems in the chosen date
   order — newest first (default) or oldest first. The scroll position
   is kept across re-renders, so a new event does not yank the reader.
   LIA-567: the header row (FEED_HEADERS, the rows' own grid) leads the
   list — the feed names its columns even while empty. */
export function renderFeed(d: FeedDeps) {
  const feed = d.$("feed");
  const top = feed.scrollTop;
  const head = d.el("div", null, "ev-head");
  for (const h of FEED_HEADERS) head.appendChild(d.el("span", h));
  const items = d.state.feedDesc
    ? [...d.state.feedItems].reverse()
    : d.state.feedItems;
  // Day dividers + zebra (LIA-868): a label row precedes the first
  // event of each UTC day in display order — the stream gets anchors
  // instead of reading as one mass — and alternate rows carry the
  // "alt" mark so a long list has cadence. The divider rows are not
  // counted for the zebra: each day group keeps its own rhythm. Pure
  // render of the item list — no state, no data call.
  const nowMs = Date.now();
  const rows: HTMLElement[] = [];
  let prevDay = "";
  let i = 0;
  for (const e of items) {
    const day = feedDayKey(e.at);
    if (day !== prevDay) {
      rows.push(d.el("div", feedDayLabel(day, nowMs), "ev-day"));
      prevDay = day;
    }
    const row = evRow(d, e);
    if (i++ % 2 === 1) row.classList.add("alt");
    rows.push(row);
  }
  feed.replaceChildren(head, ...rows);
  feed.scrollTop = top;
  renderFeedNew(d);
}

/* The feed's date-order toggle (LIA-309): newest first (default) and
   oldest first. The choice survives a re-render; it is plain page
   state, nothing persisted. */
export function initFeedSort(d: FeedDeps) {
  const btn = d.$("feed-sort") as HTMLButtonElement | null;
  if (!btn) return;
  const label = () => {
    btn.textContent = d.state.feedDesc ? "newest first" : "oldest first";
    // The label states the current order; the title states what the
    // click does (LIA-402: a bare "newest first" read like an action,
    // and it was ambiguous which way the button would flip).
    btn.title = d.state.feedDesc
      ? "newest first — click to show oldest first"
      : "oldest first — click to show newest first";
  };
  btn.onclick = () => {
    d.state.feedDesc = !d.state.feedDesc;
    // Newest-first shows new events at the top for free: the arrival
    // count is moot the moment the order flips (LIA-647).
    if (d.state.feedDesc) d.state.feedNew = 0;
    label();
    renderFeed(d);
  };
  // The "n new" chip's own click: jump to the bottom, the count clears
  // (LIA-647).
  const chip = d.$("feed-new") as HTMLButtonElement | null;
  if (chip) {
    chip.onclick = () => {
      const feed = d.$("feed");
      feed.scrollTop = feed.scrollHeight;
      d.state.feedNew = 0;
      renderFeedNew(d);
    };
  }
  // A manual scroll to the bottom is the reader catching up: clear the
  // count (LIA-647).
  d.$("feed").addEventListener("scroll", () => {
    if (d.state.feedNew > 0 && feedAtBottom(d)) {
      d.state.feedNew = 0;
      renderFeedNew(d);
    }
  });
  label();
}

/* The live ticker (LIA-301): the last four events of the existing
   long-poll — live activity at the top of the page, not hidden behind
   the feed panel. A render of state, no new data call. Newest first
   (the latest line leads, like the feed page and the log); new lines
   tick in (the LIA-298 keyframe, stills under reduced motion). The
   kind's hue comes from the shared evKindClass (LIA-537). */
function renderTicker(d: FeedDeps) {
  const box = d.$("ticker");
  if (!box) return;
  // LIA-955: the strip scrolls on overflow, and every long-poll render
  // rebuilds it (replaceChildren). Keep the reader's position across the
  // rebuild — the data path and the poll are untouched; this is render-side.
  const keep = box.scrollLeft;
  const last = d.state.ticker.slice(-4);
  if (!last.length) {
    box.hidden = true;
    box.replaceChildren();
    return;
  }
  box.hidden = false;
  box.replaceChildren();
  for (const e of [...last].reverse()) {
    const isNew = !d.state.tickerSeen.has(e.seq);
    const line = d.el(
      "div",
      null,
      "tk " + evKindClass(e.kind) + (isNew ? " tick-in" : ""),
    );
    line.appendChild(d.el("span", e.task || "—", "k"));
    line.appendChild(d.el("span", e.kind, "w"));
    line.appendChild(d.el("span", e.actor, "a"));
    line.appendChild(d.el("span", ago(e.at), "g"));
    box.appendChild(line);
    d.state.tickerSeen.add(e.seq);
  }
  box.scrollLeft = keep;
}

export function restartFeed(d: FeedDeps) {
  d.state.feedActive = false;
  d.state.feed = { board: null, since: 0 };
  d.state.feedItems = []; // the window is per-board: a new board, a new feed
  d.state.feedNew = 0; // the arrival count is per-board too (LIA-647)
  d.$("feed").replaceChildren();
  renderFeedNew(d);
  if (!d.$("feed-page").hidden) d.setFeedPageTitle(); // a new board, a new name
  d.state.ticker = [];
  d.state.tickerSeen.clear();
  d.state.feedActive = true;
  feedLoop(d);
}

async function feedLoop(d: FeedDeps) {
  let backoff = 0;
  while (d.state.feedActive) {
    const b = d.state.board;
    if (!b) {
      await d.sleep(2000);
      continue;
    }
    if (d.state.feed.board !== b) {
      // New board: seed with the TAIL of the log (the last MAX_FEED
      // events, no wait), then long-poll. The seq space is per-board,
      // so the cursor resets with the board. (LIA-398: the old seed
      // read since=0 — the FIRST <=200 events of the log — while the
      // cursor jumped to the global last_seq, so the window showed the
      // oldest events (17 days old on a busy board) and every event in
      // between was never displayed.)
      d.state.feed.board = b;
      d.state.feed.since = 0;
      d.setConn("loading…", "err");
      try {
        const page = await d.state.client.events({ board: b, tail: MAX_FEED, timeout: 0 });
        d.state.feed.since = page.last_seq;
        pushFeed(d, page.items || []);
        // the channel is proven by this round trip: the indicator must not
        // wait out the first long-poll (up to POLL_TIMEOUT) to say "live"
        d.setConn("live", "live");
      } catch (e) {
        /* retried on the next loop pass */
      }
    }
    try {
      const page = await d.state.client.events({
        board: b,
        since: d.state.feed.since,
        timeout: POLL_TIMEOUT,
      });
      if (page.items && page.items.length) {
        pushFeed(d, page.items);
        d.refreshTasks();
        d.refreshStats();
        // an open detail overlay is intentionally NOT re-rendered here:
        // it would wipe the composer's half-typed comment. It re-reads
        // its own data on open (and after each write of its own).
      }
      if (page.last_seq > d.state.feed.since) d.state.feed.since = page.last_seq;
      backoff = 0;
      d.setConn("live", "live");
    } catch (e) {
      if (d.isAuthFail(e)) {
        // A rejected token will not fix itself by re-polling: stop the
        // loop and ask for a valid one.
        d.state.feedActive = false;
        d.setConn("token rejected", "err");
        d.showTokenForm(
          "token rejected by the board (HTTP " + d.statusOf(e) +
            ") — enter a valid token below",
          d.strictTokenNote,
        );
        return;
      }
      // Cursor stays put: the durable log replays anything missed.
      backoff = Math.min(backoff + 1500, 15000);
      d.setConn("reconnecting…", "err");
      await d.sleep(backoff);
    }
  }
}
