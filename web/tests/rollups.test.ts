/**
 * Unit tests for the rollups view's layout and format helpers
 * (LIA-443): the pure functions behind the portal's digest/report
 * rendering — window presets, duration formatting, the day series,
 * the label stride, the ranking, the bar width, and the two SVG
 * builders (deterministic strings, the golden-export law in miniature).
 * Runtime import points at the EMITTED dist/ (the exact bytes the
 * binary serves — npm run build first), like the other suites.
 */
import { test } from "node:test";
import assert from "node:assert/strict";
import {
  fmtHours,
  forecastOf,
  hbarSvg,
  mulberry32,
  pct,
  ranked,
  scorecardRows,
  seriesOf,
  stride,
  vbarSvg,
  windowLabel,
  windowSince,
  windowStartMs,
  ROLLUP_WINDOWS,
} from "../dist/rollups.js";

const NOW = new Date("2026-11-22T14:05:30Z");

test("window presets: the hour span and the RFC3339 shape", () => {
  assert.deepEqual(ROLLUP_WINDOWS, ["24h", "7d", "30d", "all"]);
  assert.equal(windowSince("all", NOW), undefined);
  assert.equal(windowSince("24h", NOW), "2026-11-21T14:05:30Z");
  assert.equal(windowSince("7d", NOW), "2026-11-15T14:05:30Z");
  assert.equal(windowSince("30d", NOW), "2026-10-23T14:05:30Z");
  // seconds precision, no fractional part (the windowQuery contract).
  for (const w of ["24h", "7d", "30d"])
    assert.ok(!windowSince(w as "24h", NOW)!.includes("."));
});

test("windowLabel: the scope line per preset (LIA-566)", () => {
  assert.equal(windowLabel("24h"), "last 24h");
  assert.equal(windowLabel("7d"), "last 7d");
  assert.equal(windowLabel("30d"), "last 30d");
  assert.equal(windowLabel("all"), "all time");
});

test("windowStartMs: the preset's start instant in ms, null for all", () => {
  assert.equal(windowStartMs("all", NOW.getTime()), null);
  assert.equal(windowStartMs("24h", NOW.getTime()), NOW.getTime() - 86_400_000);
  assert.equal(windowStartMs("7d", NOW.getTime()), NOW.getTime() - 7 * 86_400_000);
  assert.equal(windowStartMs("30d", NOW.getTime()), NOW.getTime() - 30 * 86_400_000);
});

// The seconds bucket and the zero floor are LIA-562's: the stats
// panel's raw float hours format through fmtHours page-wide.
test("fmtHours: seconds/minutes below an hour, one decimal below 100h, days above", () => {
  assert.equal(fmtHours(0), "0s");
  assert.equal(fmtHours(-5), "0s");
  assert.equal(fmtHours(Infinity), "0s");
  // the seconds bucket: whole seconds, sub-second rounds up.
  assert.equal(fmtHours(1 / 3600), "1s");
  assert.equal(fmtHours(0.0001), "1s");
  assert.equal(fmtHours(59 / 3600), "59s");
  assert.equal(fmtHours(0.004), "14s"); // 14.4s, no more float
  // the minute/hour boundary: a unit never over-runs its bucket.
  assert.equal(fmtHours((60 - 0.4) / 3600), "1m"); // 59.6s is 1m, not 60s
  assert.equal(fmtHours(1 / 60), "1m");
  assert.equal(fmtHours(0.75), "45m");
  assert.equal(fmtHours(59 / 60), "59m");
  assert.equal(fmtHours(59.9 / 60), "1h"); // 59.9m is 1h, not 60m
  assert.equal(fmtHours(1), "1h");
  // hours: one decimal, trailing .0 dropped.
  assert.equal(fmtHours(3), "3h");
  assert.equal(fmtHours(3.45), "3.5h");
  assert.equal(fmtHours(3.44), "3.4h");
  // the hour/day threshold: 100h (the page's standing convention).
  assert.equal(fmtHours(99.99), "100h");
  assert.equal(fmtHours(100), "4d 4h");
  assert.equal(fmtHours(120.5), "5d 0.5h");
});

test("seriesOf: contiguous UTC days ending today, zeros filled", () => {
  const s = seriesOf({ "2026-11-21": 2, "2026-11-20": 1 }, 4, NOW);
  assert.deepEqual(s, [
    { day: "2026-11-19", count: 0 },
    { day: "2026-11-20", count: 1 },
    { day: "2026-11-21", count: 2 },
    { day: "2026-11-22", count: 0 },
  ]);
  // a count outside the series is ignored (the window does the cut).
  assert.deepEqual(seriesOf({ "2020-01-01": 9 }, 1, NOW), [
    { day: "2026-11-22", count: 0 },
  ]);
});

test("stride: every label up to 16 bars, then one per 16", () => {
  assert.equal(stride(1), 1);
  assert.equal(stride(16), 1);
  assert.equal(stride(17), 2);
  assert.equal(stride(30), 2);
  assert.equal(stride(32), 2);
  assert.equal(stride(33), 3);
});

test("ranked: value desc, label asc on the tie, zeros kept", () => {
  assert.deepEqual(ranked({ b: 2, a: 5, c: 2, z: 0 }), [
    { label: "a", value: 5 },
    { label: "b", value: 2 },
    { label: "c", value: 2 },
    { label: "z", value: 0 },
  ]);
});

test("pct: the max bar is 100, all-zero is all zeros", () => {
  assert.deepEqual(pct([0, 10, 5], 1), 100);
  assert.equal(pct([0, 10, 5], 2), 50);
  assert.equal(pct([3, 3], 0), 100);
  assert.deepEqual(pct([0, 0], 0), 0);
});

test("hbarSvg: one rect per row, the max bar full width, data escaped", () => {
  const s = hbarSvg([
    { label: "ready", value: 2 },
    { label: 'in <"progress">', value: 8 },
  ]);
  assert.equal(s.match(/<rect /g)!.length, 2);
  // the max row (8) fills W=190.
  assert.ok(s.includes('width="190"'));
  // the 2/8 row is 25% of 190.
  assert.ok(s.includes('width="47.5"'));
  // the label is XML-escaped, and the aria-label joins the names.
  assert.ok(s.includes("in &lt;&quot;progress&quot;&gt;"));
  assert.ok(s.includes('aria-label="ready, in &lt;&quot;progress&quot;&gt;"'));
  // zero value: a zero-width bar (shown, not dropped) carrying the
  // quiet mark (LIA-870: a zero is data — the row stays — but it
  // recedes; no empty stub shouting at the reader).
  const z = hbarSvg([{ label: "x", value: 0 }]);
  assert.ok(z.includes('width="0"'));
  assert.ok(z.includes('class="rval rzero"'));
  // LIA-566: every value text sits in the same fixed right column -
  // zero rows included, so the value column never jumps row to row.
  // LIA-870: the column right-aligns to the natural width's edge
  // (x=336), clear of the max bar's end (292) — the value never
  // rides the bar edge.
  const mixed = hbarSvg([
    { label: "a", value: 5 },
    { label: "b", value: 0 },
  ]);
  const xs = [...mixed.matchAll(/<text x="(\d+)" y="\d+" text-anchor="end" class="rval[^"]*"/g)].map(
    (m) => m[1],
  );
  assert.deepEqual(xs, ["336", "336"]);
  // LIA-894: a non-zero count never renders as a sliver — the bar
  // carries a minimum visible width (3px); a zero stays zero-width.
  // 1/1000 of W=190 is 0.19px; the floor lifts it to 3.
  const sliver = hbarSvg([
    { label: "tiny", value: 1 },
    { label: "big", value: 1000 },
  ]);
  assert.ok(sliver.includes('width="3"'), "the minimum visible bar width");
  assert.ok(!sliver.includes('width="0"'), "no zero-width bar among non-zero rows");
  const z2 = hbarSvg([{ label: "x", value: 0 }, { label: "y", value: 7 }]);
  assert.ok(z2.includes('width="0"'), "a zero row stays zero-width beside non-zero rows");
  // LIA-894: a row's cls rides the rect's class list — the status-hued
  // bars name the status; the hue vocabulary lives in the stylesheet.
  const hues = hbarSvg([{ label: "done", value: 3, cls: "st-done" }]);
  assert.ok(hues.includes('class="rbar st-done"'));
  // no cls: the rect keeps the bare base class (the other charts').
  assert.ok(hues.includes('class="rval"') && !hues.includes('class="rbar "'));
  const plain = hbarSvg([{ label: "agent", value: 3 }]);
  assert.ok(plain.includes('class="rbar"/>'));
});

test("vbarSvg: one rect per day, count above every bar, axis labels at the stride, deterministic", () => {
  const days = seriesOf(
    { "2026-11-19": 3, "2026-11-21": 1 },
    4,
    new Date("2026-11-22T00:00:00Z"),
  );
  const s = vbarSvg(days);
  assert.equal(s.match(/<rect /g)!.length, 4);
  // LIA-870: every bar carries its count above it (the zero-filled
  // series 11-19..11-22 reads 3, 0, 1, 0) — and stride(4) = 1 adds
  // the four axis labels: eight text runs.
  assert.equal(s.match(/<text /g)!.length, 8);
  assert.ok(s.includes('class="rval">3</text>'), "the day's count rides its bar");
  assert.ok(s.includes('class="rval rzero">0</text>'), "a zero day's count recedes");
  // 32 bars → stride 2: sixteen axis labels + thirty-two counts.
  const many = seriesOf({}, 32, new Date("2026-11-22T00:00:00Z"));
  assert.equal(vbarSvg(many).match(/<text /g)!.length, 48);
  // the same input renders the same bytes.
  assert.equal(vbarSvg(days), vbarSvg(days));
});

/* ---- the scorecard (LIA-747) ------------------------------------------ */

// The report's scorecard as the web receives it (the Go JSON shape).
// A local annotation: the emitted dist has no declarations, and the
// rows' cells are asserted against this shape, not the inferred one.
type FxAgent = {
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
};
type FxScorecard = { gated: boolean; by_agent?: Record<string, FxAgent> };
type FxRow = {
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
};

test("scorecardRows: gated board — sorted agents, the quality cells, the low-sample mark on the rate cell", () => {
  const sc: FxScorecard = {
    gated: true,
    by_agent: {
      zed: {
        done: 1,
        kicks: 0,
        fail_verdicts: 0,
        judged: 1,
        first_pass: 1,
        first_pass_rate: 100,
        unreviewed_at_done: 0,
        low_sample: true,
        cycle: { n: 1, p50_h: 12, p90_h: 12 },
        held: 1,
        in_review: 0,
        oldest_held: { key: "Z-9", age_h: 30.5 },
      },
      amy: {
        done: 2,
        kicks: 1,
        fail_verdicts: 1,
        judged: 1,
        first_pass: 0,
        first_pass_rate: 0,
        unreviewed_at_done: 1,
        low_sample: true,
        cycle: { n: 2, p50_h: 52, p90_h: 70 },
        held: 0,
        in_review: 1,
      },
    },
  };
  const rows = scorecardRows(sc) as FxRow[];
  assert.deepEqual(
    rows.map((r) => r.agent),
    ["amy", "zed"], // sorted, not insertion order
  );
  assert.deepEqual(rows[0], {
    agent: "amy",
    done: "2",
    kicks: "1",
    fails: "1",
    firstPass: "0/1 (0.00%) · low sample",
    unreviewed: "1",
    cycle: "p50 52h · p90 70h",
    held: "0",
    inReview: "1",
    oldest: "—",
  });
  assert.deepEqual(rows[1], {
    agent: "zed",
    done: "1",
    kicks: "0",
    fails: "0",
    firstPass: "1/1 (100.00%) · low sample",
    unreviewed: "0",
    cycle: "p50 12h · p90 12h",
    held: "1",
    inReview: "0",
    oldest: "Z-9 (30.5h)",
  });
});

test("scorecardRows: no-gate board — the quality cells are n/a, never a fabricated 100%", () => {
  const sc: FxScorecard = {
    gated: false,
    by_agent: {
      amy: {
        done: 2,
        cycle: { n: 2, p50_h: 52, p90_h: 70 },
        held: 0,
        in_review: 1,
      },
    },
  };
  assert.deepEqual(scorecardRows(sc) as FxRow[], [
    {
      agent: "amy",
      done: "2",
      kicks: "n/a",
      fails: "n/a",
      firstPass: "n/a",
      unreviewed: "n/a",
      cycle: "p50 52h · p90 70h",
      held: "0",
      inReview: "1",
      oldest: "—",
    },
  ]);
});

test("scorecardRows: judged 0 — the rate cell is n/a; the low-sample mark still rides it", () => {
  const sc: FxScorecard = {
    gated: true,
    by_agent: {
      bob: {
        done: 0,
        kicks: 1,
        judged: 0,
        low_sample: true,
        cycle: { n: 0, p50_h: 0, p90_h: 0 },
        held: 0,
        in_review: 0,
      },
      carol: {
        done: 0,
        judged: 0,
        cycle: { n: 0, p50_h: 0, p90_h: 0 },
        held: 0,
        in_review: 0,
      },
    },
  };
  const rows = scorecardRows(sc) as FxRow[];
  assert.equal(rows[0].firstPass, "0/0 (n/a) · low sample");
  assert.equal(rows[0].cycle, "none"); // no dones, no cycle
  assert.equal(rows[1].firstPass, "0/0 (n/a)"); // no mark without low_sample
});

test("scorecardRows: no scorecard, no agents — an empty table", () => {
  assert.deepEqual(scorecardRows(null), []);
  assert.deepEqual(scorecardRows(undefined), []);
  assert.deepEqual(scorecardRows({ gated: true } as FxScorecard), []);
  assert.deepEqual(scorecardRows({ gated: true, by_agent: {} }), []);
});

/* ---- the completion forecast (LIA-746) ---------------------------------- */

// The emitted dist/ drops the TS annotations (the tests type-check the
// INFERRED shape of the JS). The forecast's projection fields are
// assigned after the object literal, so the inference types them as
// `undefined` — and `!` on that is `never`, which rejects property
// access. The documented shape (the one the Forecast interface in
// src/rollups.ts declares) is restated here as the annotation the
// assertions read against.
type Fc = {
  w: number;
  byStatus: Record<string, number>;
  meanDailyRate: number;
  blocked: number;
  blockedOps: number;
  p50?: { days: number; date: string };
  p80?: { days: number; date: string };
  p95?: { days: number; date: string };
  noWork?: boolean;
  reason?: string;
};

// The cross-language parity pin: the first five draws of seed 1 — the
// SAME constants the Go test pins (internal/report/forecast_test.go,
// TestMulberry32StreamPin). The JS mirror and the Go original must draw
// the same stream (the hand-rolled PRNG law).
test("mulberry32: the pinned stream (parity with the Go original)", () => {
  const rng = mulberry32(1);
  assert.deepEqual(
    [rng(), rng(), rng(), rng(), rng()],
    [2693262067, 11749833, 2265367787, 4213581821, 4159151403],
  );
});

// A 28-day window ending 2026-12-07: the day keys the forecast expects.
const F_UNTIL = new Date("2026-12-07T00:00:00Z");
const F_BASE = Date.UTC(2026, 11, 7);
function fDays(counts: number[]): Record<string, number> {
  const out: Record<string, number> = {};
  for (let i = 0; i < counts.length; i++)
    out[new Date(F_BASE - (counts.length - 1 - i) * 86400000).toISOString().slice(0, 10)] = counts[i];
  return out;
}

// The window-construction pin (the cross-language parity law):
// forecastOf reads exactly `days` calendar days ending at `until` —
// a completion on the (days+1)th day back is outside the window and
// must not enter the total. The CLI's window construction is pinned to
// the same day range (internal/cli/report_forecast_test.go).
test("forecast: the window reads exactly `days` days (the parity law)", () => {
  const done: Record<string, number> = {
    // The 29th day back (2026-11-09): outside the 28-day window.
    "2026-11-09": 5,
  };
  // The 28 window days (2026-11-10 .. 2026-12-07): one completion each.
  for (const [k] of Object.entries(fDays(Array(28).fill(1)))) done[k] = 1;
  const wf = { statuses: [{ key: "in_progress", role: "active" }] };
  const tasks = Array.from({ length: 3 }, () => ({ status: "in_progress", labels: [] }));
  const f: Fc = forecastOf(done, tasks, wf, { days: 28, until: F_UNTIL, seed: 1, trials: 100 });
  // total = 28 (the 29th day's 5 completions are not read), divisor 28.
  assert.equal(f.meanDailyRate, 1);
});

test("forecast: the hand-verified constant rate (2/day, W=10 ⇒ 5 days)", () => {
  const done = fDays(Array(28).fill(2));
  const wf = { statuses: [{ key: "in_progress", role: "active" }] };
  const tasks = Array.from({ length: 10 }, () => ({ status: "in_progress", labels: [] }));
  const f: Fc = forecastOf(done, tasks, wf, { days: 28, until: F_UNTIL, seed: 1, trials: 10000 });
  assert.equal(f.w, 10);
  assert.equal(f.meanDailyRate, 2);
  assert.equal(f.p50!.days, 5);
  assert.equal(f.p80!.days, 5);
  assert.equal(f.p95!.days, 5);
  // the date is the window's end + the days.
  assert.equal(f.p50!.date, "2026-12-12");
  // the degenerate case: one draw covers W = 1.
  const f1: Fc = forecastOf(done, [tasks[0]], wf, { days: 28, until: F_UNTIL, seed: 1, trials: 100 });
  assert.equal(f1.p50!.days, 1);
  assert.equal(f1.p50!.date, "2026-12-08");
});

test("forecast: the seeded pin (mixed fixture, parity with the Go original)", () => {
  // day i carries (i*7)%5 completions, W = 20, seed 1, 10000 trials —
  // the same fixture and the same pinned values the Go test carries
  // (the cross-language parity law: the mirrors must agree).
  const done = fDays(Array.from({ length: 28 }, (_, i) => (i * 7) % 5));
  const wf = {
    statuses: [
      { key: "ready", role: "ready" },
      { key: "in_progress", role: "active" },
    ],
  };
  const tasks = [
    ...Array.from({ length: 8 }, () => ({ status: "ready", labels: [] })),
    ...Array.from({ length: 12 }, () => ({ status: "in_progress", labels: [] })),
  ];
  const f: Fc = forecastOf(done, tasks, wf, { days: 28, until: F_UNTIL, seed: 1, trials: 10000 });
  assert.equal(f.meanDailyRate, 2); // 53 over 28 days, two decimals
  assert.equal(f.p50!.days, 10);
  assert.equal(f.p80!.days, 12);
  assert.equal(f.p95!.days, 15);
  assert.equal(f.p50!.date, "2026-12-17");
});

test("forecast: fail-closed — zero rate, no work, the refusals", () => {
  const wf = { statuses: [{ key: "in_progress", role: "active" }] };
  const tasks = [{ status: "in_progress", labels: [] }];
  // zero completions in the window: no forecast, with the reason.
  const f0: Fc = forecastOf({}, tasks, wf, { days: 28, until: F_UNTIL, seed: 1, trials: 100 });
  assert.equal(f0.reason, "no completions in the window — no rate to project from");
  assert.equal(f0.p50, undefined);
  // W = 0: the sentence, not a number (no rate needed).
  const f1: Fc = forecastOf(fDays(Array(28).fill(2)), [], wf, { days: 28, until: F_UNTIL, seed: 1, trials: 100 });
  assert.equal(f1.noWork, true);
  assert.equal(f1.reason, "no committed work");
  assert.equal(f1.p50, undefined);
  // an unknown status is not work (the workflow is the source of truth).
  const f2: Fc = forecastOf(fDays(Array(28).fill(2)), [{ status: "mystery", labels: [] }], wf, {
    days: 28,
    until: F_UNTIL,
    seed: 1,
    trials: 100,
  });
  assert.equal(f2.noWork, true);
});

test("forecast: monotonic in W (the per-trial seed law, pointwise)", () => {
  // Same window, same seed ⇒ the same draw sequence per trial: more
  // work never forecasts earlier, on every percentile.
  const done = fDays(Array.from({ length: 28 }, (_, i) => (i * 5) % 4));
  const wf = { statuses: [{ key: "in_progress", role: "active" }] };
  const opt = { days: 28, until: F_UNTIL, seed: 1, trials: 500 };
  const a: Fc = forecastOf(done, Array.from({ length: 5 }, () => ({ status: "in_progress", labels: [] })), wf, opt);
  const b: Fc = forecastOf(done, Array.from({ length: 15 }, () => ({ status: "in_progress", labels: [] })), wf, opt);
  assert.ok(a.p50!.days <= b.p50!.days, "p50");
  assert.ok(a.p80!.days <= b.p80!.days, "p80");
  assert.ok(a.p95!.days <= b.p95!.days, "p95");
});

test("forecast: deterministic (same input + seed ⇒ same output)", () => {
  const done = fDays(Array.from({ length: 28 }, (_, i) => (i * 7) % 5));
  const wf = { statuses: [{ key: "ready", role: "ready" }] };
  const tasks = Array.from({ length: 7 }, () => ({ status: "ready", labels: [] }));
  const o = { days: 28, until: F_UNTIL, seed: 7, trials: 300 };
  const a: Fc = forecastOf(done, tasks, wf, o);
  const b: Fc = forecastOf(done, tasks, wf, o);
  assert.deepEqual(a, b);
});

test("forecast: the scope law — the backlog is opt-in", () => {
  const wf = {
    statuses: [
      { key: "backlog", role: "start" },
      { key: "ready", role: "ready" },
    ],
  };
  const done = fDays(Array(28).fill(1));
  const tasks = [
    { status: "ready", labels: [] },
    { status: "backlog", labels: [] },
    { status: "backlog", labels: [] },
  ];
  const off: Fc = forecastOf(done, tasks, wf, { days: 28, until: F_UNTIL, seed: 1, trials: 100 });
  assert.equal(off.w, 1);
  assert.deepEqual(off.byStatus, { ready: 1, active: 0, review: 0, blocked: 0 });
  const on: Fc = forecastOf(done, tasks, wf, { days: 28, until: F_UNTIL, seed: 1, trials: 100, includeBacklog: true });
  assert.equal(on.w, 3);
  assert.deepEqual(on.byStatus, { ready: 1, active: 0, review: 0, blocked: 0, start: 2 });
});

test("forecast: the caveat counts (blocked, of which ops-labeled)", () => {
  const wf = {
    statuses: [
      { key: "in_progress", role: "active" },
      { key: "blocked", role: "blocked" },
    ],
  };
  const done = fDays(Array(28).fill(1));
  const tasks = [
    { status: "in_progress", labels: [] },
    { status: "blocked", labels: ["ops"] },
    { status: "blocked", labels: [] },
  ];
  const f: Fc = forecastOf(done, tasks, wf, { days: 28, until: F_UNTIL, seed: 1, trials: 100 });
  assert.equal(f.w, 3);
  assert.equal(f.blocked, 2);
  assert.equal(f.blockedOps, 1);
});
