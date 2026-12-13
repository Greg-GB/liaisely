// SPDX-License-Identifier: AGPL-3.0-only

// push.go — the owner push channel (LIA-440, docs/llm-surfaces.md
// §4b, product-direction.md §6): the opt-in delivery of the board's
// wake conditions to the operator. The ghpoll shape: a zero Config is
// OFF (no goroutine, no outbound calls — the board never phones home
// unless the operator opts in, the LIAISELY_OTEL precedent);
// activation is the operator's env (LIAISELY_OWNER_PUSH_URL, mapped by
// the CLI onto Config.URL).
//
// Deterministic delivery: no LLM on the delivery path. The envelope is
// a small JSON object built from the trigger event — board, task,
// condition, seq (plus mark when the condition is an attention mark) —
// POSTed to the operator's webhook.
//
// One goroutine, serial by construction (the poller's shape): the tick
// tails the durable event log since the cursor and delivers every new
// wake condition in order. A failed delivery HOLDS the cursor (the
// trigger retries on the next tick); its mark is rate-limited to one
// owner-push-failed event per trigger per quiet window (the
// mergeFailureQuietWindow precedent — visible, not noisy).
//
// ponytail: one dead target stalls the queue behind it (no per-trigger
// skip); the upgrade path is a per-trigger attempt ceiling + skip.
package ownerpush

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"time"

	"github.com/Greg-GB/liaisely/internal/logic"
	"github.com/Greg-GB/liaisely/internal/model"
	"github.com/Greg-GB/liaisely/internal/store"
)

// Delivery failure classes (closed vocabulary, the merger.go precedent):
// what a failed delivery WAS.
const (
	// ClassRefused — the target answered 4xx: the channel reached it,
	// it declined the envelope.
	ClassRefused = "refused"
	// ClassUnreachable — transport failure, timeout, or a 5xx answer.
	ClassUnreachable = "unreachable"
)

// quietWindow rate-limits the failure marks (the mergeFailureQuietWindow
// precedent): one owner-push-failed event per trigger per window.
const quietWindow = 5 * time.Minute

// Config is the channel's opt-in configuration. A zero Config is OFF.
type Config struct {
	// URL is the operator's webhook target (the LIAISELY_OWNER_PUSH_URL
	// env): a webhook POST with the small JSON envelope.
	URL string
	// Interval is the event-tail cadence (default: 5s).
	Interval time.Duration
	// Timeout bounds one delivery POST (default: 10s). The tick is
	// serial, so a slow target delays the next tick — it cannot overlap
	// itself.
	Timeout time.Duration
	// HTTP is a test hook (the Merger.HTTP precedent); nil = a client
	// built from Timeout.
	HTTP *http.Client
}

// Enabled reports whether the opt-in is set.
func (c Config) Enabled() bool { return c.URL != "" }

// Pusher is the channel. It holds no mutable shared state: Run is its
// only caller of the tick path, and the cursor is its state (derived
// from the durable log at startup, advanced in memory after).
type Pusher struct {
	db   store.Queryer
	core *logic.Core
	log  *slog.Logger
	url  string
	fast time.Duration
	http *http.Client
}

// New wires a Pusher from config (cfg must be Enabled; the api layer
// gates on that).
func New(cfg Config, db store.Queryer, core *logic.Core, log *slog.Logger) *Pusher {
	fast := cfg.Interval
	if fast <= 0 {
		fast = 5 * time.Second
	}
	to := cfg.Timeout
	if to <= 0 {
		to = 10 * time.Second
	}
	client := cfg.HTTP
	if client == nil {
		client = &http.Client{Timeout: to}
	}
	return &Pusher{db: db, core: core, log: log, url: cfg.URL, fast: fast, http: client}
}

// Run drives the channel until ctx is done. The first tail is the
// board-restart catch-up (the cursor resumes from the durable log —
// a trigger pending at restart retries; a trigger that already
// delivered is not redelivered).
func (p *Pusher) Run(ctx context.Context) {
	cursor := p.resumeCursor(ctx)
	p.log.Info("owner push channel running", "target", p.url, "cadence", p.fast.String(), "cursor", cursor)
	p.tick(ctx, &cursor)
	t := time.NewTicker(p.fast)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			p.tick(ctx, &cursor)
		}
	}
}

// resumeCursor derives the tail cursor from the durable log (no new
// state): the newest trigger seq a successful delivery carried. The
// cursor only advances past a trigger on success, so every trigger
// below it succeeded before the restart — nothing pending lies below
// it. Zero when the channel never delivered.
func (p *Pusher) resumeCursor(ctx context.Context) int64 {
	evs, err := store.ListEventsFiltered(ctx, p.db, model.EventFilter{
		Kind: string(model.EventOwnerPush),
		Tail: 200,
	})
	if err != nil {
		p.log.Warn("owner push: read resume cursor", "err", err)
		return 0
	}
	var cursor int64
	for _, e := range evs {
		if seq, ok := triggerSeq(e.DataJSON); ok && seq > cursor {
			cursor = seq
		}
	}
	return cursor
}

// tick tails the durable log since the cursor and delivers every new
// wake condition, in order. A failed delivery returns without
// advancing past its trigger: the next tick retries it (and, behind
// it, nothing else — the queue is serial and ordered).
func (p *Pusher) tick(ctx context.Context, cursor *int64) {
	evs, err := store.ListEvents(ctx, p.db, "", *cursor, 200)
	if err != nil {
		p.log.Warn("owner push: event tail", "err", err)
		return
	}
	roles := newTickRoles(p.core)
	for _, ev := range evs {
		if ctx.Err() != nil {
			return
		}
		if ev.TaskKey == nil || *ev.TaskKey == "" {
			p.advance(cursor, ev.Seq) // board-level event: no task to push for
			continue
		}
		cond, mark, ok := p.wake(ctx, ev, roles)
		if !ok {
			p.advance(cursor, ev.Seq)
			continue
		}
		if p.deliver(ctx, ev.Board, *ev.TaskKey, cond, ev.Seq, mark) {
			p.advance(cursor, ev.Seq)
		} else {
			return // hold: retry this trigger on the next tick
		}
	}
}

// advance moves the cursor past one handled event (it never moves
// backwards: a trigger older than the cursor was handled already).
func (p *Pusher) advance(cursor *int64, seq int64) {
	if seq > *cursor {
		*cursor = seq
	}
}

// tickRoles is one tick's board-role cache: the terminal-role status
// keys and the active status key, per board, read on demand (a local
// DB read per board per tick — the workflow rarely changes, and the
// read is the law, not a memo).
type tickRoles struct {
	core   *logic.Core
	ends   map[string]map[string]bool
	active map[string]string
}

func newTickRoles(core *logic.Core) *tickRoles {
	return &tickRoles{core: core, ends: map[string]map[string]bool{}, active: map[string]string{}}
}

func (r *tickRoles) endsFor(ctx context.Context, board string) map[string]bool {
	if e, ok := r.ends[board]; ok {
		return e
	}
	e := map[string]bool{}
	b, err := r.core.GetBoard(ctx, board)
	if err == nil && b.Workflow != nil {
		for _, s := range b.Workflow.Statuses {
			if s.Role == model.RoleEnd {
				e[s.Key] = true
			}
		}
	}
	r.ends[board] = e
	return e
}

func (r *tickRoles) activeFor(ctx context.Context, board string) string {
	if a, ok := r.active[board]; ok {
		return a
	}
	a, _ := r.core.ActiveStatus(ctx, board)
	r.active[board] = a
	return a
}

// wake classifies one event as a wake condition (and the mark text for
// the attention class). The three classes (the acceptance's list):
//
//   - attention-mark: a task-patched whose fields carry a NON-NULL
//     attention_reason — a new or changed mark (the clear event,
//     attention_reason null, is not a wake).
//   - terminal: a task-moved into a terminal-role status (the
//     workflow's end-role keys — never the literal names).
//   - awaiting-merge: a pr-fact entering the open state while the row
//     sits in the active role — the row has entered the owner's merge
//     queue.
func (p *Pusher) wake(ctx context.Context, ev *store.Event, roles *tickRoles) (cond, mark string, ok bool) {
	var data map[string]any
	if ev.DataJSON != "" {
		if err := json.Unmarshal([]byte(ev.DataJSON), &data); err != nil {
			return "", "", false
		}
	}
	switch ev.Kind {
	case string(model.EventTaskPatched):
		fields, _ := data["fields"].(map[string]any)
		ar, present := fields["attention_reason"]
		if !present || ar == nil {
			return "", "", false
		}
		s, _ := ar.(string)
		if s == "" {
			return "", "", false
		}
		return "attention-mark", s, true
	case string(model.EventTaskMoved):
		to, _ := data["to"].(string)
		if to == "" || !roles.endsFor(ctx, ev.Board)[to] {
			return "", "", false
		}
		return "terminal", "", true
	case string(model.EventPRFact):
		to, _ := data["to"].(string)
		if to != "open" {
			return "", "", false
		}
		// The row's status AT THE TICK (not at the event): the tick
		// runs every Interval (5s), and a row that leaves the active
		// role inside that window is no longer awaiting the merge —
		// the push its waiting is for has already ended. The production
		// merge path takes longer than one tick, so the two readings
		// agree in every realistic case.
		t, err := store.GetTaskByBoardKey(ctx, p.db, ev.Board, *ev.TaskKey)
		if err != nil || t == nil {
			return "", "", false
		}
		if t.Status != roles.activeFor(ctx, ev.Board) {
			return "", "", false
		}
		return "awaiting-merge", "", true
	}
	return "", "", false
}

// deliver performs one webhook POST and writes the board-visible
// record of its outcome. It reports whether the cursor may advance
// past the trigger: true on a 2xx (the delivery happened — the audit
// record's failure is a board-side problem with its own surfaces,
// warned here) or on a record-less refusal; false on a delivery
// failure (the mark is written, the trigger retries next tick).
func (p *Pusher) deliver(ctx context.Context, board, key, cond string, seq int64, mark string) bool {
	env := map[string]any{
		"board":     board,
		"task":      key,
		"condition": cond,
		"seq":       seq,
		"at":        time.Now().UTC().Format(time.RFC3339),
	}
	if mark != "" {
		env["mark"] = mark
	}
	body, _ := json.Marshal(env)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, p.url, bytes.NewReader(body))
	if err != nil {
		p.log.Warn("owner push: build request", "task", key, "seq", seq, "err", err)
		return false
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := p.http.Do(req)
	if err != nil {
		p.failMark(ctx, board, key, cond, seq, ClassUnreachable, err)
		return false
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, resp.Body)
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		class := ClassUnreachable
		if resp.StatusCode < 500 {
			class = ClassRefused
		}
		p.failMark(ctx, board, key, cond, seq, class,
			fmt.Errorf("target answered %d", resp.StatusCode))
		return false
	}
	if err := p.core.RecordOwnerPush(ctx, board, key, model.OwnerPushRecord{Condition: cond, Seq: seq, Mark: mark}); err != nil {
		// The delivery happened; its audit write did not. Warn and
		// keep the cursor moving: a delivery is not undone by its
		// record, and the board's own surfaces carry the write failure.
		p.log.Warn("owner push: record delivery", "task", key, "seq", seq, "err", err)
	}
	return true
}

// failMark is the §4b law: a failing delivery leaves a board-visible
// mark — one owner-push-failed event per trigger per quiet window.
// The rate limit reads the durable log (OwnerPushFailedRecently), so
// the window survives restarts.
func (p *Pusher) failMark(ctx context.Context, board, key, cond string, seq int64, class string, cause error) {
	p.log.Warn("owner push: delivery failed", "task", key, "seq", seq, "class", class, "err", cause)
	recent, err := p.core.OwnerPushFailedRecently(ctx, board, key, seq, quietWindow)
	if err != nil {
		p.log.Warn("owner push: read failure window", "task", key, "seq", seq, "err", err)
		return
	}
	if recent {
		return
	}
	if err := p.core.RecordOwnerPushFailed(ctx, board, key, model.OwnerPushFailedRecord{Condition: cond, Seq: seq, Class: class}); err != nil {
		p.log.Warn("owner push: record failure mark", "task", key, "seq", seq, "err", err)
	}
}

// triggerSeq reads the "seq" (the trigger's seq) from one owner-push
// event's data (the cursor's derivation).
func triggerSeq(dataJSON string) (int64, bool) {
	var data map[string]any
	if dataJSON == "" {
		return 0, false
	}
	if err := json.Unmarshal([]byte(dataJSON), &data); err != nil {
		return 0, false
	}
	s, ok := data["seq"].(float64)
	if !ok {
		return 0, false
	}
	return int64(s), true
}
