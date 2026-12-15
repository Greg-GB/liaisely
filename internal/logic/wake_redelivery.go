// SPDX-License-Identifier: AGPL-3.0-only

// wake_redelivery.go — the capped-wake redelivery queue (LIA-1005,
// docs/dispatcher-engagement.md §12): the mass-flood guard SHAPES a
// wake, it never drops one.
//
// The gap this closes: a capped wake (the delivery seam records
// `wake-limited`) was consumed by the target's watcher without
// delivery and never re-visited — the watcher cursor advanced past
// it, and a legitimate handoff (an `at`-mention cross-review request)
// stranded for as long as the owner's attention lasted (the
// 2026-12-15 LIA-999 instance: a proper handoff sat ~45 min because
// the target happened to be at the cap at that moment).
//
// The shape:
//
//   - ENQUEUE (the engage seam): deliveryOutcome's capped branch pushes
//     the wake onto a process-local per-(board, agent) FIFO — the
//     trigger's seq, the target, the route, the rung, the row's key.
//     The queue is BOUNDED (cappedWakeQueueDepth per key): overflow
//     drops the OLDEST — a flood must not grow memory without bound,
//     and the wake-limited record is the pull-visible trace of anything
//     dropped (the guard's honesty is unchanged).
//   - DRAIN (the read cadence): any event-page composition (withWakes —
//     both long-poll faces and the CLI snapshot share it) gives the
//     queue its drain beat. Per key, oldest-first: the head is kept
//     (not consumed) until every precheck passes and the limiter's
//     allow() spends the budget — a redelivery never spends the cap on
//     a wake it cannot deliver.
//   - The redelivery record: a `delivered` record with data.redelivery
//     true (the shape of the ack plus the flag: target, source — the
//     trigger's seq, route). The kind stays `delivered` — a redelivery
//     IS a delivered wake, written when the window re-opened and the
//     target holds a channel again. The record publishes like every
//     engagement record: the target's watcher fetches it on its next
//     poll and consumes it as an ordinary wake (the payload attaches at
//     the record's page — withWakes composes a fresh pack, the reason
//     the re-read trigger, comment-enriched per the §6 law). The
//     watchers need NO change: the consumption law is kind-agnostic.
//   - The durable log carries the whole chain: mentioned →
//     wake-limited → delivered(redelivery). A redelivery spends the
//     limiter's budget at write time, so the §12 cap law re-derives
//     over redeliveries (the property walk's drain beats prove it).
//
// Honest limits (the same class as the counter's):
//
//   - The queue is PROCESS-LOCAL: a restart clears it. The capped wake
//     is not lost from the board's view — the wake-limited record and
//     the trigger stay in the durable log (pull-visible) — but the
//     redelivery attempt itself dies with the process.
//   - The drain beat is the event stream's READ cadence: a fully idle
//     board (no page composition anywhere) drains on the next beat.
//     Watchers long-poll continuously, so in practice a redelivery
//     lands within one poll cycle of the window re-opening.
//   - The stale-wake skip (LIA-862) applies at redelivery: a
//     fallback-rung wake on a row that has reached an end-role status
//     is dropped, not redelivered. A gone row, or a trigger gone to
//     retention, drops the entry — the durable trace stays.

package logic

import (
	"context"
	"database/sql"
	"sort"
	"sync"

	"github.com/Greg-GB/liaisely/internal/model"
	"github.com/Greg-GB/liaisely/internal/store"
)

// cappedWakeQueueDepth is the per-(board, agent) queue bound: a flood
// grows the queue no further (overflow drops the OLDEST — the freshest
// wakes are the ones whose state is still current, and every dropped
// wake keeps its wake-limited record as the pull-visible trace).
const cappedWakeQueueDepth = 32

// cappedWake is one queued redelivery: the wake the mass-flood guard
// held, carrying everything the drain needs to re-deliver it without
// re-deciding (the payload must match the board's decision, not the
// reader's — the fallbackTarget law).
type cappedWake struct {
	board      string
	agent      string
	taskKey    string // the row's key (never "": a row-less wake has nothing to brief and is never queued)
	target     string
	route      string
	rung       Rung // the decision's rung (the stale-wake skip reads it at redelivery)
	triggerSeq int64
}

// cappedWakeQueue is the process-local FIFO (per board|agent key). The
// limiter is a rate limit and process-local by law; the queue is the
// same class — the durable trace of a capped wake is the wake-limited
// record, not the queue.
type cappedWakeQueue struct {
	mu      sync.Mutex
	entries map[string][]cappedWake
}

func newCappedWakeQueue() *cappedWakeQueue {
	return &cappedWakeQueue{entries: map[string][]cappedWake{}}
}

func cappedWakeKey(board, agent string) string { return board + "|" + agent }

// push appends one capped wake; overflow drops the OLDEST (the bound
// keeps a flood from growing the queue without limit).
func (q *cappedWakeQueue) push(w cappedWake) {
	key := cappedWakeKey(w.board, w.agent)
	q.mu.Lock()
	defer q.mu.Unlock()
	e := q.entries[key]
	if len(e) >= cappedWakeQueueDepth {
		e = e[1:]
	}
	q.entries[key] = append(e, w)
}

// keys returns the sorted keys that currently hold entries — the
// deterministic drain order (a map walk is random; the drain must be
// reproducible).
func (q *cappedWakeQueue) keys() []string {
	q.mu.Lock()
	defer q.mu.Unlock()
	out := make([]string, 0, len(q.entries))
	for k, e := range q.entries {
		if len(e) > 0 {
			out = append(out, k)
		}
	}
	sort.Strings(out)
	return out
}

// peek returns the head entry without removing it (the drain consumes
// only after every precheck passes and allow() spends the budget).
func (q *cappedWakeQueue) peek(key string) (cappedWake, bool) {
	q.mu.Lock()
	defer q.mu.Unlock()
	e := q.entries[key]
	if len(e) == 0 {
		return cappedWake{}, false
	}
	return e[0], true
}

// popHead removes and returns the head entry (a dropped entry — the
// trigger gone, the row gone, the wake stale — leaves no trace beyond
// the wake-limited record that already carries it).
func (q *cappedWakeQueue) popHead(key string) {
	q.mu.Lock()
	defer q.mu.Unlock()
	e := q.entries[key]
	if len(e) == 0 {
		return
	}
	q.entries[key] = e[1:]
}

// empty reports whether the queue holds nothing (the cheap gate the
// drain's caller checks before the beat — the common case is empty).
func (q *cappedWakeQueue) empty() bool {
	q.mu.Lock()
	defer q.mu.Unlock()
	for _, e := range q.entries {
		if len(e) > 0 {
			return false
		}
	}
	return true
}

// drainCappedWakes is the redelivery beat (LIA-1005): for every key
// whose window has room again and whose target holds a channel, drain
// the queue oldest-first — each redelivery spends the limiter's budget
// (allow) and writes its redelivery record (a `delivered` record
// carrying data.redelivery, the trigger's seq as source) + publishes
// it. A head the drain cannot spend (the window filled again, no held
// channel) is KEPT for the next beat; a head whose wake is undeliverable
// (the trigger gone, the row gone, the fallback wake stale) is dropped.
//
// The beat rides the event stream's read cadence (withWakes — both
// long-poll faces and the snapshot share it), so no goroutine and no
// timer: the queue is process-local, the drain is read-driven, and the
// budget is spent exactly where the §12 law counts it.
func (c *Core) drainCappedWakes(ctx context.Context) {
	q := c.cappedWakes
	if q == nil || q.empty() {
		return
	}
	// Serialize the beat (LIA-1005 review): the drain below peeks, spends
	// the window, pops, and writes across several separate queue-mutex
	// acquisitions — not one atomic step. Every page composition rides a
	// beat on its own goroutine (withWakes), so two beats racing on the same
	// key both peek the head, both pass the prechecks and the limiter, then
	// one pops the head while the other pops the successor with its local
	// wake still pointing at the head — double-delivering the head and
	// silently stranding the successor (the exact LIA-999 strand class).
	// The process-wide TryLock makes the beat single-flight: a beat that
	// finds one in flight skips — the in-flight beat drains the whole queue,
	// so the skipped beat adds nothing (the cadence is the read cadence).
	if !c.drainMu.TryLock() {
		return
	}
	defer c.drainMu.Unlock()
	now := c.clock.Now()
	for _, key := range q.keys() {
		for {
			w, ok := q.peek(key)
			if !ok {
				break
			}
			// The reachability gate (Ch 1+3, §4): a redelivery is a
			// delivery — no held channel, no delivery. The head is
			// KEPT (the watcher may reconnect; the per-key queue
			// blocks only itself, and the bound caps the wait).
			if !c.HasChannel(w.board, w.agent) {
				break
			}
			// The trigger: re-read by seq (the queue carries the seq,
			// not the event — the payload composes from the log, the
			// durable source). Gone (retention, a corrupt seq) → drop.
			te, err := store.GetEventBySeq(ctx, c.db, w.triggerSeq)
			if err != nil || te == nil {
				q.popHead(key)
				continue
			}
			// The row: gone → drop (the wake briefs a row that no
			// longer stands; the trigger + wake-limited record stay
			// pull-visible). A read failure degrades the same way
			// (the engage seam's telemetry discipline: a read failure
			// never blocks the log).
			st, rerr := c.GetTask(ctx, w.board, w.taskKey, "")
			if rerr != nil || st.Task == nil {
				q.popHead(key)
				continue
			}
			row := st.Task
			// The stale-wake skip (LIA-862) at redelivery: a FALLBACK
			// wake on a row that has reached an end-role status wakes
			// a bystander for work that is finished — drop, never
			// redeliver. An unreadable role map yields no skip (the
			// never-fire-on-failure law).
			if w.rung == RungFallback {
				if _, wf, werr := c.boardAndWorkflow(ctx, c.db, w.board); werr == nil && wf != nil {
					if wf.StatusRoles()[row.Status] == model.RoleEnd {
						q.popHead(key)
						continue
					}
				}
			}
			// The pack composes BEFORE the budget spends: a composition
			// failure must not cost the window's allowance (the
			// degrade-never-silence law — the entry is dropped, the
			// wake-limited record stays).
			pack := c.wakeContext(ctx, w.board, w.taskKey)
			if pack == nil {
				q.popHead(key)
				continue
			}
			// Spend the budget (the §12 counter): the window may have
			// filled again since the beat started (a concurrent drain
			// or a delivery in flight) — the head is KEPT for the next
			// beat.
			if !c.wakeLimiter.allow(w.board, w.agent, now) {
				break
			}
			q.popHead(key)
			seq := c.writeRedeliveryRecord(ctx, w.board, w.taskKey, w.target, w.route, w.triggerSeq)
			if seq == 0 {
				continue // the write failed: silent per the record law (the trace is the wake-limited record)
			}
			c.bus.Publish(seq)
		}
	}
}

// writeRedeliveryRecord writes the redelivery's record: the `delivered`
// ack's shape plus data.redelivery true — the kind stays `delivered`
// (a redelivery IS a delivered wake), the flag is what the composition
// layer (withWakes) keys on to attach a fresh pack to a record whose
// trigger is no longer in the batch. Returns the record's seq (0 = the
// write failed — silent per the engagement-record law).
func (c *Core) writeRedeliveryRecord(ctx context.Context, board, taskKey, target, route string, triggerSeq int64) int64 {
	var taskID int64
	if taskKey != "" {
		if t, err := store.GetTaskByBoardKey(ctx, c.db, board, taskKey); err == nil && t != nil {
			taskID = t.ID
		}
	}
	var newSeq int64
	err := store.WriteTx(ctx, c.db, func(tx *sql.Tx) error {
		b, _, err := c.boardAndWorkflow(ctx, tx, board)
		if err != nil {
			return err
		}
		var ref *int64
		if taskID != 0 {
			ref = &taskID
		}
		s, err := store.AppendEvent(ctx, tx, b.Key, ref, string(model.EventDelivered), "board",
			dataJSON(map[string]any{
				"target":     target,
				"source":     triggerSeq,
				"route":      route,
				"redelivery": true,
			}), c.clock.Now())
		if err != nil {
			return err
		}
		newSeq = s
		return nil
	})
	if err != nil {
		return 0
	}
	return newSeq
}
