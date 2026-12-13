// rollups.ts — the rollups view (LIA-443): the portal renders the two
// deterministic rollup endpoints — the digest (the E3 snapshot rollup,
// LIA-262) and the report (the time-series rollup, LIA-247). The
// human side finally gets a view over the numbers the agent loop
// already has; the data source is the existing read calls (no new
// endpoints), and the charts are hand-rolled SVG (the no-new-deps law).
//
// Law: the layout and format helpers below are PURE — no DOM, no
// clock, no network (the clock is a parameter) — and unit-tested in
// web/tests/rollups.test.ts, per the node --test pattern. The DOM
// layer is thin and untested, like the rest of the page.

import type {
  Client,
  DigestRollup,
  Report,
  ReportPercentiles,
} from "./api.js";

/* ---- window presets ---------------------------------------------------- */

export type RollupWindowKey = "24h" | "7d" | "30d" | "all";

export const ROLLUP_WINDOWS: RollupWindowKey[] = ["24h", "7d", "30d", "all"];

const WINDOW_HOURS: Record<RollupWindowKey, number> = {
  "24h": 24,
  "7d": 168,
  "30d": 720,
  all: 0,
};

// windowStartMs — the preset's start instant as ms: now minus the
// preset's span; null for "all" (no window). The client-side twin of
// windowSince (which formats this for the rollup endpoints' since
// parameter) — shared by the views that window client-side data
// (the timeline, LIA-545). Pure: the clock is the parameter.
export function windowStartMs(w: RollupWindowKey, nowMs: number): number | null {
  const hours = WINDOW_HOURS[w];
  if (hours === 0) return null;
  return nowMs - hours * 3600 * 1000;
}

// windowSince — the preset's RFC3339 UTC `since` (seconds precision,
// the windowQuery contract). "all" is undefined (the route's absent
// since = full history). Pure: the clock is the parameter.
export function windowSince(w: RollupWindowKey, now: Date): string | undefined {
  const start = windowStartMs(w, now.getTime());
  if (start === null) return undefined;
  return new Date(start).toISOString().replace(/\.\d{3}Z$/, "Z");
}

// windowLabel — the preset's human scope line ("last 7d", "all time"):
// the digest/report heads carry their window so a window-scoped count
// and an all-time count never sit adjacent unlabeled (LIA-566). Pure.
export function windowLabel(w: RollupWindowKey): string {
  switch (w) {
    case "24h":
      return "last 24h";
    case "7d":
      return "last 7d";
    case "30d":
      return "last 30d";
    case "all":
      return "all time";
  }
}

/* ---- format helpers (pure) --------------------------------------------- */

// fmtHours — a duration in hours as a compact human string
// (LIA-562: the aside stats' raw float hours made this the page-wide
// convention — every duration in the stats block and the waiting-on
// lines formats through it).
//   < 1m   → whole seconds ("45s")
//   < 1h   → whole minutes ("45m")
//   < 100h → one decimal, trailing .0 dropped ("3h", "3.5h", "99.9h")
//   ≥ 100h → days + the remainder ("4d 3.5h")
// Rounding happens at the seconds floor, so a unit never over-runs its
// bucket (59.6s reads "1m", not "60s"); the tests pin the boundaries.
export function fmtHours(h: number): string {
  if (!isFinite(h) || h <= 0) return "0s";
  const s = Math.round(h * 3600);
  if (s < 60) return Math.max(1, s) + "s";
  const m = Math.round(s / 60);
  if (m < 60) return m + "m";
  const one = (x: number) => {
    const v = Math.round(x * 10) / 10;
    return (Number.isInteger(v) ? String(v) : v.toFixed(1)) ;
  };
  if (h < 100) return one(h) + "h";
  const d = Math.floor(h / 24);
  return d + "d " + one(h - d * 24) + "h";
}

/* ---- layout helpers (pure) --------------------------------------------- */

// seriesOf — a contiguous UTC-day series ending at `now`'s day, the
// missing days zero-filled (a quiet day is a zero bar, not a gap).
// `days` is the window length (≥ 1). Deterministic for a fixed `now`.
export function seriesOf(
  donePerDay: Record<string, number>,
  days: number,
  now: Date,
): { day: string; count: number }[] {
  const out: { day: string; count: number }[] = [];
  for (let i = days - 1; i >= 0; i--) {
    const d = new Date(Date.UTC(now.getUTCFullYear(), now.getUTCMonth(), now.getUTCDate()) - i * 86400 * 1000);
    const key = d.toISOString().slice(0, 10);
    out.push({ day: key, count: donePerDay[key] || 0 });
  }
  return out;
}

// stride — every Nth axis label when n labels would crowd: 1 while
// n ≤ 16, else ceil(n/16). Deterministic.
export function stride(n: number): number {
  return n <= 16 ? 1 : Math.ceil(n / 16);
}

// ranked — (label, value) rows sorted for a chart: value desc, then
// label asc (the deterministic tie-break). Zeros are kept (a zero
// count is shown, the by_status stability law).
export function ranked(
  entries: Record<string, number>,
): { label: string; value: number }[] {
  return Object.entries(entries)
    .map(([label, value]) => ({ label, value }))
    .sort((a, b) => (b.value - a.value || a.label.localeCompare(b.label)));
}

// pct — a value's bar width as a percentage of the max, one decimal
// (the max bar is always 100). All-zero input → all zeros.
export function pct(values: number[], i: number): number {
  const max = Math.max(...values, 0);
  if (max === 0) return 0;
  return Math.round((values[i] / max) * 1000) / 10;
}

const escXml = (s: string) =>
  s.replace(/&/g, "&amp;").replace(/</g, "&lt;").replace(/>/g, "&gt;").replace(/"/g, "&quot;");

// hbarSvg — horizontal bar rows (label left, value in a fixed right
// column: every value text right-aligns to the same x, zero rows
// included, so the value column never jumps row to row — LIA-566).
// The column right-aligns to the natural width's edge (LIA-870): the
// longest bar ends at 292, a 5-char value at 10px starts past 309 —
// the value never rides the bar edge. A zero value carries the quiet
// mark (kept — a zero is data — but de-emphasized).
// One <rect> per row; the bar width is pct(value) of W (the max bar),
// with a minimum visible width for non-zero counts (LIA-894): a count
// of 1-2 against a large max used to render as an unreadable sliver —
// the floor is MIN_BAR_W px; a zero stays a zero-width bar.
// A row's optional `cls` rides the rect's class list (LIA-894): the
// by-status chart wears the board's status hues (st-ready, st-done,
// …) instead of the page-wide violet; the vocabulary lives in the
// stylesheet, the caller only names the status.
// The svg is NATURAL-SIZED (no width=100% stretch: a stretched viewBox
// scales the text with the container and the labels overlap).
// Deterministic string for a fixed input (golden-tested).
export function hbarSvg(
  rows: { label: string; value: number; text?: string; cls?: string }[],
): string {
  const W = 190; // the max bar width
  const MIN_BAR_W = 3; // the minimum visible width of a non-zero bar (LIA-894)
  const H = 14; // the bar height
  const GAP = 10; // the gap between rows
  const LABEL_W = 96; // the label column
  const VB_W = 340; // the natural width — the value column ends here
  const total =
    rows.length * H + (rows.length - 1) * GAP + 4;
  const values = rows.map((r) => r.value);
  let y = 2;
  const parts = [
    '<svg viewBox="0 0 ' + VB_W + " " + total +
      '" width="' + VB_W + '" height="' + total +
      '" role="img" aria-label="' +
      escXml(rows.map((r) => r.label).join(", ")) +
      '">',
  ];
  for (let i = 0; i < rows.length; i++) {
    const r = rows[i];
    const w = r.value > 0 ? Math.max(pct(values, i) * (W / 100), MIN_BAR_W) : 0;
    parts.push(
      '<text x="' + LABEL_W + '" y="' + (y + H - 4) + '" text-anchor="end" class="rlbl">' + escXml(r.label) + "</text>",
      '<rect x="' + (LABEL_W + 6) + '" y="' + y + '" width="' + w + '" height="' + H + '" class="rbar' + (r.cls ? " " + r.cls : "") + '"/>',
      '<text x="' + (VB_W - 4) + '" y="' + (y + H - 4) + '" text-anchor="end" class="rval' + (r.value === 0 ? " rzero" : "") + '">' + escXml(r.text ?? String(r.value)) + "</text>",
    );
    y += H + GAP;
  }
  parts.push("</svg>");
  return parts.join("");
}

// vbarSvg — vertical bars over a day series (throughput). Every bar is
// drawn (a zero day is a 1px floor so the grid reads) and every bar
// carries its count above it (LIA-870): a day reads without a hover —
// a zero count rides the quiet mark. The axis label stride is
// stride(n). Deterministic string for a fixed input.
export function vbarSvg(days: { day: string; count: number }[]): string {
  const BW = 26; // the slot per bar (an MM-DD label at 8px fits one slot)
  const BH = 72; // the max bar height
  const LABEL_H = 14; // the axis label row
  const TOP = 12; // the count-label row above the bars (LIA-870)
  const W = days.length * BW + 4;
  const total = TOP + BH + LABEL_H + 4;
  const max = Math.max(...days.map((d) => d.count), 0);
  const s = stride(days.length);
  const parts = [
    '<svg viewBox="0 0 ' + W + " " + total + '" width="' + W + '" height="' + total + '" role="img" aria-label="done per day">',
  ];
  for (let i = 0; i < days.length; i++) {
    const d = days[i];
    const h = max === 0 ? 0 : (d.count / max) * BH;
    const x = 2 + i * BW + 3;
    const y = TOP + 2 + (BH - h);
    parts.push(
      '<rect x="' + x + '" y="' + y + '" width="' + (BW - 6) + '" height="' + Math.max(h, d.count > 0 ? 2 : 0) + '" class="rbar"/>',
      '<text x="' + (x + (BW - 6) / 2) + '" y="' + (y - 3) + '" text-anchor="middle" class="rval' + (d.count === 0 ? " rzero" : "") + '">' + d.count + "</text>",
    );
    if (i % s === 0) {
      parts.push(
        '<text x="' + (x + (BW - 6) / 2) + '" y="' + (total - 3) + '" text-anchor="middle" class="raxis">' + escXml(d.day.slice(5)) + "</text>",
      );
    }
  }
  parts.push("</svg>");
  return parts.join("");
}

/* ---- the completion forecast (LIA-746) ---------------------------------- */

// mulberry32 — the hand-rolled 32-bit PRNG (the no-new-deps law). The
// Go original (internal/report/forecast.go) implements the same
// recurrence; both sides pin the same stream constants in their tests
// (the cross-language parity law).
export function mulberry32(seed: number): () => number {
  let a = seed >>> 0;
  return function () {
    a = (a + 0x6d2b79f5) | 0;
    let t = a >>> 0;
    t = Math.imul(t ^ (t >>> 15), t | 1);
    t = (t + Math.imul(t ^ (t >>> 7), t | 61)) ^ t;
    return (t ^ (t >>> 14)) >>> 0;
  };
}

// The forecast's inputs, in the minimal shapes the page already has:
// the task rows (status + labels) and the workflow's status→role map.
// The Task and Workflow types carry these fields, so the page passes
// them through unchanged; the minimal interface keeps the pure
// function testable with plain objects.
export interface ForecastRow {
  status: string;
  labels: string[];
}

export interface ForecastWorkflow {
  statuses: { key: string; role: string }[];
}

export interface ForecastOptions {
  days: number; // the window length in days (the 28d default)
  until: Date; // the window's end — the only time in the function
  seed: number;
  trials: number;
  includeBacklog?: boolean;
}

export interface ForecastPoint {
  days: number;
  date: string; // the UTC date (YYYY-MM-DD): the window's end + days
}

export interface Forecast {
  w: number;
  byStatus: Record<string, number>;
  meanDailyRate: number;
  blocked: number;
  blockedOps: number;
  p50?: ForecastPoint;
  p80?: ForecastPoint;
  p95?: ForecastPoint;
  noWork?: boolean;
  reason?: string;
}

// forecastOf — the web mirror of internal/report.ComposeForecast: the
// seeded Monte Carlo projection of the finish date from the board's
// own completion history. The same laws as the Go original: no wall
// clock (the window is a parameter — same input + same seed ⇒ same
// output), fail-closed (a zero-rate window ⇒ no forecast, with the
// reason; W = 0 ⇒ "no committed work"), the per-trial seed law (trial
// i draws from mulberry32(seed + i) — the monotonicity in W is
// pointwise, not an accident of the mix), and the nearest-rank
// percentiles.
export function forecastOf(
  donePerDay: Record<string, number>,
  tasks: ForecastRow[],
  workflow: ForecastWorkflow | null | undefined,
  o: ForecastOptions,
): Forecast {
  const roles: Record<string, string> = {};
  if (workflow) for (const s of workflow.statuses) roles[s.key] = s.role;
  // W's scope law: the committed flow (ready + active + review +
  // blocked); the backlog (the start role) only when opted in.
  const byStatus: Record<string, number> = {
    ready: 0,
    active: 0,
    review: 0,
    blocked: 0,
  };
  let blockedOps = 0;
  let backlog = 0;
  for (const t of tasks) {
    const role = roles[t.status];
    if (role === "ready") byStatus.ready++;
    else if (role === "active") byStatus.active++;
    else if (role === "review") byStatus.review++;
    else if (role === "blocked") {
      byStatus.blocked++;
      if (t.labels.includes("ops")) blockedOps++;
    } else if (role === "start") backlog++;
  }
  let w = byStatus.ready + byStatus.active + byStatus.review + byStatus.blocked;
  if (o.includeBacklog) {
    byStatus.start = backlog;
    w += backlog;
  }
  const f: Forecast = {
    w,
    byStatus,
    meanDailyRate: 0,
    blocked: byStatus.blocked,
    blockedOps,
    // The full shape up front (the emitted JS drops the annotation, and
    // the tests type-check against the inferred shape — every property
    // must be visible at the declaration).
    p50: undefined,
    p80: undefined,
    p95: undefined,
    noWork: false,
    reason: "",
  };
  if (w === 0) {
    // No committed work: the answer is the sentence, not a number.
    // (Checked before the window: W = 0 needs no rate.)
    f.noWork = true;
    f.reason = "no committed work";
    return f;
  }
  // The window's days, oldest first (a missing day is zero).
  const u = o.until;
  const base = Date.UTC(u.getUTCFullYear(), u.getUTCMonth(), u.getUTCDate());
  const counts: number[] = [];
  let total = 0;
  for (let i = o.days - 1; i >= 0; i--) {
    const key = new Date(base - i * 86400000).toISOString().slice(0, 10);
    const c = donePerDay[key] || 0;
    counts.push(c);
    total += c;
  }
  if (total === 0) {
    // Fail-closed: no history, no rate, no number.
    f.reason = "no completions in the window — no rate to project from";
    return f;
  }
  f.meanDailyRate = Math.round((total / o.days) * 100) / 100;

  // The trials: each from its own seeded stream (the per-trial seed
  // law) — the draw count is the trial's finish, in days.
  const finishes: number[] = [];
  for (let i = 0; i < o.trials; i++) {
    const rng = mulberry32((o.seed + i) >>> 0);
    let acc = 0;
    let t = 0;
    while (acc < w) {
      t++;
      acc += counts[rng() % counts.length];
    }
    finishes.push(t);
  }
  finishes.sort((a, b) => a - b);
  // Nearest-rank (the report's percentile law, in integer math).
  const rank = (p: number): number => {
    const k = Math.floor(((p * finishes.length) + 99) / 100);
    const i = Math.min(Math.max(k, 1), finishes.length) - 1;
    return finishes[i];
  };
  const point = (days: number): ForecastPoint => ({
    days,
    date: new Date(base + days * 86400000).toISOString().slice(0, 10),
  });
  f.p50 = point(rank(50));
  f.p80 = point(rank(80));
  f.p95 = point(rank(95));
  return f;
}

/* ---- the page (DOM, thin) ------------------------------------------------ */

export interface RollupDeps {
  client: Client;
  board: string;
  el: (tag: string, text?: string | null, cls?: string) => HTMLElement;
  $: (id: string) => HTMLElement;
}

let WINDOW: RollupWindowKey = "7d";

function windowButtons(d: RollupDeps) {
  const box = d.$("rollups-window");
  box.replaceChildren();
  for (const w of ROLLUP_WINDOWS) {
    const b = d.el("button", w, "btn" + (w === WINDOW ? " on" : "")) as HTMLButtonElement;
    b.type = "button";
    b.title = "the rollup window: " + w;
    b.onclick = () => {
      WINDOW = w;
      renderRollups(d);
    };
    box.appendChild(b);
  }
}

// svgDiv — a div carrying one hand-rolled SVG (innerHTML: the SVG
// strings are built above from escaped data only).
const svgDiv = (markup: string): HTMLElement => {
  const n = document.createElement("div");
  n.className = "chart";
  n.innerHTML = markup;
  return n;
};

// chartCell — one cell of the chart grid (LIA-894): the dim scope
// label over its chart. The grid pairs the cells two-up above 1200px
// (the stylesheet's law); `wide` spans the full row (the throughput
// chart — 30 days of bars outgrow a half column and would otherwise
// hide a horizontal scroller).
function chartCell(label: string, markup: string, wide = false): HTMLElement {
  const cell = document.createElement("div");
  if (wide) cell.className = "chart-wide";
  const wrap = document.createElement("div");
  wrap.className = "dim";
  wrap.textContent = label;
  cell.appendChild(wrap);
  cell.appendChild(svgDiv(markup));
  return cell;
}

function digestSection(d: RollupDeps, r: DigestRollup) {
  const sec = d.$("rollups-digest");
  sec.replaceChildren();
  const until = r.window.until.slice(0, 16).replace("T", " ");
  // The chips count activity inside the window; the bars below are
  // the current state (all time). Each scope carries its label —
  // no two counts of the same name sit adjacent unlabeled (LIA-566).
  sec.appendChild(
    d.el("h3", "digest · " + windowLabel(WINDOW) + " · until " + until, "dim"),
  );
  const chips = d.el("div");
  chips.appendChild(d.el("span", "created " + r.created, "chip"));
  chips.appendChild(d.el("span", "done " + r.done, "chip"));
  chips.appendChild(d.el("span", "reviewed " + r.reviewed, "chip"));
  sec.appendChild(chips);
  // by-status bars (the current-state half of the digest) — the bars
  // wear the board's status hues (LIA-894): each row names its status,
  // the stylesheet carries the hue vocabulary. Unknown statuses keep
  // the default violet (no rule, no harm).
  const statusGrid = d.el("div", null, "chart-grid");
  statusGrid.appendChild(
    chartCell("current state (all time)",
      hbarSvg(ranked(r.by_status).map((s) => ({ label: s.label, value: s.value, cls: "st-" + s.label })))),
  );
  if (r.completed_by_agent) {
    const agents = ranked(r.completed_by_agent);
    if (agents.length) {
      statusGrid.appendChild(
        chartCell("completed by agent (terminal rows · all time)",
          hbarSvg(agents.map((a) => ({ label: a.label, value: a.value })))),
      );
    }
  }
  sec.appendChild(statusGrid);
  if (r.oldest_open)
    sec.appendChild(
      d.el("div", "oldest open (all time): " + r.oldest_open.key + " (" + fmtHours(r.oldest_open.age_h) + ")", "att"),
    );
}

function percentileRows(p: ReportPercentiles, name: string): { label: string; value: number; text: string }[] {
  return [
    { label: name + " p50", value: p.p50_h, text: fmtHours(p.p50_h) },
    { label: name + " p90", value: p.p90_h, text: fmtHours(p.p90_h) },
  ];
}

function reportSection(d: RollupDeps, r: Report) {
  const sec = d.$("rollups-report");
  sec.replaceChildren();
  sec.appendChild(d.el("h3", "report · " + windowLabel(WINDOW), "dim"));
  const chips = d.el("div");
  chips.appendChild(d.el("span", "done " + r.done, "chip"));
  chips.appendChild(d.el("span", "cancelled " + r.cancelled, "chip"));
  sec.appendChild(chips);

  // Throughput by UTC day (the window's worth, zero-filled) and the
  // board-level lead/cycle percentiles, in the chart grid (LIA-894):
  // the throughput chart spans the full row (a 30-day series outgrows
  // a half column), lead/cycle takes one.
  const days = seriesOf(
    r.done_per_day,
    WINDOW === "24h" ? 1 : WINDOW === "7d" ? 7 : WINDOW === "30d" ? 30 : 30,
    new Date(r.window.until),
  );
  const grid = d.el("div", null, "chart-grid");
  grid.appendChild(
    chartCell("throughput (done per UTC day)", vbarSvg(days), true),
  );
  const rows = [
    ...percentileRows(r.lead, "lead"),
    ...percentileRows(r.cycle, "cycle"),
  ];
  grid.appendChild(
    chartCell(
      "lead / cycle · n " + r.lead.n + (r.lead.n === r.cycle.n ? "" : " / n " + r.cycle.n),
      hbarSvg(rows),
    ),
  );
  sec.appendChild(grid);

  // The per-agent breakdown (by_agent) stays on the REST/CLI faces —
  // the page carries the acceptance set: throughput, lead/cycle
  // p50/p90, the oldest waiting row.

  if (r.oldest_waiting)
    sec.appendChild(
      d.el(
        "div",
        "oldest waiting: " + r.oldest_waiting.key + " (" + r.oldest_waiting.status + ", " + fmtHours(r.oldest_waiting.age_h) + ")",
        "att",
      ),
    );
}

/* ---- the scorecard (LIA-747) -------------------------------------------- */

// ScorecardRow is one agent's scorecard row as rendered cells — the
// pure half of the scorecard section (no DOM, no clock): the
// hand-computed quality numbers, the "n/a" cells on a no-gate board
// (the gate law — never a fabricated 100%), and the current load.
export interface ScorecardRow {
  agent: string;
  done: string;
  kicks: string;
  fails: string;
  firstPass: string;
  unreviewed: string;
  cycle: string;
  held: string;
  inReview: string;
  oldest: string;
}

// scorecardRows — the per-agent scorecard as table rows, agents sorted
// (the deterministic rendering law). The quality cells are "n/a" on a
// no-gate board; the low-sample mark rides the first-pass cell (the
// rate lives there).
export function scorecardRows(
  sc: { gated: boolean; by_agent?: Record<string, {
    done: number;
    kicks?: number;
    fail_verdicts?: number;
    judged?: number;
    first_pass?: number;
    first_pass_rate?: number;
    unreviewed_at_done?: number;
    low_sample?: boolean;
    cycle: { n: number; p50_h: number; p90_h: number };
    held: number;
    in_review: number;
    oldest_held?: { key: string; age_h: number };
  }> } | null | undefined,
): ScorecardRow[] {
  if (!sc || !sc.by_agent) return [];
  const names = Object.keys(sc.by_agent).sort();
  return names.map((name) => {
    const a = sc.by_agent![name];
    const q = (v: number | undefined): string =>
      sc.gated ? String(v ?? 0) : "n/a";
    let firstPass: string;
    if (!sc.gated) {
      firstPass = "n/a";
    } else if ((a.judged ?? 0) > 0) {
      firstPass =
        String(a.first_pass ?? 0) + "/" + String(a.judged) +
        (a.first_pass_rate != null
          ? " (" + a.first_pass_rate.toFixed(2) + "%)"
          : " (n/a)");
      if (a.low_sample) firstPass += " · low sample";
    } else {
      firstPass = "0/0 (n/a)" + (a.low_sample ? " · low sample" : "");
    }
    const cycle =
      a.cycle.n === 0
        ? "none"
        : "p50 " + fmtHours(a.cycle.p50_h) + " · p90 " + fmtHours(a.cycle.p90_h);
    return {
      agent: name,
      done: String(a.done),
      kicks: q(a.kicks),
      fails: q(a.fail_verdicts),
      firstPass,
      unreviewed: q(a.unreviewed_at_done),
      cycle,
      held: String(a.held),
      inReview: String(a.in_review),
      oldest: a.oldest_held
        ? a.oldest_held.key + " (" + fmtHours(a.oldest_held.age_h) + ")"
        : "—",
    };
  });
}

// scorecardSection — the scorecard block on the rollups page: a
// hand-rolled table (the per-agent grid is a table's shape, not a
// chart's). The data is the report's own response (the scorecard rides
// the report rollup — no new endpoint); the section element is created
// on first render (the static page markup has no slot for it —
// board.html stays untouched).
function scorecardSection(d: RollupDeps, r: Report) {
  const body = d.$("rollups-body");
  let sec = document.getElementById("rollups-scorecard") as HTMLElement | null;
  if (!sec) {
    sec = document.createElement("section");
    sec.id = "rollups-scorecard";
    body.appendChild(sec);
  }
  sec.replaceChildren();
  const label =
    "scorecard · " + windowLabel(WINDOW) +
    (r.scorecard && !r.scorecard.gated ? " · no review gate — quality n/a" : "");
  sec.appendChild(d.el("h3", label, "dim"));
  const rows = scorecardRows(r.scorecard);
  if (rows.length === 0) {
    sec.appendChild(d.el("div", "no agents on the scorecard", "dim"));
    return;
  }
  const table = document.createElement("table");
  table.style.borderCollapse = "collapse";
  table.style.width = "100%";
  const styleCell = (c: HTMLElement) => {
    c.style.border = "1px solid #333";
    c.style.padding = "2px 8px";
    c.style.fontSize = "13px";
  };
  const head = document.createElement("tr");
  for (const h of [
    "agent", "done", "kicks", "fails", "first-pass", "unreviewed",
    "cycle", "held", "in-review", "oldest held",
  ]) {
    const th = document.createElement("th");
    th.textContent = h;
    styleCell(th);
    head.appendChild(th);
  }
  table.appendChild(head);
  for (const row of rows) {
    const tr = document.createElement("tr");
    for (const v of [
      row.agent, row.done, row.kicks, row.fails, row.firstPass,
      row.unreviewed, row.cycle, row.held, row.inReview, row.oldest,
    ]) {
      const td = document.createElement("td");
      td.textContent = v;
      styleCell(td);
      tr.appendChild(td);
    }
    table.appendChild(tr);
  }
  sec.appendChild(table);
}

// forecastSection — the forecast block (LIA-746): the completion
// forecast over the board's own last-28-day history. The data is the
// existing reads (no new endpoints): the 28-day report (the rate
// series), the board (the workflow's role map), and the task list (the
// W breakdown). The page's own now is the window's end. The section
// element is created on first render (the static page markup has no
// slot for it — board.html stays untouched).
const FORECAST_DAYS = 28;
const FORECAST_SEED = 1;
const FORECAST_TRIALS = 10000;

async function allForecastTasks(d: RollupDeps): Promise<ForecastRow[]> {
  const out: ForecastRow[] = [];
  let cursor: string | undefined;
  for (let page = 0; page < 20; page++) {
    const p = await d.client.listTasks(d.board, 200, cursor);
    out.push(...(p.items || []));
    cursor = p.next_cursor;
    if (!cursor || !(p.items || []).length) break;
  }
  return out;
}

async function forecastSection(d: RollupDeps) {
  const body = d.$("rollups-body");
  let sec = document.getElementById("rollups-forecast") as HTMLElement | null;
  if (!sec) {
    sec = document.createElement("section");
    sec.id = "rollups-forecast";
    body.appendChild(sec);
  }
  sec.replaceChildren();
  sec.appendChild(d.el("h3", "forecast · last " + FORECAST_DAYS + "d · seed " + FORECAST_SEED, "dim"));
  const until = new Date();
  const since = new Date(until.getTime() - FORECAST_DAYS * 86400000).toISOString().replace(/\.\d{3}Z$/, "Z");
  const [rep, board, tasks] = await Promise.allSettled([
    d.client.report(d.board, since),
    d.client.getBoard(d.board),
    allForecastTasks(d),
  ]);
  const fail = (r: { status: string; reason?: unknown }) => {
    sec.replaceChildren(
      d.el("div", "forecast: " + String((r.reason as Error)?.message ?? r.reason), "err"),
    );
  };
  if (rep.status === "rejected") {
    fail(rep);
    return;
  }
  if (board.status === "rejected") {
    fail(board);
    return;
  }
  if (tasks.status === "rejected") {
    fail(tasks);
    return;
  }
  const f = forecastOf(
    rep.value.done_per_day,
    tasks.value,
    board.value.workflow,
    {
      days: FORECAST_DAYS,
      until: new Date(rep.value.window.until),
      seed: FORECAST_SEED,
      trials: FORECAST_TRIALS,
    },
  );
  if (f.noWork) {
    sec.appendChild(d.el("div", "no committed work (W = 0)", "dim"));
    return;
  }
  if (f.reason) {
    sec.appendChild(d.el("div", "no forecast: " + f.reason, "att"));
    return;
  }
  const chips = d.el("div");
  chips.appendChild(d.el("span", "W " + f.w, "chip"));
  chips.appendChild(d.el("span", "mean " + f.meanDailyRate.toFixed(2) + "/day", "chip"));
  sec.appendChild(chips);
  if (f.blocked > 0)
    sec.appendChild(
      d.el(
        "div",
        "caveat: " + f.blocked + " blocked (" + f.blockedOps + " ops-labeled) — blocked rows may not clear at the historical rate",
        "att",
      ),
    );
  sec.appendChild(
    d.el(
      "div",
      "p50 " + f.p50!.days + "d → " + f.p50!.date +
        " · p80 " + f.p80!.days + "d → " + f.p80!.date +
        " · p95 " + f.p95!.days + "d → " + f.p95!.date,
    ),
  );
}

// renderRollups — fetch both rollups for the current window and render
// the sections. Transient (an auth failure is handled by the page's
// shared error path elsewhere): a failed fetch shows the reason, like
// the other refreshers.
export async function renderRollups(d: RollupDeps): Promise<void> {
  windowButtons(d);
  const since = windowSince(WINDOW, new Date());
  const [dig, rep] = await Promise.allSettled([
    d.client.digest(d.board, since),
    d.client.report(d.board, since),
  ]);
  if (dig.status === "rejected") {
    const box = d.$("rollups-digest");
    box.replaceChildren(d.el("div", "digest: " + String((dig.reason as Error)?.message ?? dig.reason), "err"));
  } else digestSection(d, dig.value);
  if (rep.status === "rejected") {
    const box = d.$("rollups-report");
    box.replaceChildren(d.el("div", "report: " + String((rep.reason as Error)?.message ?? rep.reason), "err"));
  } else {
    reportSection(d, rep.value);
    scorecardSection(d, rep.value);
  }
  await forecastSection(d);
}
