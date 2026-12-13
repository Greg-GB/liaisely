// SPDX-License-Identifier: AGPL-3.0-only

package otlp

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"github.com/Greg-GB/liaisely/internal/metrics"
)

// logRec is one pre-converted log record in the push buffer.
type logRec struct {
	ts    time.Time
	num   int    // OTLP severity number
	text  string // OTLP severity text
	body  string
	attrs []KeyValue
}

// Config configures a Pusher.
type Config struct {
	Endpoint string // OTLP HTTP base URL, e.g. "http://otlp.example:4318"
	// ServiceName / ServiceVersion become the service.name /
	// service.version resource attributes on every export.
	ServiceName    string
	ServiceVersion string
	// BatchSize: max log records per export (default 500).
	BatchSize int
	// FlushInterval: max time a record waits before export (default 5s).
	FlushInterval time.Duration
	// RequestTimeout: per-export HTTP timeout (default 10s).
	RequestTimeout time.Duration
	// BufferSize: push buffer capacity in records (default 4096).
	BufferSize int
	// Log: where push failures are reported. MUST be the plain stdout
	// logger, not an otlp-wrapped handler (no recursion).
	Log *slog.Logger
}

func (c *Config) withDefaults() {
	if c.BatchSize <= 0 {
		c.BatchSize = 500
	}
	if c.FlushInterval <= 0 {
		c.FlushInterval = 5 * time.Second
	}
	if c.RequestTimeout <= 0 {
		c.RequestTimeout = 10 * time.Second
	}
	if c.BufferSize <= 0 {
		c.BufferSize = 4096
	}
	if c.Log == nil {
		c.Log = slog.Default()
	}
}

// Pusher batches and pushes log records (and, on demand, metrics exports)
// to an OTLP HTTP endpoint. It never blocks the board: a full buffer
// drops records (Dropped counts them), and failed exports are counted
// (Failed) and warned once each.
type Pusher struct {
	cfg        Config
	resource   Resource
	client     *http.Client
	logsURL    string
	metricsURL string

	ch      chan logRec
	dropped atomic.Uint64
	failed  atomic.Uint64
	pushed  atomic.Uint64

	startOnce sync.Once
	closeOnce sync.Once
	started   chan struct{}
	done      chan struct{}
	stop      chan struct{}
}

// New builds a Pusher. The endpoint is validated (http/https with a
// host) but not dialed: a down LGTM stack must not stop the board.
func New(cfg Config) (*Pusher, error) {
	if cfg.Endpoint == "" {
		return nil, errors.New("otlp: empty endpoint")
	}
	u, err := url.Parse(cfg.Endpoint)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return nil, fmt.Errorf("otlp: invalid endpoint %q (want http(s)://host:port)", cfg.Endpoint)
	}
	cfg.withDefaults()
	base := cfg.Endpoint
	if len(base) > 0 && base[len(base)-1] == '/' {
		base = base[:len(base)-1]
	}
	p := &Pusher{
		cfg:        cfg,
		resource:   NewResource(cfg.ServiceName, cfg.ServiceVersion),
		client:     &http.Client{Timeout: cfg.RequestTimeout},
		logsURL:    base + "/v1/logs",
		metricsURL: base + "/v1/metrics",
		started:    make(chan struct{}),
		done:       make(chan struct{}),
		stop:       make(chan struct{}),
	}
	p.ch = make(chan logRec, cfg.BufferSize)
	return p, nil
}

// Start launches the flush loop (idempotent).
func (p *Pusher) Start() {
	p.startOnce.Do(func() {
		close(p.started)
		go p.loop()
	})
}

// Log enqueues one record for export (attrs already converted by the
// caller, e.g. the slog Handler). When the buffer is full the record is
// dropped and counted — a board mutation is never blocked or failed by
// telemetry.
func (p *Pusher) Log(ts time.Time, level int, msg string, attrs []KeyValue) {
	if !p.running() {
		return
	}
	num, text := severity(level)
	rec := logRec{
		ts:    ts,
		num:   num,
		text:  text,
		body:  msg,
		attrs: attrs,
	}
	select {
	case p.ch <- rec:
	default:
		p.dropped.Add(1)
		p.cfg.Log.Warn("otlp: buffer full, dropping log record",
			"buffer", p.cfg.BufferSize, "dropped_total", p.Dropped())
	}
}

func (p *Pusher) running() bool {
	select {
	case <-p.started:
		return true
	default:
		return false
	}
}

// MetricsRequest builds the OTLP metrics export for the current registry
// state (the serve metrics loop calls it per period).
func (p *Pusher) MetricsRequest(counters []metrics.Counter, hists []metrics.Histogram, gauges []metrics.Gauge) *ExportMetricsRequest {
	return NewMetricsRequest(p.resource, counters, hists, gauges)
}

// PushMetrics exports one metrics request to /v1/metrics (blocking,
// bounded by RequestTimeout; the caller runs in a background goroutine,
// never in the request path).
func (p *Pusher) PushMetrics(ctx context.Context, req *ExportMetricsRequest) {
	p.post(ctx, p.metricsURL, MustMarshal(req))
}

func (p *Pusher) pushLogs(batch []logRec) {
	records := make([]LogRecord, len(batch))
	for i, r := range batch {
		records[i] = LogRecord{
			TimeUnixNano:   strconv.FormatInt(r.ts.UnixNano(), 10),
			SeverityNumber: r.num,
			SeverityText:   r.text,
			// The body is ONE JSON string carrying level, msg and every
			// attribute: Loki (and any OTLP->logs backend) keeps only the
			// body as the log line and drops record attributes, so the
			// structure must ride inside the line to survive.
			Body:       strv(logJSONBody(r.text, r.body, r.attrs)),
			Attributes: r.attrs,
		}
	}
	p.post(context.Background(), p.logsURL, MustMarshal(NewLogsRequest(p.resource, records)))
}

// logJSONBody renders one log record as the JSON string that becomes the
// log line: {"level":"INFO","msg":"request","agent":"greg-gb","code":200}.
// The record's level and msg always win; an attribute key that collides
// with either ("level"/"msg") is dropped (board log calls never use those
// keys). json.Marshal sorts map keys, so the encoding is deterministic.
// Marshal cannot fail (every value is JSON-able); on the impossible
// error the bare message ships, so a logging quirk can never lose a log.
func logJSONBody(level, msg string, attrs []KeyValue) string {
	m := make(map[string]any, len(attrs)+2)
	for _, a := range attrs {
		m[a.Key] = anyToJSON(a.Value)
	}
	m["level"] = level
	m["msg"] = msg
	b, err := json.Marshal(m)
	if err != nil {
		return msg
	}
	return string(b)
}

// anyToJSON maps an OTLP typed value to its JSON form (int stays a
// number, not a string — Grafana's JSON view reads it as numeric).
func anyToJSON(v AnyValue) any {
	switch {
	case v.StringValue != nil:
		return *v.StringValue
	case v.IntValue != nil:
		if n, err := strconv.ParseInt(*v.IntValue, 10, 64); err == nil {
			return n
		}
		return *v.IntValue
	case v.BoolValue != nil:
		return *v.BoolValue
	case v.DoubleValue != nil:
		return *v.DoubleValue
	default:
		return nil
	}
}

func (p *Pusher) post(ctx context.Context, url string, body []byte) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(body))
	if err != nil {
		p.cfg.Log.Warn("otlp: build request", "err", err)
		return
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := p.client.Do(req)
	if err != nil {
		p.failed.Add(1)
		p.cfg.Log.Warn("otlp: push failed", "url", url, "err", err)
		return
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		p.failed.Add(1)
		p.cfg.Log.Warn("otlp: push rejected", "url", url, "status", resp.StatusCode)
		return
	}
	p.pushed.Add(1)
}

// Dropped is the number of records dropped for a full buffer.
func (p *Pusher) Dropped() uint64 { return p.dropped.Load() }

// Failed is the number of failed exports (logs or metrics).
func (p *Pusher) Failed() uint64 { return p.failed.Load() }

// Pushed is the number of successful exports.
func (p *Pusher) Pushed() uint64 { return p.pushed.Load() }

// Endpoint is the configured base URL (diagnostics, e.g. the "listening"
// log line).
func (p *Pusher) Endpoint() string { return p.cfg.Endpoint }

// Close stops the flush loop and flushes the buffer. Idempotent.
func (p *Pusher) Close() {
	p.closeOnce.Do(func() {
		close(p.stop)
		<-p.done
	})
}

// loop batches buffered records: flush at BatchSize, at FlushInterval, or
// at stop (with a final drain).
func (p *Pusher) loop() {
	defer close(p.done)
	t := time.NewTicker(p.cfg.FlushInterval)
	defer t.Stop()
	var batch []logRec
	flush := func() {
		if len(batch) == 0 {
			return
		}
		p.pushLogs(batch)
		batch = nil
	}
	for {
		select {
		case r := <-p.ch:
			batch = append(batch, r)
			if len(batch) >= p.cfg.BatchSize {
				flush()
			}
		case <-t.C:
			flush()
		case <-p.stop:
			flush()
			for {
				select {
				case r := <-p.ch:
					batch = append(batch, r)
					if len(batch) >= p.cfg.BatchSize {
						flush()
					}
				default:
					flush()
					return
				}
			}
		}
	}
}
