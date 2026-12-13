// SPDX-License-Identifier: AGPL-3.0-only

package otlp

import (
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"testing"
	"time"

	"github.com/Greg-GB/liaisely/internal/metrics"
)

func asMap(t *testing.T, b []byte) map[string]any {
	t.Helper()
	var m map[string]any
	if err := json.Unmarshal(b, &m); err != nil {
		t.Fatalf("unmarshal: %v\n%s", err, b)
	}
	return m
}

func TestSeverityMapping(t *testing.T) {
	cases := []struct {
		level    int
		wantNum  int
		wantText string
	}{
		{-4, 5, "DEBUG"},
		{0, 9, "INFO"},
		{4, 17, "WARN"},
		{8, 25, "ERROR"},
	}
	for _, c := range cases {
		n, tx := severity(c.level)
		if n != c.wantNum || tx != c.wantText {
			t.Errorf("severity(%d) = (%d, %q), want (%d, %q)", c.level, n, tx, c.wantNum, c.wantText)
		}
	}
}

func TestMetricsRequestEncoding(t *testing.T) {
	res := NewResource("liaisely", "0.9.0")
	counters := []metrics.Counter{
		{Name: "lia_claims_total", Labels: map[string]string{"agent": "opencode"}, Value: 3},
		{Name: "lia_http_requests_total", Labels: map[string]string{"method": "GET", "path": "/healthz", "code": "200"}, Value: 41},
	}
	hists := []metrics.Histogram{
		{Name: "lia_http_duration_seconds", Labels: map[string]string{"path": "/healthz"},
			Buckets: []float64{0.005, 0.01}, Counts: []uint64{40, 1}, Sum: 0.185, Count: 41},
	}
	gauges := []metrics.Gauge{
		{Name: "lia_agents_alive", Value: 2, Help: "Alive."},
		{Name: "lia_tasks_by_status", Labels: map[string]string{"board": "dev", "status": "todo"}, Value: 5},
	}
	b := MustMarshal(NewMetricsRequest(res, counters, hists, gauges))
	m := asMap(t, b)

	rm := m["resourceMetrics"].([]any)[0].(map[string]any)
	attrs := rm["resource"].(map[string]any)["attributes"].([]any)
	if len(attrs) != 2 {
		t.Fatalf("resource attrs = %v", attrs)
	}
	if v := attrs[0].(map[string]any)["value"].(map[string]any)["stringValue"]; v != "liaisely" {
		t.Errorf("service.name = %v", v)
	}
	if v := attrs[1].(map[string]any)["key"]; v != "service.version" {
		t.Errorf("second resource attr = %v", v)
	}
	sm := rm["scopeMetrics"].([]any)[0].(map[string]any)
	mets := sm["metrics"].([]any)
	if len(mets) != 5 {
		t.Fatalf("metrics count = %d", len(mets))
	}
	byName := map[string]map[string]any{}
	for _, mm := range mets {
		mm := mm.(map[string]any)
		byName[mm["name"].(string)] = mm
	}

	// counter: _total stripped, cumulative monotonic sum, asInt as string
	c := byName["lia_claims"]
	if c == nil {
		t.Fatalf("counter name not stripped: %v", byName)
	}
	sum := c["sum"].(map[string]any)
	if sum["aggregationTemporality"].(float64) != 2 {
		t.Errorf("temporality = %v", sum["aggregationTemporality"])
	}
	if sum["isMonotonic"] != true {
		t.Errorf("isMonotonic = %v", sum["isMonotonic"])
	}
	dp := sum["dataPoints"].([]any)[0].(map[string]any)
	if dp["asInt"] != "3" {
		t.Errorf("asInt = %v", dp["asInt"])
	}
	if len(dp["timeUnixNano"].(string)) != 19 {
		t.Errorf("timeUnixNano = %v (want 19-digit nanos)", dp["timeUnixNano"])
	}
	dpa := dp["attributes"].([]any)[0].(map[string]any)
	if dpa["key"] != "agent" || dpa["value"].(map[string]any)["stringValue"] != "opencode" {
		t.Errorf("counter attr = %v", dpa)
	}
	if c["unit"] != "1" {
		t.Errorf("counter unit = %v", c["unit"])
	}
	if c["description"] == "" {
		t.Errorf("counter description missing")
	}
	if byName["lia_http_requests"] == nil {
		t.Errorf("lia_http_requests_total not stripped: %v", byName)
	}

	// histogram: per-bucket (non-cumulative) counts, explicit bounds, unit "s"
	h := byName["lia_http_duration_seconds"]
	if h == nil {
		t.Fatalf("histogram missing: %v", byName)
	}
	hd := h["histogram"].(map[string]any)
	if hd["aggregationTemporality"].(float64) != 2 {
		t.Errorf("hist temporality = %v", hd["aggregationTemporality"])
	}
	hdp := hd["dataPoints"].([]any)[0].(map[string]any)
	bc := hdp["bucketCounts"].([]any)
	if len(bc) != 2 || bc[0] != "40" || bc[1] != "1" {
		t.Errorf("bucketCounts = %v", bc)
	}
	eb := hdp["explicitBounds"].([]any)
	if eb[0].(float64) != 0.005 || eb[1].(float64) != 0.01 {
		t.Errorf("explicitBounds = %v", eb)
	}
	if hdp["count"] != "41" {
		t.Errorf("count = %v", hdp["count"])
	}
	// sum is a bare JSON number (proto3 JSON mapping for DoubleValue)
	if hdp["sum"] != 0.185 {
		t.Errorf("sum = %v", hdp["sum"])
	}
	if h["unit"] != "s" {
		t.Errorf("hist unit = %v", h["unit"])
	}

	// gauges: asDouble, unit derived
	g := byName["lia_agents_alive"]
	if g == nil {
		t.Fatalf("gauge missing: %v", byName)
	}
	gd := g["gauge"].(map[string]any)
	gdp := gd["dataPoints"].([]any)[0].(map[string]any)
	if gdp["asDouble"] != 2.0 {
		t.Errorf("gauge value = %v", gdp["asDouble"])
	}
	if g["unit"] != "1" {
		t.Errorf("gauge unit = %v", g["unit"])
	}
	if byName["lia_tasks_by_status"] == nil {
		t.Errorf("labeled gauge missing")
	}
}

func TestLogsRequestEncoding(t *testing.T) {
	res := NewResource("liaisely", "")
	records := []LogRecord{{
		TimeUnixNano:   "111",
		SeverityNumber: 9,
		SeverityText:   "INFO",
		Body:           strv("request"),
		Attributes:     []KeyValue{{Key: "agent", Value: strv("opencode")}},
	}}
	m := asMap(t, MustMarshal(NewLogsRequest(res, records)))
	rl := m["resourceLogs"].([]any)[0].(map[string]any)
	sl := rl["scopeLogs"].([]any)[0].(map[string]any)
	lr := sl["logRecords"].([]any)[0].(map[string]any)
	if lr["severityNumber"].(float64) != 9 || lr["severityText"] != "INFO" {
		t.Errorf("severity = %v %v", lr["severityNumber"], lr["severityText"])
	}
	if lr["body"].(map[string]any)["stringValue"] != "request" {
		t.Errorf("body = %v", lr["body"])
	}
	if lr["timeUnixNano"] != "111" {
		t.Errorf("timeUnixNano = %v", lr["timeUnixNano"])
	}
	// version-less resource has exactly one attribute
	if attrs := rl["resource"].(map[string]any)["attributes"].([]any); len(attrs) != 1 {
		t.Errorf("resource attrs = %v", attrs)
	}
}

func TestConvertAttrs(t *testing.T) {
	out, dropped := convertAttrs("grp", []slog.Attr{
		{Key: "agent", Value: slog.StringValue("opencode")},
		{Key: "n", Value: slog.Int64Value(7)},
		{Key: "f", Value: slog.Float64Value(1.5)},
		{Key: "b", Value: slog.BoolValue(true)},
		{Key: "d", Value: slog.DurationValue(250 * time.Millisecond)},
		{Key: "t", Value: slog.TimeValue(time.Date(2026, 11, 2, 3, 4, 5, 0, time.UTC))},
		{Key: "err", Value: slog.AnyValue(errors.New("boom"))},
		{Key: "grp2", Value: slog.GroupValue(slog.String("x", "y"))},
	})
	if dropped != 0 {
		t.Fatalf("dropped = %d", dropped)
	}
	byKey := map[string]any{}
	for _, kv := range out {
		switch v := kv.Value; {
		case v.StringValue != nil:
			byKey[kv.Key] = *v.StringValue
		case v.IntValue != nil:
			byKey[kv.Key] = *v.IntValue
		case v.DoubleValue != nil:
			byKey[kv.Key] = *v.DoubleValue
		case v.BoolValue != nil:
			byKey[kv.Key] = *v.BoolValue
		default:
			byKey[kv.Key] = fmt.Sprintf("<%+v>", v)
		}
	}
	want := map[string]any{
		"grp.agent":  "opencode",
		"grp.n":      "7",
		"grp.f":      1.5,
		"grp.b":      true,
		"grp.d":      0.25,
		"grp.t":      "2026-11-02T03:04:05Z",
		"grp.err":    "boom",
		"grp.grp2.x": "y",
	}
	for k, v := range want {
		if byKey[k] != v {
			t.Errorf("%s = %v, want %v", k, byKey[k], v)
		}
	}
	// group with no key of its own inherits the prefix
	out2, _ := convertAttrs("top", []slog.Attr{{Key: "", Value: slog.GroupValue(slog.String("a", "b"))}})
	if len(out2) != 1 || out2[0].Key != "top.a" {
		t.Errorf("anonymous group = %v", out2)
	}
}

func TestUnitFor(t *testing.T) {
	if unitFor("lia_http_duration_seconds") != "s" {
		t.Errorf("seconds unit")
	}
	if unitFor("lia_db_bytes") != "By" {
		t.Errorf("bytes unit")
	}
	if unitFor("lia_agents_alive") != "1" {
		t.Errorf("plain unit")
	}
}
