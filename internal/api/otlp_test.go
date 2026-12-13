// SPDX-License-Identifier: AGPL-3.0-only

// otlp_test.go — the plan §20 opt-in end to end: with Config.OTLP set
// (and the logger wrapped by otlp.NewHandler, as cmdServe does), a live
// server under Run exports its logs and metrics to a fake OTLP endpoint:
//
//   - /v1/logs receives the server's slog records (the "listening" line
//     and request lines) with the service.name resource attribute
//   - /v1/metrics receives the registry (counters stripped of _total,
//     cumulative monotonic sums) plus the fresh gauges, on the
//     OTLPEvery period
//
// Default-off is proven by every other test in the package: no pusher,
// no exports.
package api_test

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Greg-GB/liaisely/internal/api"
	"github.com/Greg-GB/liaisely/internal/otlp"
)

// arrow is the transition separator the event log body uses.
const arrow = "→"

func TestOTLPExport(t *testing.T) {
	// The fake LGTM stack: records what it receives.
	var mu sync.Mutex
	var logsB, metsB [][]byte
	lgtn := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		mu.Lock()
		defer mu.Unlock()
		if r.URL.Path == "/v1/logs" {
			logsB = append(logsB, b)
		} else if r.URL.Path == "/v1/metrics" {
			metsB = append(metsB, b)
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer lgtn.Close()

	pusher, err := otlp.New(otlp.Config{
		Endpoint:       lgtn.URL,
		ServiceName:    "liaisely",
		ServiceVersion: "it",
		FlushInterval:  50 * time.Millisecond,
		Log:            slog.New(slog.NewJSONHandler(io.Discard, nil)),
	})
	if err != nil {
		t.Fatalf("otlp.New: %v", err)
	}
	inner := slog.NewJSONHandler(io.Discard, nil)
	log := slog.New(otlp.NewHandler(inner, pusher, slog.LevelInfo))

	addr := fmt.Sprintf("127.0.0.1:%d", freePort(t))
	srv, err := api.New(api.Config{
		Database:  filepath.Join(t.TempDir(), "otlp.db"),
		Listen:    addr,
		Token:     itToken,
		Version:   "it",
		Agent:     itAgent,
		OTLP:      pusher,
		OTLPEvery: 100 * time.Millisecond,
	}, log)
	if err != nil {
		t.Fatalf("api.New: %v", err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	runErr := make(chan error, 1)
	go func() { runErr <- srv.Run(ctx) }()

	deadline := time.Now().Add(5 * time.Second)
	// The first metrics tick proves the server is up (the listen precedes
	// it).
	for {
		if time.Now().After(deadline) {
			t.Fatalf("no metrics export within 5s")
		}
		mu.Lock()
		up := len(metsB) > 0
		mu.Unlock()
		if up {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	// One real request: the next export must carry an HTTP counter and a
	// request log line.
	req, _ := http.NewRequest("GET", "http://"+addr+"/api/v1/boards", nil)
	req.Header.Set("Authorization", "Bearer "+itToken)
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("GET /api/v1/boards: %v", err)
	}
	res.Body.Close()
	if res.StatusCode != http.StatusOK {
		t.Fatalf("GET /api/v1/boards: %d", res.StatusCode)
	}
	for {
		if time.Now().After(deadline) {
			t.Fatalf("no metrics export with an HTTP counter within 5s")
		}
		mu.Lock()
		hit := false
		for _, b := range metsB {
			if strings.Contains(string(b), "lia_http_requests") {
				hit = true
				break
			}
		}
		mu.Unlock()
		if hit {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	cancel()
	if err := <-runErr; err != nil && ctx.Err() == nil {
		t.Fatalf("Run: %v", err)
	}

	mu.Lock()
	defer mu.Unlock()
	if len(logsB) == 0 {
		t.Fatalf("no log exports")
	}

	// --- logs: the "listening" record with the service resource ----------
	var logPayload map[string]any
	if err := json.Unmarshal(logsB[0], &logPayload); err != nil {
		t.Fatalf("logs payload: %v\n%s", err, logsB[0])
	}
	rl := logPayload["resourceLogs"].([]any)[0].(map[string]any)
	resAttrs := rl["resource"].(map[string]any)["attributes"].([]any)
	svcName := ""
	for _, a := range resAttrs {
		if a.(map[string]any)["key"] == "service.name" {
			svcName = a.(map[string]any)["value"].(map[string]any)["stringValue"].(string)
		}
	}
	if svcName != "liaisely" {
		t.Errorf("service.name = %q", svcName)
	}
	sl := rl["scopeLogs"].([]any)[0].(map[string]any)
	var sawListening bool
	for _, lr := range sl["logRecords"].([]any) {
		lr := lr.(map[string]any)
		body, _ := lr["body"].(map[string]any)["stringValue"].(string)
		var m map[string]any
		if err := json.Unmarshal([]byte(body), &m); err != nil {
			t.Fatalf("log body is not JSON: %v (%q)", err, body)
		}
		if m["msg"] == "listening" {
			sawListening = true
			if m["level"] != "INFO" {
				t.Errorf("listening body level = %v", m["level"])
			}
			if len(lr["attributes"].([]any)) == 0 {
				t.Errorf("listening record has no attributes")
			}
		}
	}
	if !sawListening {
		t.Errorf("listening record not exported: %s", logsB[0])
	}
	// The request line must be exported too (it lands in a later flush),
	// as a JSON body carrying the request fields.
	var sawRequest bool
	for _, b := range logsB {
		var pl map[string]any
		if err := json.Unmarshal(b, &pl); err != nil {
			continue
		}
		for _, rl := range pl["resourceLogs"].([]any) {
			for _, sl := range rl.(map[string]any)["scopeLogs"].([]any) {
				for _, lr := range sl.(map[string]any)["logRecords"].([]any) {
					lr := lr.(map[string]any)
					body, _ := lr["body"].(map[string]any)["stringValue"].(string)
					var m map[string]any
					if err := json.Unmarshal([]byte(body), &m); err != nil {
						continue
					}
					if m["msg"] == "request" && m["method"] == "GET" && m["code"] == float64(200) {
						sawRequest = true
					}
				}
			}
		}
		if sawRequest {
			break
		}
	}
	if !sawRequest {
		t.Errorf("request log line not exported with its fields: %s", logsB)
	}

	// --- metrics: the export carrying the HTTP counter --------------------
	var lastMet map[string]any
	for _, b := range metsB {
		if strings.Contains(string(b), "lia_http_requests") {
			if err := json.Unmarshal(b, &lastMet); err != nil {
				t.Fatalf("metrics payload: %v", err)
			}
		}
	}
	rm := lastMet["resourceMetrics"].([]any)[0].(map[string]any)
	sm := rm["scopeMetrics"].([]any)[0].(map[string]any)
	byName := map[string]map[string]any{}
	for _, mm := range sm["metrics"].([]any) {
		mm := mm.(map[string]any)
		byName[mm["name"].(string)] = mm
	}
	// Counters are exported with the _total suffix stripped, as
	// cumulative monotonic sums.
	c := byName["lia_http_requests"]
	if c == nil {
		t.Fatalf("lia_http_requests missing: %v", byName)
	}
	sum := c["sum"].(map[string]any)
	if sum["isMonotonic"] != true || sum["aggregationTemporality"].(float64) != 2 {
		t.Errorf("not a cumulative monotonic sum: %v", sum)
	}
	if c["unit"] != "1" {
		t.Errorf("counter unit = %v", c["unit"])
	}
	// The fresh per-push gauges ride along.
	for _, name := range []string{"lia_activity_seq", "lia_db_bytes", "lia_agents_alive"} {
		g := byName[name]
		if g == nil {
			t.Errorf("gauge %s missing", name)
			continue
		}
		if g["gauge"] == nil {
			t.Errorf("%s is not a gauge: %v", name, g)
		}
	}
}

// TestOTLPEventLogs — the board's narrative as an OTLP log stream (plan
// M8, LIA-32). With Config.OTLP set, every committed activity-log entry is
// exported on the same /v1/logs stream as the request logs: one record per
// event, the body the human-readable line, the attributes the structured
// fields (kind/actor/board/task/from/to/note/seq). The note attribute is
// the truncated form (eventNoteMax + marker); the engine's own history is
// never truncated. This test's server logger is a plain discard handler,
// so the stream carries ONLY the event records — the count is exact.
func TestOTLPEventLogs(t *testing.T) {
	var mu sync.Mutex
	var logsB [][]byte
	lgtn := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		mu.Lock()
		defer mu.Unlock()
		if r.URL.Path == "/v1/logs" {
			logsB = append(logsB, b)
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer lgtn.Close()

	pusher, err := otlp.New(otlp.Config{
		Endpoint:       lgtn.URL,
		ServiceName:    "liaisely",
		ServiceVersion: "it",
		FlushInterval:  50 * time.Millisecond,
		Log:            slog.New(slog.NewJSONHandler(io.Discard, nil)),
	})
	if err != nil {
		t.Fatalf("otlp.New: %v", err)
	}
	addr := fmt.Sprintf("127.0.0.1:%d", freePort(t))
	srv, err := api.New(api.Config{
		Database: filepath.Join(t.TempDir(), "evlog.db"),
		Listen:   addr,
		Token:    itToken,
		Version:  "it",
		Agent:    itAgent,
		OTLP:     pusher,
	}, slog.New(slog.NewJSONHandler(io.Discard, nil)))
	if err != nil {
		t.Fatalf("api.New: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	runErr := make(chan error, 1)
	go func() { runErr <- srv.Run(ctx) }()

	deadline := time.Now().Add(5 * time.Second)
	for {
		res, err := http.Get("http://" + addr + "/healthz")
		if err == nil {
			res.Body.Close()
			if res.StatusCode == http.StatusOK {
				break
			}
		}
		if time.Now().After(deadline) {
			t.Fatalf("server did not come up")
		}
		time.Sleep(20 * time.Millisecond)
	}

	do := func(method, path, body string) int {
		var rd io.Reader
		if body != "" {
			rd = strings.NewReader(body)
		}
		req, _ := http.NewRequest(method, "http://"+addr+path, rd)
		req.Header.Set("Authorization", "Bearer "+itToken)
		req.Header.Set("X-Agent", "alice")
		if body != "" {
			req.Header.Set("Content-Type", "application/json")
		}
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("%s %s: %v", method, path, err)
		}
		res.Body.Close()
		return res.StatusCode
	}

	longNote := strings.Repeat("n", 500)
	if st := do("POST", "/api/v1/boards", `{"name":"ev"}`); st != http.StatusCreated {
		t.Fatalf("create board: %d", st)
	}
	if st := do("POST", "/api/v1/boards/ev/tasks", `{"title":"T"}`); st != http.StatusCreated {
		t.Fatalf("create task: %d", st)
	}
	if st := do("PATCH", "/api/v1/boards/ev/tasks/LIA-1", `{"status":"ready","version":1}`); st != http.StatusOK {
		t.Fatalf("move to ready: %d", st)
	}

	if st := do("POST", "/api/v1/boards/ev/tasks/LIA-1/claim", ""); st != http.StatusOK {
		t.Fatalf("claim: %d", st)
	}
	if st := do("POST", "/api/v1/boards/ev/tasks/LIA-1/done",
		`{"note":`+strconv.Quote(longNote)+`}`); st != http.StatusOK {
		t.Fatalf("done: %d", st)
	}

	// Wait until the LAST event (the done move) has been exported.
	waitStart := time.Now()
	for {
		mu.Lock()
		seen := false
		for _, b := range logsB {
			if strings.Contains(string(b), "in_progress"+arrow+"done") {
				seen = true
				break
			}
		}
		mu.Unlock()
		if seen || time.Since(waitStart) > 5*time.Second {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}

	mu.Lock()
	all := append([][]byte(nil), logsB...)
	mu.Unlock()
	cancel()
	if err := <-runErr; err != nil && ctx.Err() == nil {
		t.Fatalf("Run: %v", err)
	}

	// Collect the event records: the body is the plain narrative line, the
	// attributes carry the structured fields.
	type evRec struct {
		body  string
		attrs map[string]any
	}
	var evs []evRec
	for _, b := range all {
		var payload map[string]any
		if err := json.Unmarshal(b, &payload); err != nil {
			t.Fatalf("logs payload: %v\n%s", err, b)
		}
		rls, ok := payload["resourceLogs"].([]any)
		if !ok {
			continue
		}
		for _, rl := range rls {
			sls, ok := rl.(map[string]any)["scopeLogs"].([]any)
			if !ok {
				continue
			}
			for _, sl := range sls {
				lrs, ok := sl.(map[string]any)["logRecords"].([]any)
				if !ok {
					continue
				}
				for _, lr := range lrs {
					lr := lr.(map[string]any)
					// The pusher ships the body as ONE JSON line (level,
					// msg, and every attribute) — the log-line contract;
					// msg is the narrative line we match on.
					raw, _ := lr["body"].(map[string]any)["stringValue"].(string)
					var bodyMap map[string]any
					if err := json.Unmarshal([]byte(raw), &bodyMap); err != nil {
						t.Fatalf("log body is not JSON: %v (%q)", err, raw)
					}
					body, _ := bodyMap["msg"].(string)
					attrs := map[string]any{}
					if as, ok := lr["attributes"].([]any); ok {
						for _, a := range as {
							am := a.(map[string]any)
							attrs[am["key"].(string)] = am["value"]
						}
					}
					if _, ok := attrs["kind"]; !ok {
						continue // not an event record
					}
					evs = append(evs, evRec{body: body, attrs: attrs})
				}
			}
		}
	}
	describe := func() string {
		out := make([]string, 0, len(evs))
		for _, r := range evs {
			out = append(out, r.body)
		}
		return strings.Join(out, " | ")
	}
	if len(evs) != 5 {
		t.Fatalf("got %d event records, want 5: %s", len(evs), describe())
	}
	byBody := map[string]evRec{}
	for _, r := range evs {
		byBody[r.body] = r
	}
	attrStr := func(r evRec, k string) string {
		v, _ := r.attrs[k].(map[string]any)
		s, _ := v["stringValue"].(string)
		return s
	}

	// Board-level record: no task attribute, body is "<board> <kind>".
	got, ok := byBody["ev board-created"]
	if !ok {
		t.Fatalf("no board-created record: %s", describe())
	}
	if _, has := got.attrs["task"]; has {
		t.Errorf("board-created carries a task attr: %v", got.attrs)
	}
	if attrStr(got, "kind") != "board-created" || attrStr(got, "actor") != "alice" {
		t.Errorf("board-created attrs: %v", got.attrs)
	}

	// Task-level records: task attribute is the key, board attribute the board.
	// Claim is a move (ready → in_progress), so its body carries the
	// transition like any other.
	for _, wantBody := range []string{"LIA-1 task-created", "LIA-1 claimed ready" + arrow + "in_progress"} {
		got, ok := byBody[wantBody]
		if !ok {
			t.Fatalf("no %q record: %s", wantBody, describe())
		}
		if attrStr(got, "task") != "LIA-1" || attrStr(got, "board") != "ev" {
			t.Errorf("%s attrs: %v", wantBody, got.attrs)
		}
	}

	// The transitions carry from/to in body and attributes.
	got, ok = byBody["LIA-1 task-moved backlog"+arrow+"ready"]
	if !ok {
		t.Fatalf("no backlog->ready record: %s", describe())
	}
	if attrStr(got, "from") != "backlog" || attrStr(got, "to") != "ready" {
		t.Errorf("move attrs: %v", got.attrs)
	}
	got, ok = byBody["LIA-1 task-moved in_progress"+arrow+"done"]
	if !ok {
		t.Fatalf("no in_progress->done record: %s", describe())
	}
	if attrStr(got, "actor") != "alice" {
		t.Errorf("done actor: %v", got.attrs)
	}
	// The note attribute is the truncated form: eventNoteMax runes + marker.
	if want := longNote[:200] + "…"; attrStr(got, "note") != want {
		t.Errorf("note attr = %q (len %d), want len %d",
			attrStr(got, "note"), len(attrStr(got, "note")), len(want))
	}
	// Every record carries the seq attribute (the long-poll cursor).
	for _, r := range evs {
		if _, ok := r.attrs["seq"]; !ok {
			t.Errorf("%s: no seq attr", r.body)
		}
	}
}
