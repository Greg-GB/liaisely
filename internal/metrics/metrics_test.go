// SPDX-License-Identifier: AGPL-3.0-only

// metrics_test.go — the metrics package's first tests (plan M7 §4.3, D2):
// the Observer's per-agent label contract, label canonicalization,
// render determinism (stable scrapes), gauge exposition, and counter
// atomicity under concurrency.
//
// In-package on purpose: the canonicalization probe needs the unexported
// inc (no public API takes arbitrary metric names + label maps).
package metrics

import (
	"fmt"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

// renderToString renders a registry (+ gauges) to its Prometheus text.
func renderToString(t *testing.T, r *Registry, gauges []Gauge) string {
	t.Helper()
	rec := httptest.NewRecorder()
	r.Render(rec, gauges)
	return rec.Body.String()
}

// TestObserverLabels pins the D2 label contract: claims and transitions
// carry the acting agent (the reaper as "board"), mentions carry the
// MENTIONED agent, events carry the kind.
func TestObserverLabels(t *testing.T) {
	r := New()
	o := NewObserver(r)
	o.OnClaim("mb", "hermes")
	o.OnTransition("hermes", "ready", "in_progress")
	o.OnTransition("board", "in_progress", "ready") // the system reaper
	o.OnEvent("claimed")
	o.OnMention("opencode")

	out := renderToString(t, r, nil)
	for _, want := range []string{
		`lia_claims_total{agent="hermes"} 1`,
		`lia_transitions_total{agent="hermes",from="ready",to="in_progress"} 1`,
		`lia_transitions_total{agent="board",from="in_progress",to="ready"} 1`,
		`lia_events_total{kind="claimed"} 1`,
		`lia_mentions_total{agent="opencode"} 1`,
	} {
		if n := strings.Count(out, want); n != 1 {
			t.Fatalf("series %q appears %d times, want 1:\n%s", want, n, out)
		}
	}
}

// TestLabelCanonicalization: the same series is one counter no matter the
// map insertion order, and labels render sorted.
func TestLabelCanonicalization(t *testing.T) {
	r := New()
	r.inc("x_total", map[string]string{"a": "1", "b": "2"})
	r.inc("x_total", map[string]string{"b": "2", "a": "1"})
	out := renderToString(t, r, nil)
	if n := strings.Count(out, `x_total{a="1",b="2"} 2`); n != 1 {
		t.Fatalf("canonicalized series appears %d times, want 1:\n%s", n, out)
	}
}

// TestRenderDeterministic: two consecutive renders are byte-identical
// (the scrape contract: sorted groups, sorted series lines).
func TestRenderDeterministic(t *testing.T) {
	r := New()
	o := NewObserver(r)
	o.OnClaim("mb", "a")
	o.OnClaim("mb", "b")
	o.OnTransition("a", "x", "y")
	o.OnEvent("k1")
	r.HTTP("GET", "/api/v1/boards", 200, 3*time.Millisecond, nil)
	gauges := []Gauge{
		{Name: "lia_tasks_done_by_agent", Help: "Done tasks by completing agent.",
			Labels: map[string]string{"board": "mb", "agent": "b"}, Value: 2},
		{Name: "lia_review_age_seconds", Help: "Oldest review age by agent.",
			Labels: map[string]string{"board": "mb", "agent": "a"}, Value: 42.5},
	}
	first := renderToString(t, r, gauges)
	second := renderToString(t, r, gauges)
	if first != second {
		t.Fatalf("renders differ:\n--- first ---\n%s\n--- second ---\n%s", first, second)
	}
	for _, want := range []string{
		"# TYPE lia_tasks_done_by_agent gauge",
		`lia_tasks_done_by_agent{agent="b",board="mb"} 2`,
		`lia_review_age_seconds{agent="a",board="mb"} 42.5`,
		// histogram _sum/_count lines: the suffix belongs to the metric
		// name, not after the label set (text exposition format).
		`lia_http_duration_seconds_count{path="/api/v1/boards"} 1`,
		`lia_http_duration_seconds_sum{path="/api/v1/boards"} 0.003`,
	} {
		if !strings.Contains(first, want) {
			t.Fatalf("missing %q in:\n%s", want, first)
		}
	}
}

// TestCounterConcurrent: the registry is goroutine-safe (the observer
// hooks fire from the engine's request paths).
func TestCounterConcurrent(t *testing.T) {
	r := New()
	o := NewObserver(r)
	var wg sync.WaitGroup
	for g := 0; g < 8; g++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < 1000; i++ {
				o.OnClaim("mb", "worker")
			}
		}()
	}
	wg.Wait()
	out := renderToString(t, r, nil)
	if n := strings.Count(out, `lia_claims_total{agent="worker"} 8000`); n != 1 {
		t.Fatalf("concurrent counter = %d occurrences of 8000, want 1:\n%s", n, out)
	}
}

// TestHistogramRenderConcurrent pins the LIA-405 fix: Render must read
// histogram state only from its under-lock snapshot. Before the fix, the
// live *histogram escaped the lock and its counts/sum/count fields were
// read after Unlock while observe mutated them under the lock — a data
// race the -race detector caught on current main (observed in
// TestWaiterCapDegrade under load). Under -race this test exercises the
// exact overlapping window: observers in observe, renderers in Render,
// concurrently.
func TestHistogramRenderConcurrent(t *testing.T) {
	r := New()
	const observers, perObserver = 8, 1000
	// seed the series so the race window is on a hot histogram
	r.observe("test_hist", map[string]string{"path": "/x"}, 0.001)
	var wg sync.WaitGroup
	for g := 0; g < observers; g++ {
		wg.Add(1)
		go func(g int) {
			defer wg.Done()
			for i := 0; i < perObserver; i++ {
				// spread across the bucket ladder
				r.observe("test_hist", map[string]string{"path": "/x"}, float64(i%13)/1000.0+float64(g)*0.01)
			}
		}(g)
	}
	for g := 0; g < 4; g++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < 200; i++ {
				renderToString(t, r, nil)
			}
		}()
	}
	wg.Wait()
	want := observers*perObserver + 1 // +1: the seed sample
	out := renderToString(t, r, nil)
	if n := strings.Count(out, fmt.Sprintf(`test_hist_count{path="/x"} %d`, want)); n != 1 {
		t.Fatalf("concurrent histogram = %d occurrences of _count %d, want 1:\n%s", n, want, out)
	}
}

// TestSnapshot: the OTLP pusher reads the registry through Snapshot. Pin
// the contract it depends on: label round-trip through the internal key
// encoding, per-bucket NON-cumulative histogram counts, and copy
// independence (later updates must not mutate a taken snapshot).
func TestSnapshot(t *testing.T) {
	r := New()
	r.inc("lia_claims_total", map[string]string{"agent": "opencode"})
	r.inc("lia_claims_total", map[string]string{"agent": "opencode"})
	r.observe("lia_http_duration_seconds", map[string]string{"path": "/metrics"}, 0.004)
	r.observe("lia_http_duration_seconds", map[string]string{"path": "/metrics"}, 0.3)

	counters, hists := r.Snapshot()

	if len(counters) != 1 {
		t.Fatalf("counters = %d, want 1", len(counters))
	}
	c := counters[0]
	if c.Name != "lia_claims_total" || c.Value != 2 {
		t.Errorf("counter = %+v", c)
	}
	if c.Labels["agent"] != "opencode" {
		t.Errorf("counter labels = %v (round-trip)", c.Labels)
	}

	if len(hists) != 1 {
		t.Fatalf("hists = %d, want 1", len(hists))
	}
	h := hists[0]
	if h.Name != "lia_http_duration_seconds" || h.Count != 2 || h.Buckets[0] != 0.005 {
		t.Errorf("hist = %+v", h)
	}
	// 0.004 falls in the first bucket (<=0.005), 0.3 in the 0.5 bucket
	// (index 6 of durationBuckets): per-bucket counts must be
	// non-cumulative.
	if h.Counts[0] != 1 || h.Counts[6] != 1 {
		t.Errorf("bucket counts = %v (want index 0 and 6 set)", h.Counts)
	}

	// copy independence: mutate after the snapshot
	r.inc("lia_claims_total", map[string]string{"agent": "opencode"})
	counters2, _ := r.Snapshot()
	if counters2[0].Value != 3 {
		t.Fatalf("live counter = %d, want 3", counters2[0].Value)
	}
	if c.Value != 2 {
		t.Errorf("snapshot mutated: %d, want 2", c.Value)
	}
}

// TestParseLabelsRoundTrip: renderLabels → parseLabels is the identity for
// values containing commas and quotes (the OTLP exporter relies on it).
func TestParseLabelsRoundTrip(t *testing.T) {
	in := map[string]string{
		"plain": "x",
		"comma": "a,b",
		"quote": `say "hi"`,
	}
	got := parseLabels(renderLabels(in))
	for k, v := range in {
		if got[k] != v {
			t.Errorf("round-trip %s = %q, want %q", k, got[k], v)
		}
	}
	if parseLabels("") != nil {
		t.Errorf("empty string should parse to nil")
	}
}
