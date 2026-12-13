// SPDX-License-Identifier: AGPL-3.0-only

// forecast_test.go — the LIA-746 acceptance pins: a fixture history
// with hand-computed daily counts returns hand-verified p50/p80/p95
// (the fixed seed pinned here), the fail-closed refusals, and the
// monotonicity-in-W property (the per-trial seed law, pointwise).
//
// The fixtures (all times UTC):
//
//  1. Constant rate (hand-verified): 28 days, 2 completions each
//     (56 total), W = 10. Every trial draws days that each add 2, so
//     every trial needs exactly 5 draws: p50 = p80 = p95 = 5, and the
//     date is the window's end + 5 days. W = 1 is the degenerate case
//     (one draw covers it).
//
//  2. The seeded pin (the mixed fixture): 28 days, day i carries
//     (i*7)%5 completions (total 53), W = 20, seed 1, 10000 trials →
//     p50 10 · p80 12 · p95 15. The values are pinned from the first
//     run: any change to the stream, the percentile law, or the
//     window arithmetic moves them.
//
//  3. The mulberry32 stream pin: the first five draws of seed 1 — the
//     same constants the web mirror pins (web/tests/rollups.test.ts),
//     the cross-language parity law.
package report

import (
	"math/rand"
	"testing"
	"time"
)

var fxFxUTC = time.UTC

// fxFxDay returns the UTC midnight of day i of a 28-day window
// starting 2026-11-09.
func fxFxDay(i int) time.Time {
	return time.Date(2026, 11, 9, 0, 0, 0, 0, fxFxUTC).AddDate(0, 0, i)
}

func TestForecastHandVerifiedConstantRate(t *testing.T) {
	// 28 days × 2 completions: every draw adds 2, so a trial covering
	// W needs exactly W/2 draws. Hand-verified: W = 10 ⇒ 5, W = 1 ⇒ 1.
	days := map[string]int{}
	for i := 0; i < 28; i++ {
		days[fxFxDay(i).Format("2006-01-02")] = 2
	}
	until := fxFxDay(27).Add(12 * time.Hour)
	cfg := ForecastConfig{
		Window: Window{Since: &[]time.Time{fxFxDay(0)}[0], Until: until},
		Seed:   1,
		Trials: 10000,
	}

	fc := ComposeForecast("b", days, Work{Active: 10}, false, cfg)
	if fc.Reason != "" {
		t.Fatalf("unexpected refusal: %s", fc.Reason)
	}
	if fc.P50.Days != 5 || fc.P80.Days != 5 || fc.P95.Days != 5 {
		t.Fatalf("constant rate W=10: want p50=p80=p95=5, got %d/%d/%d",
			fc.P50.Days, fc.P80.Days, fc.P95.Days)
	}
	want := until.AddDate(0, 0, 5)
	if !fc.P50.Date.Equal(want) {
		t.Fatalf("date: want %s, got %s", want, fc.P50.Date)
	}
	if fc.MeanDailyRate != 2 {
		t.Fatalf("mean daily rate: want 2, got %v", fc.MeanDailyRate)
	}

	fc1 := ComposeForecast("b", days, Work{Active: 1}, false, cfg)
	if fc1.P50.Days != 1 || fc1.P80.Days != 1 || fc1.P95.Days != 1 {
		t.Fatalf("constant rate W=1: want 1/1/1, got %d/%d/%d",
			fc1.P50.Days, fc1.P80.Days, fc1.P95.Days)
	}
}

func TestForecastSeededPin(t *testing.T) {
	// The mixed fixture: day i carries (i*7)%5 completions. Seed 1,
	// 10000 trials → the pinned values (pinned from the first run).
	days := map[string]int{}
	for i := 0; i < 28; i++ {
		days[fxFxDay(i).Format("2006-01-02")] = (i * 7) % 5
	}
	until := fxFxDay(27).Add(12 * time.Hour)
	cfg := ForecastConfig{
		Window: Window{Since: &[]time.Time{fxFxDay(0)}[0], Until: until},
		Seed:   1,
		Trials: 10000,
	}
	fc := ComposeForecast("b", days, Work{Ready: 8, Active: 12}, false, cfg)
	if fc.Reason != "" {
		t.Fatalf("unexpected refusal: %s", fc.Reason)
	}
	if fc.P50.Days != 10 || fc.P80.Days != 12 || fc.P95.Days != 15 {
		t.Fatalf("seeded pin: want p50=10 p80=12 p95=15, got %d/%d/%d",
			fc.P50.Days, fc.P80.Days, fc.P95.Days)
	}
	if fc.MeanDailyRate != 2 {
		t.Fatalf("mean daily rate: want 2 (53/28 to two decimals), got %v", fc.MeanDailyRate)
	}
}

// TestMulberry32StreamPin — the cross-language parity pin: the first
// five draws of seed 1, the same constants the web mirror pins
// (web/tests/rollups.test.ts). The Go original and the JS mirror must
// draw the same stream (the hand-rolled PRNG law).
func TestMulberry32StreamPin(t *testing.T) {
	rng := mulberry32(1)
	want := []uint32{2693262067, 11749833, 2265367787, 4213581821, 4159151403}
	for i, w := range want {
		if g := rng(); g != w {
			t.Fatalf("draw %d: want %d, got %d", i, w, g)
		}
	}
}

func TestForecastZeroRateRefused(t *testing.T) {
	// Fail-closed: no completions in the window ⇒ no forecast, with
	// the reason. Never invent a number.
	until := fxFxDay(27).Add(12 * time.Hour)
	cfg := ForecastConfig{
		Window: Window{Since: &[]time.Time{fxFxDay(0)}[0], Until: until},
		Seed:   1,
		Trials: 100,
	}
	fc := ComposeForecast("b", map[string]int{}, Work{Active: 5}, false, cfg)
	if fc.Reason == "" {
		t.Fatal("zero-rate window: want a refusal reason, got none")
	}
	if fc.P50 != nil || fc.P80 != nil || fc.P95 != nil {
		t.Fatal("zero-rate window: refused forecast must carry no points")
	}

	// Days present but all zero: the same refusal.
	days := map[string]int{}
	for i := 0; i < 28; i++ {
		days[fxFxDay(i).Format("2006-01-02")] = 0
	}
	fc2 := ComposeForecast("b", days, Work{Active: 5}, false, cfg)
	if fc2.Reason == "" || fc2.P50 != nil {
		t.Fatal("all-zero days: want the same refusal")
	}
}

func TestForecastNoWork(t *testing.T) {
	// W = 0 ⇒ "no committed work." Checked before the window: a W = 0
	// forecast needs no rate, so even an unbounded window answers the
	// sentence, not a refusal.
	fc := ComposeForecast("b", map[string]int{}, Work{}, false, ForecastConfig{
		Window: Window{Until: fxFxDay(27)},
		Seed:   1,
		Trials: 100,
	})
	if !fc.NoWork || fc.Reason != "no committed work" {
		t.Fatalf("W=0: want noWork with the sentence, got noWork=%v reason=%q", fc.NoWork, fc.Reason)
	}
	if fc.P50 != nil {
		t.Fatal("W=0: no projection points")
	}
}

func TestForecastUnboundedWindowRefused(t *testing.T) {
	// "All" is poison for a rate: an unbounded window with work
	// remaining is a named refusal, not a number.
	fc := ComposeForecast("b", map[string]int{"2026-11-09": 3}, Work{Active: 5}, false, ForecastConfig{
		Window: Window{Until: fxFxDay(27)},
		Seed:   1,
		Trials: 100,
	})
	if fc.Reason == "" {
		t.Fatal("unbounded window: want a refusal reason")
	}
	if fc.P50 != nil {
		t.Fatal("unbounded window: refused forecast must carry no points")
	}
}

func TestForecastDeterministic(t *testing.T) {
	// Same input + same seed ⇒ the same output (the no-wall-clock law).
	days := map[string]int{}
	for i := 0; i < 28; i++ {
		days[fxFxDay(i).Format("2006-01-02")] = (i * 7) % 5
	}
	until := fxFxDay(27).Add(12 * time.Hour)
	cfg := ForecastConfig{
		Window: Window{Since: &[]time.Time{fxFxDay(0)}[0], Until: until},
		Seed:   7,
		Trials: 500,
	}
	a := ComposeForecast("b", days, Work{Ready: 3, Active: 4}, false, cfg)
	b := ComposeForecast("b", days, Work{Ready: 3, Active: 4}, false, cfg)
	if a.P50.Days != b.P50.Days || a.P80.Days != b.P80.Days || a.P95.Days != b.P95.Days {
		t.Fatalf("not deterministic: %v vs %v", a, b)
	}
}

// TestForecastMonotonicInW — the property pin (the property-pin
// convention): the forecast is monotonic in W — with the same draw
// sequence (the per-trial seed law: same seed, same window ⇒ the same
// draws), more work never forecasts earlier, on every percentile.
// The walk: seeded random windows (5..40 days, per-day counts 0..6, at
// least one nonzero), random W and a random delta; the property is
// asserted on every pair. A failure reproduces from the seed.
func TestForecastMonotonicInW(t *testing.T) {
	rng := rand.New(rand.NewSource(7))
	for i := 0; i < 100; i++ {
		n := 5 + rng.Intn(36)
		days := map[string]int{}
		total := 0
		start := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
		for d := 0; d < n; d++ {
			c := rng.Intn(7)
			days[start.AddDate(0, 0, d).Format("2006-01-02")] = c
			total += c
		}
		if total == 0 {
			days[start.Format("2006-01-02")] = 1
			total = 1
		}
		w1 := 1 + rng.Intn(30)
		w2 := w1 + 1 + rng.Intn(20)
		cfg := ForecastConfig{
			Window: Window{Since: &start, Until: start.AddDate(0, 0, n-1).Add(12 * time.Hour)},
			Seed:   42,
			Trials: 200,
		}
		a := ComposeForecast("b", days, Work{Active: w1}, false, cfg)
		b := ComposeForecast("b", days, Work{Active: w2}, false, cfg)
		if a.Reason != "" || b.Reason != "" {
			t.Fatalf("iter %d: unexpected refusal %q / %q", i, a.Reason, b.Reason)
		}
		for _, p := range []struct {
			name string
			x, y *ForecastPoint
		}{
			{"p50", a.P50, b.P50},
			{"p80", a.P80, b.P80},
			{"p95", a.P95, b.P95},
		} {
			if p.x.Days > p.y.Days {
				t.Fatalf("iter %d: not monotonic in W — %s(W=%d)=%d is after %s(W=%d)=%d",
					i, p.name, w1, p.x.Days, p.name, w2, p.y.Days)
			}
		}
	}
}

// TestForecastText — the deterministic text surface: a fixed line set
// per outcome (the projection with its assumptions, the no-work
// sentence, the named refusal). No LLM is in the path (the law).
func TestForecastText(t *testing.T) {
	days := map[string]int{}
	for i := 0; i < 28; i++ {
		days[fxFxDay(i).Format("2006-01-02")] = 2
	}
	until := fxFxDay(27).Add(12 * time.Hour)
	cfg := ForecastConfig{
		Window: Window{Since: &[]time.Time{fxFxDay(0)}[0], Until: until},
		Seed:   1,
		Trials: 100,
	}

	// The projection, with the blocked caveat (the assumptions ship
	// beside the numbers).
	fc := ComposeForecast("b", days, Work{Ready: 1, Active: 1, Blocked: 2, BlockedOps: 1}, false, cfg)
	text := fc.Text()
	for _, want := range []string{
		"forecast · window 2026-11-09→2026-12-06 · seed 1 · 100 trials",
		"W 4 (ready 1 · active 1 · review 0 · blocked 2) · mean 2.00/day",
		"caveat: 2 blocked (1 ops-labeled) — blocked rows may not clear at the historical rate",
		"p50 2d → 2026-12-08 · p80 2d → 2026-12-08 · p95 2d → 2026-12-08",
	} {
		if !contains(text, want) {
			t.Fatalf("projection text missing %q:\n%s", want, text)
		}
	}

	// The no-work sentence.
	fc2 := ComposeForecast("b", map[string]int{}, Work{}, false, cfg)
	if !contains(fc2.Text(), "no committed work (W = 0)") {
		t.Fatalf("no-work text missing the sentence:\n%s", fc2.Text())
	}

	// The named refusal (a zero-rate window).
	fc3 := ComposeForecast("b", map[string]int{}, Work{Active: 3}, false, cfg)
	if !contains(fc3.Text(), "no forecast: no completions in the window — no rate to project from") {
		t.Fatalf("refusal text missing the reason:\n%s", fc3.Text())
	}

	// The unbounded window (the "all is poison" refusal).
	fc4 := ComposeForecast("b", days, Work{Active: 3}, false, ForecastConfig{
		Window: Window{Until: until},
		Seed:   1,
		Trials: 100,
	})
	if !contains(fc4.Text(), "window: unbounded") || !contains(fc4.Text(), "no forecast:") {
		t.Fatalf("unbounded text missing the refusal:\n%s", fc4.Text())
	}
}

func TestForecastEmptyWindow(t *testing.T) {
	// since after until: an empty window is a named refusal, not a
	// zero-rate surprise.
	since := fxFxDay(10)
	fc := ComposeForecast("b", map[string]int{}, Work{Active: 3}, false, ForecastConfig{
		Window: Window{Since: &since, Until: fxFxDay(5)},
		Seed:   1,
		Trials: 100,
	})
	if fc.Reason == "" || fc.P50 != nil {
		t.Fatalf("empty window: want a named refusal, got reason=%q", fc.Reason)
	}
}

func TestForecastZeroTrials(t *testing.T) {
	// Fail-closed on the knobs too: a trial count below 1 is a named
	// refusal (no half-configured projection).
	days := map[string]int{}
	for i := 0; i < 28; i++ {
		days[fxFxDay(i).Format("2006-01-02")] = 2
	}
	fc := ComposeForecast("b", days, Work{Active: 3}, false, ForecastConfig{
		Window: Window{Since: &[]time.Time{fxFxDay(0)}[0], Until: fxFxDay(27)},
		Seed:   1,
		Trials: 0,
	})
	if fc.Reason == "" || fc.P50 != nil {
		t.Fatalf("zero trials: want a named refusal, got reason=%q", fc.Reason)
	}
}

// TestForecastBacklogScope — the scope law: the backlog is a decision
// pool, not a commitment. By default it is out of W; with
// includeBacklog it counts, and the breakdown carries the start role.
func TestForecastBacklogScope(t *testing.T) {
	until := fxFxDay(27).Add(12 * time.Hour)
	cfg := ForecastConfig{
		Window: Window{Since: &[]time.Time{fxFxDay(0)}[0], Until: until},
		Seed:   1,
		Trials: 100,
	}
	work := Work{Ready: 2, Backlog: 5}

	fc := ComposeForecast("b", map[string]int{}, work, false, cfg)
	if fc.W != 2 {
		t.Fatalf("default scope: W = ready only (2), got %d", fc.W)
	}
	if _, has := fc.ByStatus["start"]; has {
		t.Fatal("default scope: the start role stays out of the breakdown")
	}

	fc2 := ComposeForecast("b", map[string]int{}, work, true, cfg)
	if fc2.W != 7 {
		t.Fatalf("include-backlog: W = 2 + 5 = 7, got %d", fc2.W)
	}
	if fc2.ByStatus["start"] != 5 {
		t.Fatalf("include-backlog: the breakdown carries start=5, got %d", fc2.ByStatus["start"])
	}
}
