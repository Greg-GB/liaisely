// SPDX-License-Identifier: AGPL-3.0-only

// Package metrics — operational metrics, rendered as Prometheus text.
//
// No external metrics dependency (the dependency list is pinned, plan
// §21): the metric set is small and stable, so a hand-rolled registry in
// the standard text exposition format is simpler than pulling in
// client_golang.
//
// Two flavors:
//   - counters/histograms: updated by the api layer (HTTP) and by the
//     engine's Observer hooks (claims, transitions, events, mentions)
//   - gauges: passed in fresh on each scrape from the store (task counts,
//     liveness, seq, DB size) — no stale state to reconcile
//
// Invariants (plan §20): no telemetry, no external endpoints; the token is
// never logged or exposed; label cardinality is bounded (routes are
// normalized patterns, event kinds and status keys are data but few).
package metrics

import (
	"fmt"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

// durationBuckets (seconds) span sub-millisecond engine ops up to 55-second
// long-polls.
var durationBuckets = []float64{0.005, 0.01, 0.025, 0.05, 0.1, 0.25, 0.5, 1, 2.5, 5, 10, 30, 55}

// metricHelp carries the # HELP text for every known metric name (the gauge
// set is open-ended, so unknown names get a generic line).
var metricHelp = map[string]string{
	"lia_http_requests_total":    "HTTP requests by method, route pattern and status code.",
	"lia_http_duration_seconds":  "HTTP request duration by route pattern.",
	"lia_claims_total":           "Claims granted by agent (idempotent heartbeats excluded: counted at claim grant).",
	"lia_transitions_total":      "Status transitions by agent and (from, to).",
	"lia_events_total":           "Activity-log events by kind.",
	"lia_mentions_total":         "Agent mentions in comments by mentioned agent (UC4).",
	"lia_longpoll_wait_seconds":  "Long-poll wait duration on /api/v1/events.",
	"lia_claim_duration_seconds": "Claim operation duration.",
	"lia_tasks_by_status":        "Task counts by board and status (fresh per scrape).",
	"lia_agents_alive":           "Agents inside the liveness window (fresh per scrape).",
	"lia_activity_seq":           "Global activity-log sequence (fresh per scrape).",
	"lia_db_bytes":               "On-disk database file size in bytes (fresh per scrape).",
}

// Registry holds all metric state. All methods are goroutine-safe.
type Registry struct {
	mu sync.Mutex
	// counters: metricKey (name + sorted labels) → value
	counters map[string]uint64
	// histograms: metricKey → *histogram
	histograms map[string]*histogram
}

type histogram struct {
	buckets []float64
	counts  []uint64 // per-bucket (rendered cumulatively)
	sum     float64
	count   uint64
}

// histSnapshot is a value copy of one histogram's state, taken under the
// registry lock. Render snapshots into this (never the live *histogram):
// observe mutates counts/sum/count under the lock, so reading a live
// reference after Unlock is a data race (LIA-405). The buckets slice is
// shared with durationBuckets and never mutated after creation, so it is
// copied by reference only.
type histSnapshot struct {
	buckets []float64
	counts  []uint64
	sum     float64
	count   uint64
}

func (h *histogram) observe(v float64) {
	for i, b := range h.buckets {
		if v <= b {
			h.counts[i]++
			break
		}
	}
	h.sum += v
	h.count++
}

// New builds an empty registry.
func New() *Registry {
	return &Registry{
		counters:   map[string]uint64{},
		histograms: map[string]*histogram{},
	}
}

// inc bumps a counter (creating it on first use).
func (r *Registry) inc(name string, labels map[string]string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.counters[makeKey(name, labels)]++
}

// observe records a histogram sample.
func (r *Registry) observe(name string, labels map[string]string, v float64) {
	r.mu.Lock()
	defer r.mu.Unlock()
	key := makeKey(name, labels)
	h, ok := r.histograms[key]
	if !ok {
		h = &histogram{buckets: durationBuckets, counts: make([]uint64, len(durationBuckets))}
		r.histograms[key] = h
	}
	h.observe(v)
}

// makeKey canonicalizes name + labels (labels sorted).
func makeKey(name string, labels map[string]string) string {
	if len(labels) == 0 {
		return name
	}
	keys := make([]string, 0, len(labels))
	for k := range labels {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	var b strings.Builder
	b.WriteString(name)
	b.WriteByte('|')
	for i, k := range keys {
		if i > 0 {
			b.WriteByte(',')
		}
		fmt.Fprintf(&b, "%s=%q", k, labels[k])
	}
	return b.String()
}

// ---- the engine Observer ---------------------------------------------------

// Observer implements logic.Observer so the engine's mutation points feed
// the domain counters without the engine knowing metrics exist.
type Observer struct{ r *Registry }

// NewObserver binds a registry to the engine.
func NewObserver(r *Registry) *Observer { return &Observer{r: r} }

// OnClaim counts a claim by the claiming agent (plan M7 §4.3, D2).
func (o *Observer) OnClaim(_ string, agent string) {
	o.r.inc("lia_claims_total", map[string]string{"agent": agent})
}

// OnTransition counts a status transition by (agent, from, to). The system
// reaper's transitions are attributed to the "board" agent.
func (o *Observer) OnTransition(agent, from, to string) {
	o.r.inc("lia_transitions_total",
		map[string]string{"agent": agent, "from": from, "to": to})
}

// OnEvent counts an activity-log event by kind.
func (o *Observer) OnEvent(kind string) {
	o.r.inc("lia_events_total", map[string]string{"kind": kind})
}

// OnMention counts an agent mention (UC4) by the MENTIONED agent — the
// wake target, not the commenter.
func (o *Observer) OnMention(agent string) {
	o.r.inc("lia_mentions_total", map[string]string{"agent": agent})
}

// ---- HTTP instrumentation ---------------------------------------------------

// HTTP observes one request: the requests counter, the generic route
// duration histogram, and any extra histograms (long-poll wait, claim
// duration) with their own distributions.
func (r *Registry) HTTP(method, path string, code int, d time.Duration, extra map[string]float64) {
	r.inc("lia_http_requests_total",
		map[string]string{"method": method, "path": path, "code": fmt.Sprint(code)})
	r.observe("lia_http_duration_seconds", map[string]string{"path": path}, d.Seconds())
	for name, v := range extra {
		r.observe(name, map[string]string{"path": path}, v)
	}
}

// Gauge is one gauge series value, assembled fresh by the caller on each
// scrape (the caller owns the store access).
type Gauge struct {
	Name   string
	Help   string
	Labels map[string]string
	Value  float64
}

// Counter is one counter series, copied out of the registry.
type Counter struct {
	Name   string
	Labels map[string]string
	Value  uint64
}

// Histogram is one histogram series, copied out of the registry. Counts
// are per-bucket and NON-cumulative (Render cumulates them itself).
type Histogram struct {
	Name    string
	Labels  map[string]string
	Buckets []float64 // bucket bounds (le values, ascending)
	Counts  []uint64  // one per bucket
	Sum     float64
	Count   uint64
}

// Snapshot copies the registry's counters and histograms for external
// export (the OTLP pusher, plan §20 opt-in). The copy is independent of
// later updates; series come back sorted for deterministic exports.
func (r *Registry) Snapshot() ([]Counter, []Histogram) {
	r.mu.Lock()
	defer r.mu.Unlock()
	counters := make([]Counter, 0, len(r.counters))
	for k, v := range r.counters {
		name, lp := splitKey(k)
		counters = append(counters, Counter{Name: name, Labels: parseLabels(lp), Value: v})
	}
	hists := make([]Histogram, 0, len(r.histograms))
	for k, h := range r.histograms {
		name, lp := splitKey(k)
		counts := make([]uint64, len(h.counts))
		copy(counts, h.counts)
		buckets := make([]float64, len(h.buckets))
		copy(buckets, h.buckets)
		hists = append(hists, Histogram{
			Name: name, Labels: parseLabels(lp),
			Buckets: buckets, Counts: counts, Sum: h.sum, Count: h.count,
		})
	}
	byKey := func(a, b string) bool { return a < b }
	sort.Slice(counters, func(i, j int) bool {
		k1, k2 := makeKey(counters[i].Name, counters[i].Labels), makeKey(counters[j].Name, counters[j].Labels)
		return byKey(k1, k2)
	})
	sort.Slice(hists, func(i, j int) bool {
		k1, k2 := makeKey(hists[i].Name, hists[i].Labels), makeKey(hists[j].Name, hists[j].Labels)
		return byKey(k1, k2)
	})
	return counters, hists
}

// Help returns the # HELP text for a known names ("" for open-ended gauge names).
func Help(name string) string { return metricHelp[name] }

// Render writes the Prometheus text format: counters and histograms from
// the registry, then the caller-supplied gauges. Output is sorted for
// stable scrapes. Histogram state is copied under the lock (histSnapshot)
// — the live histograms are never read after Unlock (LIA-405).
func (r *Registry) Render(w http.ResponseWriter, gauges []Gauge) {
	r.mu.Lock()
	counters := make(map[string]uint64, len(r.counters))
	for k, v := range r.counters {
		counters[k] = v
	}
	hists := make(map[string]histSnapshot, len(r.histograms))
	for k, h := range r.histograms {
		counts := make([]uint64, len(h.counts))
		copy(counts, h.counts)
		hists[k] = histSnapshot{buckets: h.buckets, counts: counts, sum: h.sum, count: h.count}
	}
	r.mu.Unlock()

	w.Header().Set("Content-Type", "text/plain; version=0.0.4; charset=utf-8")
	var b strings.Builder

	// group by metric name so each name gets exactly one HELP/TYPE pair
	writeGroup := func(name, typ, help string, lines []string) {
		sort.Strings(lines)
		if help == "" {
			help = metricHelp[name]
			if help == "" {
				help = "liaisely metric " + name
			}
		}
		fmt.Fprintf(&b, "# HELP %s %s\n# TYPE %s %s\n", name, help, name, typ)
		for _, l := range lines {
			b.WriteString(l)
			b.WriteByte('\n')
		}
	}
	counterByName, histByName := map[string][]string{}, map[string][]string{}
	for k, v := range counters {
		name, labels := splitKey(k)
		line := name
		if labels != "" {
			line += "{" + labels + "}"
		}
		counterByName[name] = append(counterByName[name], fmt.Sprintf("%s %d", line, v))
	}
	for k, h := range hists {
		name, labels := splitKey(k)
		// Series lines carry the series labels plus the bucket bound, e.g.
		// name_bucket{path="X",le="0.005"}; _sum/_count carry the series
		// labels only (or none).
		var lines []string
		cum := uint64(0)
		for i, bucket := range h.buckets {
			cum += h.counts[i]
			lines = append(lines, fmt.Sprintf("%s_bucket{%s} %d", name,
				bucketLabel(labels, strconv.FormatFloat(bucket, 'g', -1, 64)), cum))
		}
		lines = append(lines,
			fmt.Sprintf("%s_bucket{%s} %d", name, bucketLabel(labels, "+Inf"), h.count),
			fmt.Sprintf("%s %g", labeled(name+"_sum", labels), h.sum),
			fmt.Sprintf("%s %d", labeled(name+"_count", labels), h.count),
		)
		histByName[name] = append(histByName[name], lines...)
	}
	for _, name := range sortedCheck(counterByName) {
		writeGroup(name, "counter", "", counterByName[name])
	}
	for _, name := range sortedCheck(histByName) {
		writeGroup(name, "histogram", "", histByName[name])
	}

	// gauges, grouped by name
	gaugeByName := map[string][]string{}
	gaugeHelp := map[string]string{}
	for _, g := range gauges {
		line := g.Name
		if len(g.Labels) > 0 {
			line += "{" + renderLabels(g.Labels) + "}"
		}
		gaugeByName[g.Name] = append(gaugeByName[g.Name], fmt.Sprintf("%s %v", line, g.Value))
		gaugeHelp[g.Name] = g.Help
	}
	for _, name := range sortedCheck(gaugeByName) {
		// gauges carry caller-supplied help text (the gauge set is open)
		writeGroup(name, "gauge", gaugeHelp[name], gaugeByName[name])
	}

	fmt.Fprint(w, b.String())
}

// sortedCheck returns the map's keys sorted (named for its only use).
func sortedCheck[V any](m map[string]V) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// renderLabels renders a="x",b="y" with sorted keys.
func renderLabels(labels map[string]string) string {
	keys := make([]string, 0, len(labels))
	for k := range labels {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	parts := make([]string, 0, len(keys))
	for _, k := range keys {
		parts = append(parts, fmt.Sprintf("%s=%q", k, labels[k]))
	}
	return strings.Join(parts, ",")
}

// splitKey inverts makeKey: (name, labelPart) where labelPart is
// a="x",b="y" without braces ("" when the series has no labels).
func splitKey(key string) (string, string) {
	i := strings.IndexByte(key, '|')
	if i < 0 {
		return key, ""
	}
	return key[:i], key[i+1:]
}

// parseLabels inverts renderLabels ("a=\"x\",b=\"y\"") into a label map
// ("" → nil). Values are %q-quoted by renderLabels, so commas and quotes
// inside values survive the round-trip.
func parseLabels(s string) map[string]string {
	if s == "" {
		return nil
	}
	m := map[string]string{}
	i := 0
	for i < len(s) {
		eq := strings.IndexByte(s[i:], '=')
		if eq < 0 {
			break
		}
		key := s[i : i+eq]
		j := i + eq + 1
		if j >= len(s) || s[j] != '"' {
			break // defensive: not what renderLabels emits
		}
		start := j + 1
		j = start
		for j < len(s) {
			if s[j] == '\\' {
				j += 2 // skip the escaped char
				continue
			}
			if s[j] == '"' {
				break // closing quote
			}
			j++
		}
		if j >= len(s) {
			break // defensive: unterminated quote
		}
		if val, err := strconv.Unquote(s[start-1 : j+1]); err == nil {
			m[key] = val
		}
		i = j + 1
		if i < len(s) && s[i] == ',' {
			i++
		}
	}
	return m
}

// labeled renders name{labels} or bare name.
func labeled(name, labels string) string {
	if labels == "" {
		return name
	}
	return name + "{" + labels + "}"
}

// bucketLabel renders the brace content of a bucket line: le="0.005" or
// path="X",le="0.005".
func bucketLabel(labels, le string) string {
	if labels == "" {
		return "le=" + strconv.Quote(le)
	}
	return labels + ",le=" + strconv.Quote(le)
}
