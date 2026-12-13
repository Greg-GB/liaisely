// SPDX-License-Identifier: AGPL-3.0-only

// report_forecast_test.go — the forecast window-construction pin
// (the cross-language parity law, LIA-746): the CLI's d-day forecast
// window covers exactly d calendar days ending at the window's end —
// the same day range the web face's forecastOf reads (its `days` date
// keys back from `until`). Since sits at the UTC midnight of the
// oldest of them, so the buckets, the numerator, and the divisor all
// count the same d full days; a non-day duration has no day grid and
// is a named refusal.
package cli

import (
	"testing"
	"time"
)

func TestForecastWindow(t *testing.T) {
	now := time.Date(2026, 12, 7, 15, 30, 0, 0, time.UTC)
	base := time.Date(2026, 12, 7, 0, 0, 0, 0, time.UTC)

	// The 28d default: Since at the UTC midnight of now−27d, so the
	// window is the 28 calendar days [2026-11-10 .. 2026-12-07] —
	// the same keys forecastOf reads (base − i·86400000, i in 27..0).
	w, err := forecastWindow(now, 28*24*time.Hour)
	if err != nil {
		t.Fatalf("28d: %v", err)
	}
	if !w.Until.Equal(now) {
		t.Fatalf("Until = %v, want %v", w.Until, now)
	}
	wantSince := time.Date(2026, 11, 10, 0, 0, 0, 0, time.UTC)
	if w.Since == nil || !w.Since.Equal(wantSince) {
		t.Fatalf("Since = %v, want %v (midnight of now−27d)", w.Since, wantSince)
	}
	// The day range is exactly the 28 keys the web face reads.
	for i := 27; i >= 0; i-- {
		want := base.AddDate(0, 0, -i)
		got := w.Since.AddDate(0, 0, 27-i)
		if !got.Equal(want) {
			t.Fatalf("day %d: %v, want %v (the web's key set)", i, got, want)
		}
	}

	// The one-day edge: a single full day ending today.
	w1, err := forecastWindow(now, 24*time.Hour)
	if err != nil {
		t.Fatalf("1d: %v", err)
	}
	if w1.Since == nil || !w1.Since.Equal(base) {
		t.Fatalf("1d Since = %v, want %v (midnight of today)", w1.Since, base)
	}

	// A non-day duration has no day grid: a named refusal.
	if _, err := forecastWindow(now, 30*time.Hour); err == nil {
		t.Fatal("30h must be refused — a rate divides by days")
	}

	// Zero is the unbounded window: no Since (ComposeForecast refuses
	// it — the rate needs a finite window).
	wz, err := forecastWindow(now, 0)
	if err != nil {
		t.Fatalf("0: %v", err)
	}
	if wz.Since != nil {
		t.Fatalf("0 must leave the window unbounded (Since nil), got %v", wz.Since)
	}
}
