// SPDX-License-Identifier: AGPL-3.0-only

// forecast.go — the completion forecast (LIA-746): a seeded Monte
// Carlo projection of the finish date, computed from the board's own
// completion history. A sibling of Compose, the same deterministic
// laws:
//
//   - No wall clock inside the function: the window (since/until) is a
//     parameter, like the report's window. Same input + same seed ⇒
//     the same output.
//   - Fail-closed: zero completions in the window ⇒ no forecast, with
//     the reason. Never invent a number.
//   - W = 0 ⇒ "no committed work."
//   - The number is exact under the stated model; the model's limits
//     ship beside it (the assumptions block is part of the output,
//     not a comment).
//   - The seed is recorded in the output (default 1, overridable).
//
// The model: empirical resampling. The window's daily done-counts are
// the board's own history. Each trial draws days uniformly at random
// from the window until the accumulated done-counts cover W; the draw
// count is that trial's finish, in days. The p50/p80/p95 of the trial
// finishes are the projection (nearest-rank, the report's percentile
// law).
//
// The per-trial seed law: each trial i draws from its OWN stream —
// mulberry32(seed + i) — not from one shared stream. With a shared
// stream a long trial would shift every later trial's draws, so two
// forecasts over different W would not share a draw sequence and the
// monotonicity (more work never forecasts earlier) would be an
// accident of the mix, not a law. With per-trial streams a trial's
// draw sequence is identical for every W, and the pointwise law
// follows: the partial sums are non-decreasing, so the first t that
// covers W1 is never after the first t that covers W2.
//
// The PRNG is hand-rolled (the no-new-deps law): 32-bit mulberry32.
// The web mirror (web/src/rollups.ts) implements the same algorithm in
// JS; both sides pin the same stream constants in their tests (the
// cross-language parity law).
package report

import (
	"errors"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/Greg-GB/liaisely/internal/model"
)

// Forecast is the completion forecast: the projection (when it ran)
// with its assumptions, or the named refusal.
type Forecast struct {
	Board  string `json:"board"`
	Window Window `json:"window"`
	Seed   uint32 `json:"seed"`
	Trials int    `json:"trials"`

	// W — the work remaining, and its breakdown by status role.
	W        int            `json:"w"`
	ByStatus map[string]int `json:"by_status,omitempty"`

	// The assumptions block (the law: it ships beside the numbers).
	MeanDailyRate float64 `json:"mean_daily_rate"`
	Blocked       int     `json:"blocked"`
	BlockedOps    int     `json:"blocked_ops"`

	// The projection. Nil when the forecast did not run (W = 0 or a
	// refused window) — the refusal carries NoWork/Reason.
	P50 *ForecastPoint `json:"p50,omitempty"`
	P80 *ForecastPoint `json:"p80,omitempty"`
	P95 *ForecastPoint `json:"p95,omitempty"`

	NoWork bool   `json:"no_work,omitempty"`
	Reason string `json:"reason,omitempty"`
}

// ForecastPoint is one projected finish: the days from the window's
// end and the UTC date (the window's end + the days).
type ForecastPoint struct {
	Days int       `json:"days"`
	Date time.Time `json:"date"`
}

// Work is the remaining work W, broken down by status role.
type Work struct {
	Ready      int
	Active     int
	Review     int
	Blocked    int
	BlockedOps int // the blocked rows carrying the ops label
	Backlog    int // the decision pool: counted only when opted in
}

// Total is W under the scope law: the committed flow (ready + active +
// review + blocked); the backlog only when includeBacklog.
func (w Work) Total(includeBacklog bool) int {
	n := w.Ready + w.Active + w.Review + w.Blocked
	if includeBacklog {
		n += w.Backlog
	}
	return n
}

// ByStatus is the W breakdown by status role (ready/active/review/
// blocked, plus start — the backlog — when it was counted).
func (w Work) ByStatus(includeBacklog bool) map[string]int {
	m := map[string]int{
		string(model.RoleReady):   w.Ready,
		string(model.RoleActive):  w.Active,
		string(model.RoleReview):  w.Review,
		string(model.RoleBlocked): w.Blocked,
	}
	if includeBacklog {
		m[string(model.RoleStart)] = w.Backlog
	}
	return m
}

// ForecastConfig is the forecast's knobs. The window is the time: the
// caller chooses it (the CLI default is 28 days; an unbounded window
// is refused — a rate needs a finite window).
type ForecastConfig struct {
	Window Window
	Seed   uint32 // default 1
	Trials int    // default 10000
}

// ComposeForecast runs the projection — the sibling of Compose. It is
// a pure function: no I/O, no clock, no side effects — the same input
// and seed always give the same forecast (fixture-tested, exact
// values).
func ComposeForecast(board string, donePerDay map[string]int, work Work, includeBacklog bool, cfg ForecastConfig) Forecast {
	f := Forecast{
		Board:      board,
		Window:     cfg.Window,
		Seed:       cfg.Seed,
		Trials:     cfg.Trials,
		W:          work.Total(includeBacklog),
		ByStatus:   work.ByStatus(includeBacklog),
		Blocked:    work.Blocked,
		BlockedOps: work.BlockedOps,
	}
	if f.W == 0 {
		// No committed work: the answer is the sentence, not a number.
		// (Checked before the window: W = 0 needs no rate.)
		f.NoWork = true
		f.Reason = "no committed work"
		return f
	}
	if cfg.Trials < 1 {
		f.Reason = "the trial count must be at least 1"
		return f
	}
	days, err := windowDayCounts(cfg.Window, donePerDay)
	if err != nil {
		f.Reason = err.Error()
		return f
	}
	total := 0
	for _, c := range days {
		total += c
	}
	if total == 0 {
		// Fail-closed: no history, no rate, no number.
		f.Reason = "no completions in the window — no rate to project from"
		return f
	}
	f.MeanDailyRate = round2(float64(total) / float64(len(days)))

	// The trials: each from its own seeded stream (the per-trial seed
	// law above).
	finishes := make([]float64, cfg.Trials)
	for i := range finishes {
		rng := mulberry32(cfg.Seed + uint32(i))
		acc, t := 0, 0
		for acc < f.W {
			t++
			acc += days[rng()%uint32(len(days))]
		}
		finishes[i] = float64(t)
	}
	sort.Float64s(finishes)
	until := cfg.Window.Until.UTC()
	point := func(p int) *ForecastPoint {
		d := int(rank(finishes, p))
		return &ForecastPoint{Days: d, Date: until.AddDate(0, 0, d)}
	}
	f.P50 = point(50)
	f.P80 = point(80)
	f.P95 = point(95)
	return f
}

// windowDayCounts — the window's UTC days, oldest first, with the done
// count on each (a missing day is zero). The window must be bounded:
// the rate needs a finite window ("all" is poison for a rate).
func windowDayCounts(w Window, donePerDay map[string]int) ([]int, error) {
	if w.Since == nil {
		return nil, errors.New("the forecast window must be bounded (a rate needs a finite window)")
	}
	start := time.Date(w.Since.UTC().Year(), w.Since.UTC().Month(), w.Since.UTC().Day(), 0, 0, 0, 0, time.UTC)
	end := time.Date(w.Until.UTC().Year(), w.Until.UTC().Month(), w.Until.UTC().Day(), 0, 0, 0, 0, time.UTC)
	n := int(end.Sub(start).Hours()/24) + 1
	if n < 1 {
		return nil, errors.New("the forecast window is empty (since is after until)")
	}
	days := make([]int, n)
	for i := range days {
		days[i] = donePerDay[start.AddDate(0, 0, i).Format("2006-01-02")]
	}
	return days, nil
}

// mulberry32 — the hand-rolled 32-bit PRNG (the no-new-deps law). The
// same seed always gives the same stream; the uint32 wraps are the
// 32-bit imul of the reference algorithm. The web mirror implements
// the same recurrence in JS (both sides pin the same stream in their
// tests).
func mulberry32(seed uint32) func() uint32 {
	s := seed
	return func() uint32 {
		s += 0x6D2B79F5
		t := s
		// The reference step (t ^ t>>>15) * (t|1): BOTH arguments are
		// the pre-mix t — the mix and the multiply read the same value.
		t = (t ^ (t >> 15)) * (t | 1)
		t ^= t + (t^(t>>7))*(t|61)
		return t ^ (t >> 14)
	}
}

// Text renders the forecast deterministically: a fixed line set, the
// exact numbers. No LLM is in the path (the law).
func (f Forecast) Text() string {
	var b strings.Builder
	b.WriteString("forecast · ")
	if f.Window.Since == nil {
		b.WriteString("window: unbounded")
	} else {
		b.WriteString("window " + f.Window.Since.Format("2006-01-02") + "→" + f.Window.Until.Format("2006-01-02"))
	}
	b.WriteString(" · seed " + strconv.Itoa(int(f.Seed)) + " · " + strconv.Itoa(f.Trials) + " trials")
	if f.NoWork {
		b.WriteString("\nno committed work (W = 0)")
		return b.String()
	}
	if f.Reason != "" {
		b.WriteString("\nno forecast: " + f.Reason)
		return b.String()
	}
	b.WriteString("\nW " + strconv.Itoa(f.W) + " (" + workLine(f.ByStatus) + ")" +
		" · mean " + strconv.FormatFloat(f.MeanDailyRate, 'f', 2, 64) + "/day")
	if f.Blocked > 0 {
		b.WriteString(" · caveat: " + strconv.Itoa(f.Blocked) + " blocked (" +
			strconv.Itoa(f.BlockedOps) + " ops-labeled) — blocked rows may not clear at the historical rate")
	}
	b.WriteString("\np50 " + pointLine(f.P50) + " · p80 " + pointLine(f.P80) + " · p95 " + pointLine(f.P95))
	return b.String()
}

func workLine(by map[string]int) string {
	order := []string{
		string(model.RoleReady),
		string(model.RoleActive),
		string(model.RoleReview),
		string(model.RoleBlocked),
		string(model.RoleStart),
	}
	parts := make([]string, 0, len(order))
	for _, k := range order {
		if v, ok := by[k]; ok {
			parts = append(parts, k+" "+strconv.Itoa(v))
		}
	}
	return strings.Join(parts, " · ")
}

func pointLine(p *ForecastPoint) string {
	return strconv.Itoa(p.Days) + "d → " + p.Date.Format("2006-01-02")
}
