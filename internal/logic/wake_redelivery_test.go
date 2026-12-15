// SPDX-License-Identifier: AGPL-3.0-only

// wake_redelivery_test.go — the case tests for the capped-wake
// redelivery (LIA-1005, docs/dispatcher-engagement.md §12): the
// mass-flood guard SHAPES a wake, it never drops one. The seam
// integration (a capped wake is queued; the window re-opening writes
// the redelivery `delivered` record; the payload attaches to the
// record's page with the trigger's comment-enriched reason), the rate
// (a redelivery spends the cap), the drop laws (a gone row, a gone
// trigger, a stale fallback wake), the reachability hold (no channel,
// no delivery — the head is kept), the queue bound, and the disabled
// form (no cap, no queue). The property walk
// (property_wakelimit_test.go) carries the drain beats and re-derives
// the cap law over the redeliveries.
package logic

import (
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/Greg-GB/liaisely/internal/model"
)

// snapshot reads the whole tail as a page (the drain beat rides every
// page composition — withWakes — so the snapshot IS the beat).
func (e *env) snapshot(t *testing.T) {
	t.Helper()
	if _, err := e.core.WaitEvents(e.ctx(), e.board, 0, 0); err != nil {
		t.Fatalf("snapshot read: %v", err)
	}
}

// redeliveryRecords returns the page's events that carry the
// redelivery flag (data.redelivery true).
func redeliveryRecords(evs []model.Event) []model.Event {
	var out []model.Event
	for _, ev := range evs {
		m, ok := ev.Data.(map[string]any)
		if !ok {
			continue
		}
		if r, _ := m["redelivery"].(bool); r {
			out = append(out, ev)
		}
	}
	return out
}

// TestCappedWakeRedelivery is the seam integration: a capped wake is
// queued, the window re-opening writes the redelivery `delivered`
// record (the trigger's seq as source), and the record's page carries
// a fresh pack with the re-read trigger — comment-enriched (the §6
// no-second-round-trip law). The durable chain is the whole story:
// mentioned → wake-limited → delivered(redelivery).
func TestCappedWakeRedelivery(t *testing.T) {
	e := newEnv(t, model.W1Default)
	e.core.SetWakeLimit(60*time.Second, 1)
	e.touchBoard(t, "w")     // the wake target: registered + alive
	e.holdChannel(t, "w")    // the target holds a long-poll channel
	e.touchBoard(t, "setup") // the mention's actor (a different agent)
	key := e.add(t, "redelivery row", nil).Key

	// The first wake of the window is delivered.
	last := e.lastSeq(t)
	if _, err := e.core.AddComment(e.ctx(), e.board, key, "first", "w", "setup"); err != nil {
		t.Fatalf("mention 1: %v", err)
	}
	evs := e.events(t, last)
	if len(evs) != 3 || evs[2].Kind != model.EventDelivered {
		t.Fatalf("wake 1: want comment + mention + delivered, got %d: %+v", len(evs), evs)
	}

	// The second wake is capped: wake-limited, and QUEUED (the redelivery
	// queue — the cap shapes, it never drops).
	last = e.lastSeq(t)
	if _, err := e.core.AddComment(e.ctx(), e.board, key, "second", "w", "setup"); err != nil {
		t.Fatalf("mention 2: %v", err)
	}
	evs = e.events(t, last)
	if len(evs) != 3 || evs[2].Kind != model.EventWakeLimited {
		t.Fatalf("wake 2: over the cap the record must be wake-limited, got %d: %+v", len(evs), evs)
	}
	mention2 := evs[1].Seq

	// The drain beat inside the window: the queue waits (the window is
	// full — a redelivery never spends the cap early).
	e.snapshot(t)
	page, err := e.core.WaitEvents(e.ctx(), e.board, 0, 0)
	if err != nil {
		t.Fatalf("snapshot: %v", err)
	}
	if got := redeliveryRecords(page.Items); len(got) != 0 {
		t.Fatalf("inside the window the queue must wait, got %d redeliveries: %+v", len(got), got)
	}

	// The window re-opens: the next beat writes the redelivery record.
	e.clock.advance(61 * time.Second)
	e.snapshot(t) // the beat that writes the record
	page, err = e.core.WaitEvents(e.ctx(), e.board, 0, 0)
	if err != nil {
		t.Fatalf("snapshot: %v", err)
	}
	recs := redeliveryRecords(page.Items)
	if len(recs) != 1 {
		t.Fatalf("after the window re-opened: want 1 redelivery, got %d: %+v", len(recs), recs)
	}
	rec := recs[0]
	m, _ := rec.Data.(map[string]any)
	if m["target"] != "w" {
		t.Fatalf("the redelivery targets %v, want w", m["target"])
	}
	if src, _ := m["source"].(float64); int64(src) != mention2 {
		t.Fatalf("the redelivery cites source %v, want the capped mention's %d", m["source"], mention2)
	}
	if rec.Kind != model.EventDelivered {
		t.Fatalf("a redelivery IS a delivered wake, got %s", rec.Kind)
	}
	if rec.Seq <= mention2 {
		t.Fatalf("the redelivery (%d) must sit after the trigger (%d) in the log", rec.Seq, mention2)
	}

	// The payload attaches to the record's page: a fresh pack (the row's
	// current state) with the re-read trigger as the reason — the comment
	// author + body merged in (the §6 law: the session must not fetch the
	// comment to read what it said).
	wakes := page.Wakes
	if wakes == nil {
		t.Fatal("the redelivery record's page must carry the wake payload")
	}
	pack, ok := wakes[strconv.FormatInt(rec.Seq, 10)]
	if !ok {
		t.Fatalf("no wake payload keyed on the redelivery record's seq (%d): %+v", rec.Seq, wakes)
	}
	if pack.Target != "w" {
		t.Fatalf("the pack targets %q, want w", pack.Target)
	}
	if pack.Reason == nil || pack.Reason.Kind != model.EventMentioned {
		t.Fatalf("the pack's reason must be the re-read trigger (mentioned), got %+v", pack.Reason)
	}
	rd, _ := pack.Reason.Data.(map[string]any)
	if rd["body"] != "second" || rd["author"] != "setup" {
		t.Fatalf("the reason must carry the trigger comment (body %q, author %q), got %+v", rd["body"], rd["author"], rd)
	}

	// The queue is empty after the redelivery.
	if !e.core.cappedWakes.empty() {
		t.Fatal("the redelivered wake must leave the queue")
	}
}

// TestRedeliveryRateDrip: a redelivery spends the cap — a queue deeper
// than one window drains at the guard's rate (the cap law re-derives
// over redeliveries: the window re-opening admits at most maxPerWin).
func TestRedeliveryRateDrip(t *testing.T) {
	e := newEnv(t, model.W1Default)
	e.core.SetWakeLimit(60*time.Second, 1)
	e.touchBoard(t, "w")
	e.holdChannel(t, "w")
	e.touchBoard(t, "setup")
	key := e.add(t, "drip row", nil).Key

	var capped []int64
	for n := 1; n <= 3; n++ {
		last := e.lastSeq(t)
		if _, err := e.core.AddComment(e.ctx(), e.board, key, "nudge", "w", "setup"); err != nil {
			t.Fatalf("mention %d: %v", n, err)
		}
		evs := e.events(t, last)
		if n == 1 {
			if evs[2].Kind != model.EventDelivered {
				t.Fatalf("wake 1: want delivered, got %s", evs[2].Kind)
			}
			continue
		}
		if evs[2].Kind != model.EventWakeLimited {
			t.Fatalf("wake %d: want wake-limited, got %s", n, evs[2].Kind)
		}
		capped = append(capped, evs[1].Seq)
	}

	// One window re-opening admits ONE redelivery (the cap is 1/window) —
	// FIFO: the oldest capped wake goes first. The drain beat is the read
	// itself; the count is the NEW records (a full-tail read would count
	// every window's redeliveries).
	e.clock.advance(61 * time.Second)
	cur := e.lastSeq(t) // the beat that spends the re-opened window
	evs := e.events(t, cur)
	recs := redeliveryRecords(evs)
	if len(recs) != 1 {
		t.Fatalf("the re-opened window admits one redelivery, got %d", len(recs))
	}
	if src, _ := recs[0].Data.(map[string]any)["source"].(float64); int64(src) != capped[0] {
		t.Fatalf("the FIFO order must redeliver the OLDEST capped wake (%d), got source %v", capped[0], src)
	}

	// The next window admits the second; then the queue is empty.
	e.clock.advance(61 * time.Second)
	cur = e.lastSeq(t)
	evs = e.events(t, cur)
	recs = redeliveryRecords(evs)
	if len(recs) != 1 {
		t.Fatalf("the second window admits the second redelivery, got %d", len(recs))
	}
	if src, _ := recs[0].Data.(map[string]any)["source"].(float64); int64(src) != capped[1] {
		t.Fatalf("the second redelivery must cite %d, got %v", capped[1], src)
	}
	if !e.core.cappedWakes.empty() {
		t.Fatal("the queue must be empty after the drip drains")
	}
}

// TestRedeliveryDropLaws: an undeliverable wake is DROPPED, not spent
// on — a gone row (the wake briefs a row that no longer stands), a gone
// trigger (retention), and a stale fallback wake (the LIA-862 skip at
// redelivery: a fallback-rung wake on a row that reached an end-role
// status wakes a bystander for finished work). A named-rung wake on the
// same end-role row IS redelivered (the skip is narrow, by design).
func TestRedeliveryDropLaws(t *testing.T) {
	e := newEnv(t, model.W1Default)
	e.core.SetWakeLimit(60*time.Second, 1)
	e.touchBoard(t, "w")
	e.holdChannel(t, "w")
	e.touchBoard(t, "setup")
	key := e.add(t, "drop row", nil).Key

	// A real trigger event to point the crafted entries at.
	last := e.lastSeq(t)
	if _, err := e.core.AddComment(e.ctx(), e.board, key, "ping", "w", "setup"); err != nil {
		t.Fatalf("mention: %v", err)
	}
	realSeq := e.events(t, last)[1].Seq

	// The row reaches an end-role status (cancelled).
	e.move(t, key, "cancelled", "finished", "setup")

	// Craft the drop cases (the same package drives the queue directly):
	// (a) a gone row, (b) a gone trigger, (c) a stale fallback wake.
	e.core.cappedWakes.push(cappedWake{board: e.board, agent: "w", taskKey: "no-such-row", target: "w", route: "", rung: RungMention, triggerSeq: realSeq})
	e.core.cappedWakes.push(cappedWake{board: e.board, agent: "w", taskKey: key, target: "w", route: "", rung: RungMention, triggerSeq: 999999})
	e.core.cappedWakes.push(cappedWake{board: e.board, agent: "w", taskKey: key, target: "w", route: "rr", rung: RungFallback, triggerSeq: realSeq})
	// (d) the named-rung wake on the same end-role row — NOT stale: redelivered.
	e.core.cappedWakes.push(cappedWake{board: e.board, agent: "w", taskKey: key, target: "w", route: "", rung: RungMention, triggerSeq: realSeq})

	e.clock.advance(61 * time.Second)
	e.snapshot(t)
	page, err := e.core.WaitEvents(e.ctx(), e.board, 0, 0)
	if err != nil {
		t.Fatalf("snapshot: %v", err)
	}
	recs := redeliveryRecords(page.Items)
	if len(recs) != 1 {
		t.Fatalf("only the named-rung wake (d) is redeliverable, got %d redeliveries: %+v", len(recs), recs)
	}
	if src, _ := recs[0].Data.(map[string]any)["source"].(float64); int64(src) != realSeq {
		t.Fatalf("the redelivery must cite the real trigger (%d), got %v", realSeq, src)
	}
	if !e.core.cappedWakes.empty() {
		t.Fatal("the drop cases must leave no trace in the queue")
	}
}

// TestRedeliveryNoChannelHoldsHead: a redelivery is a delivery — no
// held channel, no delivery. The head is KEPT (the watcher may
// reconnect; the per-key queue blocks only itself), and the redelivery
// lands once the channel is held again.
func TestRedeliveryNoChannelHoldsHead(t *testing.T) {
	e := newEnv(t, model.W1Default)
	e.core.SetWakeLimit(60*time.Second, 1)
	e.touchBoard(t, "w")
	e.holdChannel(t, "w")
	e.touchBoard(t, "setup")
	key := e.add(t, "hold row", nil).Key

	last := e.lastSeq(t)
	if _, err := e.core.AddComment(e.ctx(), e.board, key, "first", "w", "setup"); err != nil {
		t.Fatalf("mention 1: %v", err)
	}
	last = e.lastSeq(t)
	if _, err := e.core.AddComment(e.ctx(), e.board, key, "second", "w", "setup"); err != nil {
		t.Fatalf("mention 2: %v", err)
	}
	evs := e.events(t, last)
	if evs[2].Kind != model.EventWakeLimited {
		t.Fatalf("wake 2: want wake-limited, got %s", evs[2].Kind)
	}

	// The watcher goes down (the channel is released) BEFORE the window
	// re-opens: the beat must not spend the wake on a dead connection.
	e.core.UnregisterChannel(e.board, "w")
	e.clock.advance(61 * time.Second)
	e.snapshot(t)
	page, err := e.core.WaitEvents(e.ctx(), e.board, 0, 0)
	if err != nil {
		t.Fatalf("snapshot: %v", err)
	}
	if got := redeliveryRecords(page.Items); len(got) != 0 {
		t.Fatalf("no channel, no redelivery, got %d: %+v", len(got), got)
	}

	// The watcher reconnects: the next beat redelivers.
	e.core.RegisterChannel(e.board, "w")
	e.snapshot(t)
	page, err = e.core.WaitEvents(e.ctx(), e.board, 0, 0)
	if err != nil {
		t.Fatalf("snapshot: %v", err)
	}
	if got := redeliveryRecords(page.Items); len(got) != 1 {
		t.Fatalf("the reconnected target's redelivery must land, got %d: %+v", len(got), got)
	}
}

// TestCappedWakeQueueBounded: the per-key bound — a flood grows the
// queue no further; overflow drops the OLDEST (the freshest wakes are
// the ones whose state is still current, and every dropped wake keeps
// its wake-limited record as the pull-visible trace).
func TestCappedWakeQueueBounded(t *testing.T) {
	q := newCappedWakeQueue()
	const n = cappedWakeQueueDepth + 3
	for i := 0; i < n; i++ {
		q.push(cappedWake{board: "b", agent: "a", taskKey: "k", target: "a", triggerSeq: int64(i)})
	}
	// The head is the (depth+3)-th push minus the dropped oldest: the
	// freshest `depth` entries survive, oldest-first.
	w, ok := q.peek("b|a")
	if !ok {
		t.Fatal("the queue must hold entries")
	}
	if w.triggerSeq != int64(n-cappedWakeQueueDepth) {
		t.Fatalf("overflow must drop the OLDEST: head seq %d, want %d", w.triggerSeq, n-cappedWakeQueueDepth)
	}
	count := 0
	lastSeen := int64(-1)
	for {
		w, ok := q.peek("b|a")
		if !ok {
			break
		}
		count++
		lastSeen = w.triggerSeq
		q.popHead("b|a")
	}
	if count != cappedWakeQueueDepth {
		t.Fatalf("the queue must hold exactly %d entries, got %d", cappedWakeQueueDepth, count)
	}
	if lastSeen != int64(n-1) {
		t.Fatalf("the newest entry must survive: last seq %d, want %d", lastSeen, n-1)
	}
}

// TestRedeliveryDisabledLimiter: the engine default (the guard
// DISABLED) never caps, so the queue never fills and no redelivery ever
// exists — the redelivery is the cap's companion, not a new wake path.
func TestRedeliveryDisabledLimiter(t *testing.T) {
	e := newEnv(t, model.W1Default)
	e.core.SetWakeLimit(0, 0) // disabled: all wakes flow
	e.touchBoard(t, "w")
	e.holdChannel(t, "w")
	e.touchBoard(t, "setup")
	key := e.add(t, "open row", nil).Key

	for n := 1; n <= 5; n++ {
		last := e.lastSeq(t)
		if _, err := e.core.AddComment(e.ctx(), e.board, key, "nudge", "w", "setup"); err != nil {
			t.Fatalf("mention: %v", err)
		}
		evs := e.events(t, last)
		if rec := evs[2]; rec.Kind != model.EventDelivered {
			t.Fatalf("wake %d: a disabled limiter never suppresses, got %s", n, rec.Kind)
		}
	}
	e.snapshot(t)
	page, err := e.core.WaitEvents(e.ctx(), e.board, 0, 0)
	if err != nil {
		t.Fatalf("snapshot: %v", err)
	}
	if got := redeliveryRecords(page.Items); len(got) != 0 {
		t.Fatalf("a disabled cap never queues, got %d redeliveries: %+v", len(got), got)
	}
	if !e.core.cappedWakes.empty() {
		t.Fatal("a disabled cap never fills the queue")
	}
}

// TestRedeliveryBeatSerialized pins the drain beat's serialization (the
// LIA-1005 review's blocking finding): the beat's peek → prechecks →
// allow() → popHead → write spans several queue-mutex acquisitions, and
// every page composition rides a beat on its own goroutine (withWakes) —
// so two beats racing on the same key both peek the head, both spend the
// window, and one pops the successor while its local wake is still the
// head: the head double-delivered, the successor silently stranded (the
// exact LIA-999 strand class). The process-wide drainMu TryLock makes the
// beat single-flight. A single interleaving is scheduling-dependent, so the
// regression races the beat repeatedly and pins the invariant every time:
// one redelivery record per queued wake, in FIFO order, queue empty after.
func TestRedeliveryBeatSerialized(t *testing.T) {
	e := newEnv(t, model.W1Default)
	e.core.SetWakeLimit(60*time.Second, 2) // the serve default: 2/window
	e.touchBoard(t, "w")
	e.holdChannel(t, "w")
	e.touchBoard(t, "setup")

	for iter := 0; iter < 12; iter++ {
		e.clock.advance(61 * time.Second) // a fresh window opens for this race
		key := e.add(t, "race row "+strconv.Itoa(iter), nil).Key

		// Fill the window with two real wakes (delivered), then cap two more:
		// the queue holds two capped wakes and the re-opened window admits two
		// redeliveries — the serve default's cap is exactly what admits the
		// double-spend two racing beats would produce.
		var capped []int64
		for n := 1; n <= 4; n++ {
			last := e.lastSeq(t)
			if _, err := e.core.AddComment(e.ctx(), e.board, key, "nudge", "w", "setup"); err != nil {
				t.Fatalf("mention %d: %v", n, err)
			}
			if n <= 2 {
				continue // delivered — fills the window
			}
			evs := e.events(t, last)
			if evs[2].Kind != model.EventWakeLimited {
				t.Fatalf("wake %d: want wake-limited, got %s", n, evs[2].Kind)
			}
			capped = append(capped, evs[1].Seq)
		}

		// The window re-opens (admits two) and two drain beats race on it.
		// preRace is read while the window is still full, so the beat it rides
		// keeps the queue (a redelivery never spends the cap early).
		preRace := e.lastSeq(t)
		e.clock.advance(61 * time.Second)
		var wg sync.WaitGroup
		start := make(chan struct{})
		for g := 0; g < 2; g++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				<-start
				e.core.drainCappedWakes(e.ctx())
			}()
		}
		close(start)
		wg.Wait()

		// The invariant: one redelivery per queued wake, FIFO order, queue
		// empty. A double-delivery (one source twice) strands the successor
		// (the other source never) — the exact failure the serialization closes.
		recs := redeliveryRecords(e.events(t, preRace))
		if len(recs) != len(capped) {
			t.Fatalf("race %d: want %d redeliveries (one per queued wake), got %d", iter, len(capped), len(recs))
		}
		for i, rec := range recs {
			src, _ := rec.Data.(map[string]any)["source"].(float64)
			if int64(src) != capped[i] {
				t.Fatalf("race %d: redelivery %d cites source %d, want %d (FIFO, one record per queued wake — a double-delivery strands the successor)", iter, i, int64(src), capped[i])
			}
		}
		if !e.core.cappedWakes.empty() {
			t.Fatalf("race %d: the queue must be empty after the drain", iter)
		}
	}
}
