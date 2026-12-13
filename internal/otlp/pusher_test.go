// SPDX-License-Identifier: AGPL-3.0-only

package otlp

import (
	"bytes"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Greg-GB/liaisely/internal/metrics"
)

// capture is a test LGTM stack: records the /v1/logs and /v1/metrics
// bodies it accepts. hits counts every request received (including
// refused ones). When block is non-nil, handlers stall until it is
// closed (for deterministic overflow tests).
type capture struct {
	mu    sync.Mutex
	logs  [][]byte
	mets  [][]byte
	fail  bool          // answer 500
	block chan struct{} // stall handlers until closed
	hits  atomic.Int64
}

func (c *capture) handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/v1/logs", c.recv("logs"))
	mux.HandleFunc("/v1/metrics", c.recv("metrics"))
	return mux
}

func (c *capture) recv(what string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		c.hits.Add(1)
		if c.block != nil {
			<-c.block
		}
		b, _ := io.ReadAll(r.Body)
		c.mu.Lock()
		defer c.mu.Unlock()
		if c.fail {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		if what == "logs" {
			c.logs = append(c.logs, b)
		} else {
			c.mets = append(c.mets, b)
		}
	}
}

func (c *capture) count(what string) int {
	c.mu.Lock()
	defer c.mu.Unlock()
	if what == "logs" {
		return len(c.logs)
	}
	return len(c.mets)
}

func newTestPusher(t *testing.T, srv *httptest.Server, cfg Config) *Pusher {
	t.Helper()
	cfg.Endpoint = srv.URL
	cfg.ServiceName = "liaisely-test"
	if cfg.Log == nil {
		cfg.Log = slog.New(slog.NewJSONHandler(io.Discard, nil))
	}
	p, err := New(cfg)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	p.Start()
	t.Cleanup(p.Close)
	return p
}

// jsonMap unmarshals one JSON object (a log body string) into a map.
func jsonMap(s string) (map[string]any, error) {
	var m map[string]any
	err := json.Unmarshal([]byte(s), &m)
	return m, err
}

func TestLogJSONBody(t *testing.T) {
	// Every record type, in one object; ints stay numbers.
	got := logJSONBody("INFO", "request", []KeyValue{
		{Key: "agent", Value: strv("greg-gb")},
		{Key: "code", Value: intv(200)},
		{Key: "ok", Value: boolv(true)},
		{Key: "frac", Value: doublev(1.5)},
	})
	m, err := jsonMap(got)
	if err != nil {
		t.Fatalf("not JSON: %v (%q)", err, got)
	}
	if m["msg"] != "request" || m["level"] != "INFO" {
		t.Errorf("record fields = %v", m)
	}
	if m["agent"] != "greg-gb" || m["code"] != float64(200) || m["ok"] != true || m["frac"] != 1.5 {
		t.Errorf("attribute fields = %v", m)
	}
	// No attributes: still valid JSON, level + msg only.
	nm, err := jsonMap(logJSONBody("WARN", "buffer full", nil))
	if err != nil {
		t.Fatalf("not JSON: %v", err)
	}
	if len(nm) != 2 || nm["msg"] != "buffer full" || nm["level"] != "WARN" {
		t.Errorf("no-attr body = %v", nm)
	}
	// Collision: the record's level/msg win; the colliding attrs drop.
	cm, err := jsonMap(logJSONBody("ERROR", "boom", []KeyValue{
		{Key: "msg", Value: strv("imposter")},
		{Key: "level", Value: strv("falsified")},
		{Key: "err", Value: strv("real")},
	}))
	if err != nil {
		t.Fatalf("not JSON: %v", err)
	}
	if cm["msg"] != "boom" || cm["level"] != "ERROR" || cm["err"] != "real" {
		t.Errorf("collision body = %v", cm)
	}
	if len(cm) != 3 {
		t.Errorf("colliding keys must drop, body = %v", cm)
	}
	// Deterministic: the same input always renders the same string.
	if again := logJSONBody("INFO", "request", []KeyValue{{Key: "agent", Value: strv("greg-gb")}}); again != logJSONBody("INFO", "request", []KeyValue{{Key: "agent", Value: strv("greg-gb")}}) {
		t.Errorf("encoding not deterministic")
	}
}

func waitCount(t *testing.T, cap *capture, what string, n int) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if cap.count(what) >= n {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %d %s exports (got %d)", n, what, cap.count(what))
}

func waitHits(t *testing.T, cap *capture, n int64) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if cap.hits.Load() >= n {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %d requests (got %d)", n, cap.hits.Load())
}

func TestPusherLogsE2E(t *testing.T) {
	cap := &capture{}
	srv := httptest.NewServer(cap.handler())
	defer srv.Close()
	p := newTestPusher(t, srv, Config{FlushInterval: 20 * time.Millisecond, BatchSize: 2})

	p.Log(time.Now(), 0, "request", []KeyValue{{Key: "agent", Value: strv("opencode")}})
	p.Log(time.Now(), 8, "boom", []KeyValue{{Key: "code", Value: intv(500)}})
	waitCount(t, cap, "logs", 1)

	cap.mu.Lock()
	var payload map[string]any
	if err := json.Unmarshal(cap.logs[0], &payload); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	rl := payload["resourceLogs"].([]any)[0].(map[string]any)
	sl := rl["scopeLogs"].([]any)[0].(map[string]any)
	records := sl["logRecords"].([]any)
	cap.mu.Unlock()
	if len(records) != 2 {
		t.Fatalf("records = %d, want 2 (batched)", len(records))
	}
	r0 := records[0].(map[string]any)
	// The body is the log line: level + msg + every attribute, in one
	// JSON object.
	body0, ok := r0["body"].(map[string]any)["stringValue"].(string)
	if !ok {
		t.Fatalf("body not a string: %v", r0["body"])
	}
	m0, err := jsonMap(body0)
	if err != nil {
		t.Fatalf("body is not JSON: %v (%q)", err, body0)
	}
	if m0["msg"] != "request" || m0["level"] != "INFO" || m0["agent"] != "opencode" {
		t.Errorf("body fields = %v", m0)
	}
	if r0["severityNumber"].(float64) != 9 {
		t.Errorf("severity = %v", r0["severityNumber"])
	}
	attr := r0["attributes"].([]any)[0].(map[string]any)
	if attr["key"] != "agent" || attr["value"].(map[string]any)["stringValue"] != "opencode" {
		t.Errorf("attr = %v", attr)
	}
	// The error record: severity text in the body, int attribute as a number.
	r1 := records[1].(map[string]any)
	body1, _ := r1["body"].(map[string]any)["stringValue"].(string)
	m1, err := jsonMap(body1)
	if err != nil {
		t.Fatalf("body is not JSON: %v (%q)", err, body1)
	}
	if m1["msg"] != "boom" || m1["level"] != "ERROR" || m1["code"] != float64(500) {
		t.Errorf("body fields = %v", m1)
	}
	if v := rl["resource"].(map[string]any)["attributes"].([]any)[0].(map[string]any)["value"].(map[string]any)["stringValue"]; v != "liaisely-test" {
		t.Errorf("service.name = %v", v)
	}
	if p.Pushed() == 0 {
		t.Errorf("Pushed() = 0")
	}
}

func TestPusherMetricsE2E(t *testing.T) {
	cap := &capture{}
	srv := httptest.NewServer(cap.handler())
	defer srv.Close()
	p := newTestPusher(t, srv, Config{})

	reg := metrics.New()
	metrics.NewObserver(reg).OnClaim("", "x")
	c, h := reg.Snapshot()
	req := p.MetricsRequest(c, h, nil)
	p.PushMetrics(t.Context(), req)
	waitCount(t, cap, "metrics", 1)

	cap.mu.Lock()
	var payload map[string]any
	if err := json.Unmarshal(cap.mets[0], &payload); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	cap.mu.Unlock()
	rm := payload["resourceMetrics"].([]any)[0].(map[string]any)
	sm := rm["scopeMetrics"].([]any)[0].(map[string]any)
	found := false
	for _, mm := range sm["metrics"].([]any) {
		if mm.(map[string]any)["name"] == "lia_claims" {
			found = true
		}
	}
	if !found {
		t.Errorf("lia_claims not in metrics export: %v", sm["metrics"])
	}
}

func TestPusherOverflowDrops(t *testing.T) {
	cap := &capture{block: make(chan struct{})}
	srv := httptest.NewServer(cap.handler())
	defer srv.Close()
	// 1-slot buffer, BatchSize 1: the loop's first flush blocks on the
	// stalled server, so at most one record is ever in flight and the
	// rest must drop, not block the board.
	p := newTestPusher(t, srv, Config{BufferSize: 1, BatchSize: 1, FlushInterval: time.Hour})
	p.Log(time.Now(), 0, "0", nil)
	waitHits(t, cap, 1) // the handler counted it: the loop is now stalled
	// inside the first flush (the handler is blocked on cap.block)
	p.Log(time.Now(), 0, "1", nil) // the 1-slot buffer takes it
	p.Log(time.Now(), 0, "2", nil) // dropped
	p.Log(time.Now(), 0, "3", nil) // dropped
	p.Log(time.Now(), 0, "4", nil) // dropped
	if p.Dropped() != 3 {
		t.Errorf("Dropped() = %d, want 3", p.Dropped())
	}
	close(cap.block)             // release the stalled server
	waitCount(t, cap, "logs", 2) // the second flush delivers the buffered record
	if p.Failed() != 0 {
		t.Errorf("Failed() = %d, want 0", p.Failed())
	}
}

func TestPusherFailureCounted(t *testing.T) {
	cap := &capture{fail: true}
	srv := httptest.NewServer(cap.handler())
	defer srv.Close()
	p := newTestPusher(t, srv, Config{FlushInterval: 20 * time.Millisecond})
	p.Log(time.Now(), 0, "will fail", nil)
	waitHits(t, cap, 1) // the server received it (and answered 500)
	// The client's Failed() only moves once the push loop has parsed the
	// response — a different event from the handler answering 500. On a
	// loaded host the assert can fire first, so poll the counter with a
	// deadline instead of asserting on the server-side hit.
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) && p.Failed() == 0 {
		time.Sleep(5 * time.Millisecond)
	}
	if p.Failed() == 0 {
		t.Errorf("Failed() = 0 after 500")
	}
	if p.Pushed() != 0 {
		t.Errorf("Pushed() = %d after 500", p.Pushed())
	}
}

func TestNewValidation(t *testing.T) {
	if _, err := New(Config{}); err == nil {
		t.Error("empty endpoint accepted")
	}
	if _, err := New(Config{Endpoint: "not-an-url"}); err == nil {
		t.Error("short endpoint accepted")
	}
	// trailing slash must not double the path
	p, err := New(Config{Endpoint: "http://h:4318/"})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	if p.logsURL != "http://h:4318/v1/logs" {
		t.Errorf("logsURL = %q", p.logsURL)
	}
}

// TestHandlerTees checks the slog Handler: stdout JSON and the pusher
// both get the record, WithAttrs/WithGroup land as flattened attributes.
func TestHandlerTees(t *testing.T) {
	cap := &capture{}
	srv := httptest.NewServer(cap.handler())
	defer srv.Close()
	p := newTestPusher(t, srv, Config{FlushInterval: 20 * time.Millisecond})

	var buf bytes.Buffer
	inner := slog.NewJSONHandler(&buf, &slog.HandlerOptions{Level: slog.LevelInfo})
	log := slog.New(NewHandler(inner, p, slog.LevelInfo))
	log = log.WithGroup("board").With(slog.String("key", "dev"))
	log.Info("request", "agent", "opencode", "code", 200)

	if !strings.Contains(buf.String(), `"key":"dev"`) || !strings.Contains(buf.String(), `"msg":"request"`) {
		t.Errorf("inner JSON missing fields: %s", buf.String())
	}
	waitCount(t, cap, "logs", 1)
	cap.mu.Lock()
	var payload map[string]any
	if err := json.Unmarshal(cap.logs[0], &payload); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	rl := payload["resourceLogs"].([]any)[0].(map[string]any)
	sl := rl["scopeLogs"].([]any)[0].(map[string]any)
	r0 := sl["logRecords"].([]any)[0].(map[string]any)
	cap.mu.Unlock()
	// renderString reads a KeyValue value back as its string form
	// (stringValue as-is, intValue as its digits).
	renderString := func(v map[string]any) string {
		if s, ok := v["stringValue"]; ok {
			return s.(string)
		}
		return v["intValue"].(string)
	}
	attrs := map[string]string{}
	for _, a := range r0["attributes"].([]any) {
		a := a.(map[string]any)
		attrs[a["key"].(string)] = renderString(a["value"].(map[string]any))
	}
	if attrs["board.key"] != "dev" || attrs["board.agent"] != "opencode" || attrs["board.code"] != "200" {
		t.Errorf("attrs = %v (want board.key=dev, board.agent=opencode, board.code=200)", attrs)
	}
}

func TestHandlerRespectsLevel(t *testing.T) {
	cap := &capture{}
	srv := httptest.NewServer(cap.handler())
	defer srv.Close()
	p := newTestPusher(t, srv, Config{FlushInterval: 20 * time.Millisecond})
	var buf bytes.Buffer
	log := slog.New(NewHandler(slog.NewJSONHandler(&buf, nil), p, slog.LevelWarn))
	log.Debug("hidden")
	log.Info("also hidden")
	log.Warn("shown")
	time.Sleep(50 * time.Millisecond)
	if cap.count("logs") != 1 {
		t.Errorf("exports = %d, want 1 (warn only)", cap.count("logs"))
	}
	if !strings.Contains(buf.String(), "shown") || strings.Contains(buf.String(), "hidden") {
		t.Errorf("inner handler level broken: %s", buf.String())
	}
}
