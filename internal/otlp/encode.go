// SPDX-License-Identifier: AGPL-3.0-only

// Package otlp — hand-rolled OTLP/JSON export for the serve process
// (plan §20 opt-in; no external dependency, the dependency list is
// pinned per §21).
//
// The board has no telemetry by default: LIAISELY_OTEL (with
// LIAISELY_OTEL_ENDPOINT) is an explicit operator opt-in that pushes the
// same two signals the board
// already exposes — slog JSON logs and the Prometheus metric set — as
// OTLP to an existing LGTM stack. Push failures never block the board:
// batches are dropped and counted, logged on the stdout side.
//
// What is sent (v1):
//   - logs   — every record the serve logger writes (request lines,
//     mutations, warnings). Each record's body is ONE JSON string
//     ({"level":...,"msg":...,"<attr>":...}): the log backends keep
//     only the body as the log line and drop record attributes, so the
//     structure must ride inside the line to survive in Loki/Grafana.
//     The attributes also stay on the record itself (harmless; useful
//     to any collector pipeline that maps them).
//   - metrics — registry counters/histograms plus the per-scrape gauges,
//     pushed on a fixed period
//
// Traces are not in v1: the engine has no spans; the durable activity
// log is the decision trace (plan §20 "domain observability IS the
// activity log").
package otlp

import (
	"encoding/json"
	"strconv"
	"strings"
	"time"

	"github.com/Greg-GB/liaisely/internal/metrics"
)

// ---- OTLP/JSON wire types (only the fields the stack needs) ----------------

// AnyValue is an OTLP typed value. JSON carries intValue as a string.
type AnyValue struct {
	StringValue *string  `json:"stringValue,omitempty"`
	IntValue    *string  `json:"intValue,omitempty"`
	BoolValue   *bool    `json:"boolValue,omitempty"`
	DoubleValue *float64 `json:"doubleValue,omitempty"`
}

func strv(s string) AnyValue     { return AnyValue{StringValue: &s} }
func intv(n int64) AnyValue      { v := strconv.FormatInt(n, 10); return AnyValue{IntValue: &v} }
func boolv(b bool) AnyValue      { return AnyValue{BoolValue: &b} }
func doublev(d float64) AnyValue { v := d; return AnyValue{DoubleValue: &v} }

// KeyValue is one attribute.
type KeyValue struct {
	Key   string   `json:"key"`
	Value AnyValue `json:"value"`
}

// Resource is the service identity attached to every export.
type Resource struct {
	Attributes        []KeyValue `json:"attributes"`
	DroppedAttributes int        `json:"droppedAttributes,omitempty"`
}

// InstrumentationScope identifies the exporting library.
type InstrumentationScope struct {
	Name    string `json:"name"`
	Version string `json:"version,omitempty"`
}

// ---- metrics ---------------------------------------------------------------

// ExportMetricsRequest is the OTLP /v1/metrics body.
type ExportMetricsRequest struct {
	ResourceMetrics []ResourceMetrics `json:"resourceMetrics"`
}

// ResourceMetrics is one resource's scope-metrics.
type ResourceMetrics struct {
	Resource     Resource       `json:"resource"`
	ScopeMetrics []ScopeMetrics `json:"scopeMetrics"`
}

// ScopeMetrics is one instrumentation scope's metrics.
type ScopeMetrics struct {
	Scope   InstrumentationScope `json:"scope"`
	Metrics []Metric             `json:"metrics"`
}

// Metric is one exported metric; exactly one data field is set.
type Metric struct {
	Name        string         `json:"name"`
	Description string         `json:"description,omitempty"`
	Unit        string         `json:"unit,omitempty"`
	Sum         *SumData       `json:"sum,omitempty"`
	Gauge       *GaugeData     `json:"gauge,omitempty"`
	Histogram   *HistogramData `json:"histogram,omitempty"`
}

// SumData is a (monotonic, cumulative) sum.
type SumData struct {
	DataPoints             []NumberDataPoint `json:"dataPoints"`
	AggregationTemporality int               `json:"aggregationTemporality"`
	IsMonotonic            bool              `json:"isMonotonic"`
}

// GaugeData is an unordered set of observations (latest value per series).
type GaugeData struct {
	DataPoints []NumberDataPoint `json:"dataPoints"`
}

// NumberDataPoint is one labeled value at one time.
type NumberDataPoint struct {
	TimeUnixNano string     `json:"timeUnixNano"`
	AsInt        string     `json:"asInt,omitempty"`
	AsDouble     *float64   `json:"asDouble,omitempty"`
	Attributes   []KeyValue `json:"attributes,omitempty"`
}

// HistogramData is a histogram; bucketCounts are per-bucket (non-cumulative).
type HistogramData struct {
	DataPoints             []HistogramDataPoint `json:"dataPoints"`
	AggregationTemporality int                  `json:"aggregationTemporality"`
}

// HistogramDataPoint is one labeled histogram at one time. Sum is a plain
// JSON number: OTLP-JSON follows the proto3 JSON mapping, where the
// sum field's DoubleValue well-known type collapses to a bare number
// (the LGTM stack's decoder rejects the wrapped object form).
type HistogramDataPoint struct {
	TimeUnixNano   string     `json:"timeUnixNano"`
	Count          string     `json:"count"`
	Sum            float64    `json:"sum,omitempty"`
	BucketCounts   []string   `json:"bucketCounts"`
	ExplicitBounds []float64  `json:"explicitBounds"`
	Attributes     []KeyValue `json:"attributes,omitempty"`
}

// ---- logs -------------------------------------------------------------------

// ExportLogsRequest is the OTLP /v1/logs body.
type ExportLogsRequest struct {
	ResourceLogs []ResourceLogs `json:"resourceLogs"`
}

// ResourceLogs is one resource's scope-logs.
type ResourceLogs struct {
	Resource  Resource    `json:"resource"`
	ScopeLogs []ScopeLogs `json:"scopeLogs"`
}

// ScopeLogs is one instrumentation scope's log records.
type ScopeLogs struct {
	Scope      InstrumentationScope `json:"scope"`
	LogRecords []LogRecord          `json:"logRecords"`
}

// LogRecord is one log record.
type LogRecord struct {
	TimeUnixNano      string     `json:"timeUnixNano,omitempty"`
	SeverityNumber    int        `json:"severityNumber,omitempty"`
	SeverityText      string     `json:"severityText,omitempty"`
	Body              AnyValue   `json:"body"`
	Attributes        []KeyValue `json:"attributes,omitempty"`
	DroppedAttributes int        `json:"droppedAttributes,omitempty"`
}

// ---- building payloads --------------------------------------------------------

// scopeName identifies this exporter in scope metadata.
const scopeName = "github.com/Greg-GB/liaisely/internal/otlp"

// Cumulative is the OTLP aggregation temporality for process-lifetime
// counters (the backend derives deltas between successive points).
const Cumulative = 2

// severity maps a slog level (int: Debug=-4, Info=0, Warn=4, Error=8) to
// its OTLP severity number and text.
func severity(level int) (int, string) {
	switch {
	case level < 0:
		return 5, "DEBUG"
	case level < 4:
		return 9, "INFO"
	case level < 8:
		return 17, "WARN"
	default:
		return 25, "ERROR"
	}
}

// NewResource builds the resource attribute set: service.name and
// service.version (the LGTM stack labels everything with service.name).
func NewResource(serviceName, serviceVersion string) Resource {
	attrs := []KeyValue{
		{Key: "service.name", Value: strv(serviceName)},
	}
	if serviceVersion != "" {
		attrs = append(attrs, KeyValue{Key: "service.version", Value: strv(serviceVersion)})
	}
	return Resource{Attributes: attrs}
}

// labelAttrs converts Prometheus-style labels to OTLP attributes (all
// values are strings).
func labelAttrs(labels map[string]string) []KeyValue {
	if len(labels) == 0 {
		return nil
	}
	out := make([]KeyValue, 0, len(labels))
	for k, v := range labels {
		out = append(out, KeyValue{Key: k, Value: strv(v)})
	}
	return out
}

// unitFor derives an OTLP unit from the metric name (the Prometheus name
// conventions the registry already follows).
func unitFor(name string) string {
	switch {
	case strings.HasSuffix(name, "_seconds"):
		return "s"
	case strings.HasSuffix(name, "_bytes"):
		return "By"
	default:
		return "1"
	}
}

// otlpMetricName normalizes a Prometheus name to its OTLP form: a
// monotonic counter drops the _total suffix (the OTLP→Prometheus
// convention re-adds it on ingestion).
func otlpMetricName(name string, isCounter bool) string {
	if isCounter {
		name = strings.TrimSuffix(name, "_total")
	}
	return name
}

// NewMetricsRequest builds the OTLP metrics export from a registry
// snapshot plus the fresh gauges. One ResourceMetrics, one scope, one
// Metric per series. Empty registry + gauges → empty request (the caller
// may skip pushing it).
func NewMetricsRequest(resource Resource, counters []metrics.Counter, hists []metrics.Histogram, gauges []metrics.Gauge) *ExportMetricsRequest {
	now := strconv.FormatInt(time.Now().UnixNano(), 10)
	metricsOut := make([]Metric, 0, len(counters)+len(hists)+len(gauges))
	for _, c := range counters {
		metricsOut = append(metricsOut, Metric{
			Name:        otlpMetricName(c.Name, true),
			Description: metrics.Help(c.Name),
			Unit:        "1",
			Sum: &SumData{
				DataPoints: []NumberDataPoint{{
					TimeUnixNano: now,
					AsInt:        strconv.FormatUint(c.Value, 10),
					Attributes:   labelAttrs(c.Labels),
				}},
				AggregationTemporality: Cumulative,
				IsMonotonic:            true,
			},
		})
	}
	for _, h := range hists {
		counts := make([]string, len(h.Counts))
		for i, n := range h.Counts {
			counts[i] = strconv.FormatUint(n, 10)
		}
		metricsOut = append(metricsOut, Metric{
			Name:        h.Name,
			Description: metrics.Help(h.Name),
			Unit:        unitFor(h.Name),
			Histogram: &HistogramData{
				DataPoints: []HistogramDataPoint{{
					TimeUnixNano:   now,
					Count:          strconv.FormatUint(h.Count, 10),
					Sum:            h.Sum,
					BucketCounts:   counts,
					ExplicitBounds: h.Buckets,
					Attributes:     labelAttrs(h.Labels),
				}},
				AggregationTemporality: Cumulative,
			},
		})
	}
	for _, g := range gauges {
		v := g.Value
		metricsOut = append(metricsOut, Metric{
			Name:        g.Name,
			Description: g.Help,
			Unit:        unitFor(g.Name),
			Gauge: &GaugeData{
				DataPoints: []NumberDataPoint{{
					TimeUnixNano: now,
					AsDouble:     &v,
					Attributes:   labelAttrs(g.Labels),
				}},
			},
		})
	}
	return &ExportMetricsRequest{
		ResourceMetrics: []ResourceMetrics{{
			Resource: resource,
			ScopeMetrics: []ScopeMetrics{{
				Scope:   InstrumentationScope{Name: scopeName},
				Metrics: metricsOut,
			}},
		}},
	}
}

// NewLogsRequest builds the OTLP logs export for a batch of records.
func NewLogsRequest(resource Resource, records []LogRecord) *ExportLogsRequest {
	return &ExportLogsRequest{
		ResourceLogs: []ResourceLogs{{
			Resource: resource,
			ScopeLogs: []ScopeLogs{{
				Scope:      InstrumentationScope{Name: scopeName},
				LogRecords: records,
			}},
		}},
	}
}

// MustMarshal is json.Marshal with a panic (all payload types here are
// structurally trivial and marshal without error).
func MustMarshal(v any) []byte {
	b, err := json.Marshal(v)
	if err != nil {
		panic(err)
	}
	return b
}
