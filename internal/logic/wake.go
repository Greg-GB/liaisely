// SPDX-License-Identifier: AGPL-3.0-only

// wake.go — the wake payload (docs/dispatcher-engagement.md §6, LIA-756):
// the batch that arrives on a held long-poll carries, for every event
// the engagement decision claims (§3), the briefing pack composed for
// the named target.
//
// The attachment lives in the engine (this file, beside the decision
// law in engage.go), not in either face: the MCP event_wait and the
// REST GET /events long-poll both return the same composition without
// either face knowing the pack exists (the §6 parity pin).
//
// Degrade, never silence: any failure — a gone row, a read error, a
// fallback whose record the batch does not carry, a composition that
// cannot be assembled — leaves the event RAW (in Items, with no entry
// in Wakes). The event is always delivered; only the payload is
// conditional.
//
// The pack is the pack's existing composition (the no-new-content-
// source law): the row, the dependencies, the recent events, the
// board's law, the related work — composed by briefing.Compose from
// the same reads the service's task-brief face makes. The payload adds
// two fields of its own: Target (the address the watcher routes by —
// the fallback pick is process-local board state, not re-derivable by
// a client, so the pack carries its own address) and Reason (the
// triggering event's story).

package logic

import (
	"context"
	"strconv"
	"time"

	"github.com/Greg-GB/liaisely/internal/briefing"
	"github.com/Greg-GB/liaisely/internal/model"
	"github.com/Greg-GB/liaisely/internal/store"
)

// wakeNoteWindow is the pack's Related work candidate window: the
// service's briefingNoteWindow (the 30-day law, docs/engine-features.md),
// mirrored here on the engine's clock so the wake payload and the
// task-brief face compose from the same candidate set.
const wakeNoteWindow = 30 * 24 * time.Hour

// withWakes attaches the wake payload to a long-poll page and returns
// it (the same pointer: the attachment is in place). It is a no-op on
// a nil or empty page. The per-(board, row) reads are memoized across
// the batch — the pack is a function of the row, not of the event, so
// a burst on one row composes once and clones per event (the clone
// carries its own Reason and Target).
func (c *Core) withWakes(ctx context.Context, page *model.EventsPage) *model.EventsPage {
	if page == nil {
		return page
	}
	// The redelivery beat (LIA-1005, wake_redelivery.go): every page
	// composition — both long-poll faces and the snapshot, empty or
	// not — gives the capped-wake queue its drain beat. The beat runs
	// BEFORE the composition: a redelivery record written by it is not
	// in this page's Items (the load preceded it); the record publishes
	// and the target's watcher fetches it on its next poll, where the
	// composition below attaches the payload.
	c.drainCappedWakes(ctx)
	if len(page.Items) == 0 {
		return page
	}
	type gk struct{ board, task string }
	rows := map[gk]*model.Task{} // the group's row (absent = gone / unreadable)
	rowTried := map[gk]bool{}
	roles := map[string]map[string]model.Role{} // per board (absent = unreadable)
	rolesTried := map[string]bool{}
	packs := map[gk]*model.TaskBriefing{}
	packTried := map[gk]bool{}

	getRow := func(board, key string) *model.Task {
		k := gk{board, key}
		if !rowTried[k] {
			rowTried[k] = true
			if st, err := c.GetTask(ctx, board, key, ""); err == nil {
				rows[k] = st.Task
			}
		}
		return rows[k]
	}
	getRoles := func(board string) map[string]model.Role {
		if !rolesTried[board] {
			rolesTried[board] = true
			if _, wf, err := c.boardAndWorkflow(ctx, c.db, board); err == nil {
				roles[board] = wf.StatusRoles()
			}
		}
		return roles[board]
	}
	getPack := func(board, key string) *model.TaskBriefing {
		k := gk{board, key}
		if !packTried[k] {
			packTried[k] = true
			packs[k] = c.wakeContext(ctx, board, key)
		}
		return packs[k]
	}
	// The mention enrichment's comment fetch, memoized per (batch, id):
	// a burst of mentions of one comment reads once. A comment the read
	// cannot resolve (gone row, race) stays nil — the degrade, never
	// silence (wakeReason).
	comments := map[int64]*store.CommentRow{}
	commentTried := map[int64]bool{}
	getComment := func(id int64) *store.CommentRow {
		if !commentTried[id] {
			commentTried[id] = true
			if r, err := store.GetComment(ctx, c.db, id); err == nil {
				comments[id] = r
			}
		}
		return comments[id]
	}
	// The redelivery trigger re-read's memo (LIA-1005): a page carrying
	// several redelivery records of one trigger reads the log once.
	triggers := map[int64]*model.Event{}

	for i := range page.Items {
		ev := &page.Items[i]
		// The law's claim is a closed vocabulary (the engage seam's
		// switch, byte-for-byte): anything else is not an engagement.
		switch ev.Kind {
		case model.EventClaimed, model.EventClaimExpired, model.EventTaskMoved,
			model.EventMentioned, model.EventPRFact:
		case model.EventDelivered:
			// The redelivery record (LIA-1005, wake_redelivery.go): a
			// `delivered` record carrying data.redelivery true is the
			// board re-delivering a capped wake whose trigger is no
			// longer in this batch — attach a fresh pack (the row's
			// current state) with the re-read trigger as the reason
			// (comment-enriched per the §6 law). A plain delivered
			// record (the ack beside its trigger) carries no payload:
			// the trigger's own event does.
			c.attachRedeliveryWake(ctx, page, ev, getRow, getPack, getComment, triggers)
			continue
		default:
			continue
		}
		// A board-level event (no row) has nothing to brief: degrade.
		if ev.Task == nil {
			continue
		}
		row := getRow(ev.Board, *ev.Task)
		if row == nil {
			// A gone row: the event is raw (degrade, never silence).
			continue
		}
		d := Decide(*ev, row, getRoles(ev.Board), nil)
		if d.Rung == RungNone {
			// Unclaimed, or the self-wake suppression: the law's own
			// answer is "no engagement", so no payload.
			continue
		}
		// The stale-wake skip (LIA-862): a FALLBACK wake on a row that
		// is ALREADY in an END-role status at composition time wakes a
		// bystander for work that is finished — withhold the briefing so
		// no session spawns. The trigger event stays raw in Items
		// (degrade, never silence); only the payload is suppressed.
		// Narrow by design — the named rule wakes (including rule 4's
		// terminal-move wake to the assignee) and the moot-review
		// record-exit wake (a review row, not terminal) are untouched;
		// only the no-named-target fallback on a terminal row is
		// skipped. An unreadable role map yields "" (not RoleEnd), so
		// the skip never fires on a read failure.
		if d.Rung == RungFallback && getRoles(ev.Board)[row.Status] == model.RoleEnd {
			continue
		}
		var target string
		if d.Rung == RungFallback {
			target = c.fallbackTarget(page, ev)
		} else {
			target = d.Target
		}
		if target == "" {
			// No live agent (the fallback picked nothing), or the
			// record is not in the batch: degrade.
			continue
		}
		// The mass-flood guard (docs/dispatcher-engagement.md §12) at the
		// composition layer: a wake the delivery seam capped (a
		// wake-limited record in this batch for this trigger's seq and
		// target) carries NO briefing. The watcher (opencode-plugin/
		// watcher.ts) spawns a session per wakes[seq] entry, so the cap
		// only suppresses the session if the briefing is withheld here —
		// the record kind alone (delivered vs wake-limited) is not what
		// the watcher reads. The work is never lost (the claim/pull path
		// is independent of the wake); the wake-limited record is the
		// board's durable trace of the suppression.
		if c.wakeLimitedInBatch(page, ev, target) {
			continue
		}
		pack := getPack(ev.Board, *ev.Task)
		if pack == nil {
			// The composition failed: the event is raw.
			continue
		}
		b := *pack
		b.Target = target
		b.Reason = wakeReason(ev, getComment)
		if page.Wakes == nil {
			page.Wakes = map[string]*model.TaskBriefing{}
		}
		page.Wakes[strconv.FormatInt(ev.Seq, 10)] = briefing.ShedToBudget(&b)
	}
	return page
}

// wakeReason is the payload's reason: a copy of the triggering event
// (the event in Items stays raw — the payload is a delivery artifact,
// never a log mutation). A mention-wake's copy is enriched with the
// triggering comment's author + body (the §6 no-second-round-trip
// law): the mention is the one wake kind whose trigger content is a
// bare pointer, and the session must not fetch the comment to read
// what it said. Degrade, never silence: a comment the read cannot
// resolve (gone row, race), a data shape that is not the map the law
// names, or an id the data does not carry leaves the reason raw —
// delivery is never suppressed.
func wakeReason(ev *model.Event, getComment func(int64) *store.CommentRow) *model.Event {
	out := *ev
	if ev.Kind != model.EventMentioned {
		return &out
	}
	m, ok := ev.Data.(map[string]any)
	if !ok {
		return &out
	}
	id, ok := commentID(m["comment_id"])
	if !ok {
		return &out
	}
	cm := getComment(id)
	if cm == nil {
		return &out
	}
	merged := make(map[string]any, len(m)+2)
	for k, v := range m {
		merged[k] = v
	}
	merged["author"] = cm.Author
	merged["body"] = cm.Body
	out.Data = merged
	return &out
}

// commentID reads the comment id out of the event's data across the
// shapes a payload takes: float64 on the JSON-decoded wire, int64/int
// in memory.
func commentID(v any) (int64, bool) {
	switch n := v.(type) {
	case float64:
		return int64(n), true
	case int64:
		return n, true
	case int:
		return int64(n), true
	}
	return 0, false
}

// wakeContext composes the briefing pack for one row — the pack's
// existing composition (the no-new-content-source law): the row's full
// state (the task, its last-20 events), the board's task set (the
// dependency summaries' resolution), the board's law, and the board's
// recent notes (the 30-day window). A read failure yields a nil pack
// (the degrade, never silence).
func (c *Core) wakeContext(ctx context.Context, board, key string) *model.TaskBriefing {
	st, err := c.GetTask(ctx, board, key, "")
	if err != nil {
		return nil
	}
	_, wf, err := c.boardAndWorkflow(ctx, c.db, board)
	if err != nil {
		return nil
	}
	var law model.LawSummary
	if wf != nil {
		law = model.LawSummary{Claim: wf.Claim, Review: wf.Review}
	}
	tasks, err := c.allTasks(ctx, board)
	if err != nil {
		return nil
	}
	notes, err := c.recentNotes(ctx, board)
	if err != nil {
		return nil
	}
	return briefing.Compose(st.Task, tasks, st.Activity, &law, notes)
}

// allTasks pages the board's whole task set — the pack's dependency
// resolution (the same read the service's task-brief face makes: one
// paginated scan, the dispatcher's precedent).
func (c *Core) allTasks(ctx context.Context, board string) ([]model.Task, error) {
	var out []model.Task
	cursor := 0
	for {
		page, err := c.ListTasks(ctx, board, model.TaskFilter{}, 200, cursor)
		if err != nil {
			return nil, err
		}
		out = append(out, page.Items...)
		if page.NextCursor == nil {
			return out, nil
		}
		cursor, _ = strconv.Atoi(*page.NextCursor)
	}
}

// recentNotes pages the board's notes and keeps the 30-day window
// (the service's briefingNoteWindow law, mirrored on the engine's
// clock — the composer stays pure, the window is the reader's).
func (c *Core) recentNotes(ctx context.Context, board string) ([]model.Note, error) {
	var all []model.Note
	cursor := 0
	for {
		page, err := c.ListNotes(ctx, board, 200, cursor)
		if err != nil {
			return nil, err
		}
		all = append(all, page.Items...)
		if page.NextCursor == nil {
			break
		}
		cursor, _ = strconv.Atoi(*page.NextCursor)
	}
	since := c.clock.Now().Add(-wakeNoteWindow)
	out := []model.Note{}
	for _, n := range all {
		if !n.CreatedAt.Before(since) {
			out = append(out, n)
		}
	}
	return out, nil
}

// fallbackTarget is the fallback rung's target — the board's own
// decision at commit time, read from the fallback-fired record that
// rides in the same batch (its data carries the trigger's seq as
// "source" and the picked agent as "target"). The attachment never
// re-picks: the pick is a process-local fairness heuristic (the rr
// counter), and a second pick could name a different agent than the
// one the board decided to wake — the payload must match the board's
// decision, not the reader's. A record the batch does not carry (a
// cap-truncated batch, a silent write failure) degrades: no payload.
func (c *Core) fallbackTarget(page *model.EventsPage, ev *model.Event) string {
	for i := range page.Items {
		f := &page.Items[i]
		if f.Kind != model.EventFallbackFired || f.Board != ev.Board {
			continue
		}
		// The record keeps the task ref while the row stands (the
		// trigger's seq is the link); require both.
		if ev.Task == nil || f.Task == nil || *f.Task != *ev.Task {
			continue
		}
		m, _ := f.Data.(map[string]any)
		src, _ := m["source"].(float64) // the JSON decode of a number
		if src != float64(ev.Seq) {
			continue
		}
		t, _ := m["target"].(string)
		if t != "" {
			return t
		}
	}
	return ""
}

// wakeLimitedInBatch reports whether the batch carries a wake-limited
// record for this trigger event's seq and target — the delivery seam's
// cap decision (docs/dispatcher-engagement.md §12). A capped wake must not
// compose a briefing: the watcher spawns a session per wakes[seq] entry
// (opencode-plugin/watcher.ts), so the cap only suppresses the session
// if the briefing is withheld at composition. The record's source is the
// trigger's seq and its target is the agent — the same target the
// decision names (a named field, or the fallback's pick read from the
// batch's fallback-fired record), so the match is exact.
//
// A wake-limited record the batch does not carry (a cap-truncated batch
// that dropped it, a silent write failure) degrades to the un-capped
// behavior: the briefing composes as if delivered. The cap is a
// suppression, and a missing record is never a silent drop — the trigger
// event stays in Items either way.
func (c *Core) wakeLimitedInBatch(page *model.EventsPage, ev *model.Event, target string) bool {
	for i := range page.Items {
		f := &page.Items[i]
		if f.Kind != model.EventWakeLimited || f.Board != ev.Board {
			continue
		}
		if ev.Task == nil || f.Task == nil || *f.Task != *ev.Task {
			continue
		}
		m, _ := f.Data.(map[string]any)
		src, _ := m["source"].(float64) // the JSON decode of a number
		if src != float64(ev.Seq) {
			continue
		}
		t, _ := m["target"].(string)
		if t == target {
			return true
		}
	}
	return false
}

// attachRedeliveryWake attaches the wake payload to a redelivery record
// (LIA-1005, wake_redelivery.go): a `delivered` record carrying
// data.redelivery true is the board re-delivering a capped wake whose
// trigger is no longer in the batch — the record IS the engagement
// carrier, so the pack attaches to the RECORD's seq (the watcher keys
// episodes and receipts on it). The payload composes fresh (the row's
// current state — a redelivery that lands after the row moved on
// briefs the row as it stands, the same honesty as a normal wake whose
// row moved between composition and consumption); the reason is the
// re-read trigger event, comment-enriched per the §6 no-second-round-
// trip law (the session must not fetch the comment to read what it
// said). Degrade, never silence: a plain delivered record (no flag), a
// record without a target/row/source, a gone trigger, a gone row, or a
// failed composition leave the event RAW — the record stays in Items
// either way; only the payload is conditional.
func (c *Core) attachRedeliveryWake(
	ctx context.Context,
	page *model.EventsPage,
	ev *model.Event,
	getRow func(board, key string) *model.Task,
	getPack func(board, key string) *model.TaskBriefing,
	getComment func(int64) *store.CommentRow,
	triggers map[int64]*model.Event,
) {
	m, ok := ev.Data.(map[string]any)
	if !ok {
		return
	}
	redel, _ := m["redelivery"].(bool)
	if !redel {
		return // a plain ack: the trigger's own event carries the payload
	}
	target, _ := m["target"].(string)
	if target == "" || ev.Task == nil {
		return
	}
	src, _ := m["source"].(float64) // the JSON decode of a number
	if src <= 0 {
		return
	}
	trigSeq := int64(src)
	trig, ok := triggers[trigSeq]
	if !ok {
		te, err := store.GetEventBySeq(ctx, c.db, trigSeq)
		if err != nil || te == nil {
			return // the trigger gone (retention): the record stays raw
		}
		t := toModelEvent(te)
		trig = &t
		triggers[trigSeq] = trig
	}
	if getRow(ev.Board, *ev.Task) == nil {
		return // the row gone: the record stays raw
	}
	pack := getPack(ev.Board, *ev.Task)
	if pack == nil {
		return // the composition failed: the record is raw
	}
	b := *pack
	b.Target = target
	b.Reason = wakeReason(trig, getComment)
	if page.Wakes == nil {
		page.Wakes = map[string]*model.TaskBriefing{}
	}
	page.Wakes[strconv.FormatInt(ev.Seq, 10)] = briefing.ShedToBudget(&b)
}
