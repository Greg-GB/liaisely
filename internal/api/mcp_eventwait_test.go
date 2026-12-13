// SPDX-License-Identifier: AGPL-3.0-only

// mcp_eventwait_test.go — the MCP face's held-channel seam
// (docs/dispatcher-engagement.md §1/§4, LIA-755): a board-scoped
// event_wait by a resolved identity IS a held channel for that agent —
// register before the wait, clear on return — and the delivery outcome
// rides on it (a held channel writes the delivered ack, a dead one
// writes the not-reached). Pinned over the streamable-HTTP /mcp wire
// (the same Host the stdio face serves): a mention while the call is in
// flight delivers to it; the same mention after the call returns does
// not.
package api_test

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"testing"
	"time"

	"github.com/Greg-GB/liaisely/internal/model"
)

// mcpRest performs one raw REST call against the mcpEnv server (the
// shared token, an optional agent identity).
func mcpRest(t *testing.T, e *mcpEnv, method, path, agent string, body []byte) (int, []byte) {
	t.Helper()
	var rdr io.Reader
	if body != nil {
		rdr = bytes.NewReader(body)
	}
	req, err := http.NewRequest(method, e.ts.URL+path, rdr)
	if err != nil {
		t.Fatalf("build request: %v", err)
	}
	req.Header.Set("Authorization", "Bearer "+mcpToken)
	if agent != "" {
		req.Header.Set("X-Agent", agent)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("%s %s: %v", method, path, err)
	}
	defer res.Body.Close()
	data, err := io.ReadAll(res.Body)
	if err != nil {
		t.Fatalf("read body: %v", err)
	}
	return res.StatusCode, data
}

// mcpMention posts a comment @mcp-agent as the named actor.
func mcpMention(t *testing.T, e *mcpEnv, board, taskKey, actor, body string) {
	t.Helper()
	b, _ := json.Marshal(map[string]any{"body": body, "at": "mcp-agent"})
	st, data := mcpRest(t, e, "POST", "/api/v1/boards/"+board+"/tasks/"+taskKey+"/comments", actor, b)
	if st != http.StatusCreated {
		t.Fatalf("mention by %s: %d %s", actor, st, data)
	}
}

// mcpEventKinds counts the engagement records for one target in a page.
func mcpCountTarget(evs []model.Event, kind model.EventKind, target string) int {
	n := 0
	for _, ev := range evs {
		if ev.Kind != kind {
			continue
		}
		m, _ := ev.Data.(map[string]any)
		if tgt, _ := m["target"].(string); tgt == target {
			n++
		}
	}
	return n
}

func TestMCPEventWaitChannel(t *testing.T) {
	e := newMCPEnv(t) // the host's default identity: "mcp-agent"

	// --- setup over the REST face -------------------------------------
	st, data := mcpRest(t, e, "POST", "/api/v1/boards", "mcp-agent",
		jsonMust(map[string]any{"name": "MCP Channel"}))
	var board model.Board
	if st != http.StatusCreated || json.Unmarshal(data, &board) != nil {
		t.Fatalf("create board: %d %s", st, data)
	}
	st, data = mcpRest(t, e, "POST", "/api/v1/boards/"+board.Key+"/tasks", "mcp-agent",
		jsonMust(map[string]any{"title": "the mcp row"}))
	var task model.Task
	if st != http.StatusCreated || json.Unmarshal(data, &task) != nil {
		t.Fatalf("create task: %d %s", st, data)
	}

	// The events snapshot (a tail read is not a held connection — no
	// register) is the raw record read.
	events := func() (model.EventsPage, int64) {
		st, data := mcpRest(t, e, "GET", "/api/v1/events?board="+board.Key+"&tail=200", "mcp-other", nil)
		var page model.EventsPage
		if st != http.StatusOK || json.Unmarshal(data, &page) != nil {
			t.Fatalf("events snapshot: %d %s", st, data)
		}
		return page, page.LastSeq
	}

	// 1. The channel is dead: a mention writes the not-reached.
	mcpMention(t, e, board.Key, task.Key, "mcp-other", "pre-connection")
	page, _ := events()
	if n := mcpCountTarget(page.Items, model.EventNotReached, "mcp-agent"); n != 1 {
		t.Fatalf("dead channel: %d not-reached for mcp-agent, want 1: %+v", n, page.Items)
	}
	if n := mcpCountTarget(page.Items, model.EventDelivered, "mcp-agent"); n != 0 {
		t.Fatalf("dead channel: %d delivered for mcp-agent, want 0", n)
	}

	// 2. The channel is alive: the event_wait call registers it. A
	// mention in flight delivers to the connection.
	_, since := events()
	type mcpWake struct {
		st  int
		raw []byte
		err error
	}
	ch := make(chan mcpWake, 1)
	go func() {
		body, err := json.Marshal(map[string]any{
			"jsonrpc": "2.0", "id": 1, "method": "tools/call",
			"params": map[string]any{
				"name": "event_wait",
				"arguments": map[string]any{
					"board": board.Key, "since": since, "timeout_s": 10,
				},
			},
		})
		if err != nil {
			ch <- mcpWake{err: err}
			return
		}
		req, err := http.NewRequest(http.MethodPost, e.ts.URL+"/mcp", bytes.NewReader(body))
		if err != nil {
			ch <- mcpWake{err: err}
			return
		}
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Accept", "application/json, text/event-stream")
		req.Header.Set("Authorization", "Bearer "+mcpToken)
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			ch <- mcpWake{err: err}
			return
		}
		defer res.Body.Close()
		raw, err := io.ReadAll(res.Body)
		if err != nil {
			ch <- mcpWake{err: err}
			return
		}
		ch <- mcpWake{st: res.StatusCode, raw: raw}
	}()
	time.Sleep(200 * time.Millisecond) // let the call attach (the channel is registered)
	mcpMention(t, e, board.Key, task.Key, "mcp-other", "in-flight")
	w := <-ch // the batch arrives on the connection
	if w.err != nil {
		t.Fatalf("event_wait call: %v", w.err)
	}
	if w.st != http.StatusOK {
		t.Fatalf("event_wait: %d %s", w.st, w.raw)
	}
	var rpc map[string]any
	if json.Unmarshal(w.raw, &rpc) != nil {
		t.Fatalf("event_wait reply is not JSON: %s", w.raw)
	}
	text := resultText(t, "event_wait", rpc["result"].(map[string]any))
	var woke model.EventsPage
	if json.Unmarshal([]byte(text), &woke) != nil {
		t.Fatalf("event_wait result is not an events page: %s", text)
	}
	if n := mcpCountTarget(woke.Items, model.EventDelivered, "mcp-agent"); n != 1 {
		t.Fatalf("held channel: %d delivered for mcp-agent on the woken page, want 1: %s", n, text)
	}
	if n := mcpCountTarget(woke.Items, model.EventNotReached, "mcp-agent"); n != 0 {
		t.Fatalf("held channel: %d not-reached for mcp-agent on the woken page, want 0", n)
	}

	// 3. The channel is dead again: the call returned — the seam's
	// clear-on-return ran — and the same mention now writes the
	// not-reached.
	mcpMention(t, e, board.Key, task.Key, "mcp-other", "post-connection")
	page, _ = events()
	if n := mcpCountTarget(page.Items, model.EventNotReached, "mcp-agent"); n != 2 {
		t.Fatalf("cleared channel: %d not-reached for mcp-agent, want 2: %+v", n, page.Items)
	}
	if n := mcpCountTarget(page.Items, model.EventDelivered, "mcp-agent"); n != 1 {
		t.Fatalf("cleared channel: %d delivered for mcp-agent, want the in-flight one", n)
	}
}

// jsonMust is a test-only marshal (fails on error, which cannot happen
// for the literal maps here).
func jsonMust(v any) []byte {
	b, err := json.Marshal(v)
	if err != nil {
		panic(err)
	}
	return b
}
