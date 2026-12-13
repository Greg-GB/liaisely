// SPDX-License-Identifier: AGPL-3.0-only

// stats.go — the read/observe surface: who (roster + liveness), board
// stats, the full export snapshot, health, and the long-poll event wait
// (the agent-native watch: "events after seq N, or wait up to X seconds").
package logic

import (
	"context"
	"encoding/json"
	"sort"
	"time"

	"github.com/Greg-GB/liaisely/internal/model"
	"github.com/Greg-GB/liaisely/internal/store"
)

// ReviewFunnelWindow is the funnel's trailing window (R5 of the
// review-rules rollout): 24 hours — the "what happened since
// yesterday" horizon. A fixed engine constant, not per-board config
// (the funnel is a reading, not a knob).
const ReviewFunnelWindow = 24 * time.Hour

// ReviewFunnelEventTail is the funnel's event tail cap (R5): the last
// N events of each scanned kind (the auto-merge act, the task moves).
// A 24-hour horizon on a busy board stays well inside the cap; the
// tail walk reuses the existing filtered-list law — no new query shape.
const ReviewFunnelEventTail = 500

// eventsPageFromRows wraps already-loaded event rows with the current
// global last seq — the page shape every wait load returns. Shared by the
// unfiltered (eventsLoad) and filtered (eventsLoadFiltered) loads so the
// last-seq read and the row mapping live in one place.
func (c *Core) eventsPageFromRows(ctx context.Context, rows []*store.Event) (*model.EventsPage, error) {
	last, err := store.LastSeq(ctx, c.db)
	if err != nil {
		return nil, model.Internalf("last seq: %v", err)
	}
	items := make([]model.Event, 0, len(rows))
	for _, r := range rows {
		items = append(items, toModelEvent(r))
	}
	return &model.EventsPage{Items: items, LastSeq: last}, nil
}

// eventsLoad builds the snapshot reader for one long-poll scope: events
// with seq > since (all boards when board == ""), capped at MaxEventBatch,
// plus the current global last seq.
//
// A cursorless read (since <= 0) is the TAIL of the scope — the last
// MaxEventBatch events — not the head (LIA-652): a new client asking
// "what is happening" wants the recent state, not the log's first day
// (on a mature board that is a large, stale payload). The tail reuses
// ListEventsFiltered's tail query, so no new query path; an explicit
// cursor keeps the head replay byte-identical (the cursor contract is
// untouched).
func (c *Core) eventsLoad(board string, since int64) func(context.Context) (*model.EventsPage, error) {
	return func(ctx context.Context) (*model.EventsPage, error) {
		var (
			rows []*store.Event
			err  error
		)
		if since <= 0 {
			rows, err = store.ListEventsFiltered(ctx, c.db, model.EventFilter{Board: board, Tail: MaxEventBatch})
		} else {
			rows, err = store.ListEvents(ctx, c.db, board, since, MaxEventBatch)
		}
		if err != nil {
			return nil, model.Internalf("list events: %v", err)
		}
		return c.eventsPageFromRows(ctx, rows)
	}
}

// eventsLoadFiltered builds the filter-aware snapshot reader behind
// WaitEventsFiltered: the engine's filter law applied in the store
// (kind/actor/task equality, task-key resolution, board scoping), capped at
// MaxEventBatch, plus the current global last seq — the unfiltered
// eventsLoad with the filter turned on.
func (c *Core) eventsLoadFiltered(f model.EventFilter) func(context.Context) (*model.EventsPage, error) {
	f.Limit = MaxEventBatch
	// The cursorless read is the tail of the FILTERED stream (the same law
	// as the unfiltered load, LIA-652): the last MaxEventBatch matching
	// events, not the first.
	if f.Since <= 0 {
		f.Tail = MaxEventBatch
	}
	return func(ctx context.Context) (*model.EventsPage, error) {
		rows, err := store.ListEventsFiltered(ctx, c.db, f)
		if err != nil {
			return nil, model.Internalf("list events: %v", err)
		}
		return c.eventsPageFromRows(ctx, rows)
	}
}

// waitEventsLoop is the long-poll contract shared by the per-board wait
// (WaitEvents) and the global wait (WaitEventsAll): take a snapshot; if it
// is empty and a wait was requested, block on the bus until the seq
// advances past `since` or the deadline; return whatever appeared (possibly
// nothing) plus the current last seq. The DB is the durable source; the bus
// only wakes readers, so a restart never loses an event (clients replay
// from their cursor).
func (c *Core) waitEventsLoop(ctx context.Context, since int64, timeout time.Duration, load func(context.Context) (*model.EventsPage, error)) (*model.EventsPage, error) {
	// A non-positive timeout is a pure snapshot: return the current state,
	// never block (the CLI `log` command). The wake payload rides every
	// page the wait returns (docs/dispatcher-engagement.md §6): both long-
	// poll faces read through here, so both return the same composition.
	if page, err := load(ctx); err != nil {
		return nil, err
	} else if len(page.Items) > 0 || timeout <= 0 {
		return c.withWakes(ctx, page), nil
	}
	// The wait deadline comes from the timeout itself, not the caller's
	// context: a quiet board must never hold a long-poll past its bound,
	// even when the caller passes a deadline-less context. The wait runs on
	// a derived context so the snapshot reads still see the caller's ctx.
	var waitCtx context.Context
	if timeout > 0 {
		var cancel context.CancelFunc
		waitCtx, cancel = context.WithTimeout(ctx, timeout)
		defer cancel()
	} else {
		waitCtx = ctx
	}
	// No new events yet: wait on the bus until something commits past
	// `since`, or the deadline fires.
	for {
		// The bound is wall-clock: a stream of non-matching commits keeps
		// bus.Wait returning true immediately, so consult the deadline on
		// every pass, not only when we actually block on the cond.
		if waitCtx.Err() != nil {
			page, err := load(context.Background())
			if err != nil {
				return nil, err
			}
			return c.withWakes(context.Background(), page), nil
		}
		ok := c.bus.Wait(waitCtx, since)
		if !ok {
			// Deadline or cancellation fired. waitCtx is dead by now, so
			// the final snapshot reads on a fresh context — returning the
			// current state IS the contract, not an error.
			page, err := load(context.Background())
			if err != nil {
				return nil, err
			}
			return c.withWakes(context.Background(), page), nil
		}
		page, err := load(ctx)
		if err != nil {
			return nil, err
		}
		if len(page.Items) > 0 {
			return c.withWakes(ctx, page), nil
		}
		// Woken by a commit we do not want (another board, or a kind/actor
		// outside the filter): the bus seq already sits past `since`, so
		// advancing `since` to the observed last seq makes the next bus.Wait
		// block until something newer commits (or the deadline) instead of
		// returning true immediately and spinning. load still reads from
		// the caller's original cursor, so nothing is missed.
		since = page.LastSeq
	}
}

// WaitEvents long-polls one board's activity log: it returns every event
// with seq > since (capped at MaxEventBatch) as soon as one exists,
// otherwise it waits until a new event commits or timeout elapses, and
// returns whatever appeared (possibly nothing) plus the current last seq.
// A cursorless read (since = 0) is the tail of the board's log — the last
// MaxEventBatch events (LIA-652) — not the head.
func (c *Core) WaitEvents(ctx context.Context, board string, since int64, timeout time.Duration) (*model.EventsPage, error) {
	return c.waitEventsLoop(ctx, since, timeout, c.eventsLoad(board, since))
}

// WaitEventsAll long-polls the GLOBAL activity log (all boards). The REST
// /events face is the consumer: it has no board parameter by default
// (§18.3), so it watches the global seq. Same semantics as WaitEvents,
// minus the board filter (a cursorless read is the tail of the global log,
// LIA-652).
func (c *Core) WaitEventsAll(ctx context.Context, since int64, timeout time.Duration) (*model.EventsPage, error) {
	return c.waitEventsLoop(ctx, since, timeout, c.eventsLoad("", since))
}

// WaitEventsFiltered long-polls the activity log with the kind/actor/task
// filters (M12, LIA-245): it returns the first batch of events matching
// the filter with seq > `since` as soon as one exists, otherwise it waits
// until a new event commits or timeout elapses, and returns whatever
// matched (possibly nothing) plus the current last seq. Non-matching
// events are skipped without resetting the cursor: the bus wakes on ANY
// seq advance, the re-snapshot filters, and an empty match waits again —
// the caller re-polls with the same since. The filter law is the store's
// (equality; `task` is a task key, board-scoped when board is set; an
// unknown value matches nothing, not an error). The wait path has no tail
// or limit (both force the snapshot face); Tail is forced to 0 and the
// window is capped at MaxEventBatch. A zero filter is the unfiltered wait
// for the given scope — the U-law: WaitEvents / WaitEventsAll stand
// untouched. A cursorless read (since = 0) is the tail of the filtered
// stream (LIA-652), re-applied by the load itself.
func (c *Core) WaitEventsFiltered(ctx context.Context, board string, since int64, timeout time.Duration, f model.EventFilter) (*model.EventsPage, error) {
	f.Board = board
	f.Since = since
	f.Tail = 0
	return c.waitEventsLoop(ctx, since, timeout, c.eventsLoadFiltered(f))
}

// EventsSnapshot is the filtered, non-waiting read of the durable activity
// log: the tail window (the last N events of the filtered stream) or the
// since window (events with seq > Since), optionally filtered by kind and
// actor (equality; an unknown value yields an empty page, not an error —
// a filter, not a validation). The CLI `log` verb and the REST
// /api/v1/events face route here, so every face runs the same query.
// Tail and Since are mutually exclusive (canonical BAD_REQUEST), and every
// value must be non-negative. The page carries the global last seq, like
// the long-poll snapshot.
func (c *Core) EventsSnapshot(ctx context.Context, f model.EventFilter) (*model.EventsPage, error) {
	if f.Tail > 0 && f.Since > 0 {
		return nil, model.BadRequest("event filter: tail and since are mutually exclusive")
	}
	if f.Tail < 0 || f.Since < 0 || f.Limit < 0 {
		return nil, model.BadRequest("event filter values must be non-negative")
	}
	limit := f.Limit
	if limit == 0 {
		limit = MaxEventBatch
	}
	if f.Tail > 0 {
		// Tail mode: the window is the last f.Tail events of the filtered
		// stream; the limit caps the output, so the effective window is
		// the last min(Tail, Limit) events.
		if limit < f.Tail {
			f.Tail = limit
		}
		f.Limit = f.Tail
	} else {
		f.Limit = limit
	}
	rows, err := store.ListEventsFiltered(ctx, c.db, f)
	if err != nil {
		return nil, model.Internalf("list events: %v", err)
	}
	last, err := store.LastSeq(ctx, c.db)
	if err != nil {
		return nil, model.Internalf("last seq: %v", err)
	}
	items := make([]model.Event, 0, len(rows))
	for _, r := range rows {
		items = append(items, toModelEvent(r))
	}
	return &model.EventsPage{Items: items, LastSeq: last}, nil
}

// Roster states (Who). Precedence: stale > held > blocked > liveness — a
// row past the stale window is the aging reading (no touch for days, not
// minutes) and wins over every finer reading; a live claim is work even
// when the agent is silent, and a blocked assignment is a deliberate
// human wait, not a crash.
const (
	AgentStateActive = "active" // holding an active claimed task
	AgentStateParked = "parked" // no live claim; assigned to a blocked row (human wait)
	AgentStateIdle   = "idle"   // alive; nothing held or parked
	AgentStateDead   = "dead"   // stale past the liveness window; nothing held or parked
	// AgentStateStale is the aging reading (roster hygiene): no touch in
	// the stale window (the board's own when set, else the 30-day
	// default) — the row is not just silent, it is old. Distinct from
	// dead (a recent miss of the 5-minute window); stale subsumes it, so
	// the stale check runs first in the derivation.
	AgentStateStale = "stale"
)

// livenessReading applies the LIA-464 process liveness reading to one
// roster entry: the registration rides the readout (host/pid), a dead
// PID overrides every state (the process is gone — a held claim is a
// zombie the reaper frees within a tick), and a live PID keeps a stale
// touch from reading dead (the process is alive). Unknown (unregistered,
// a different host, no probe wired) leaves the touch-based reading
// byte-for-byte — fail-closed. The caller's switch takes the returned
// state first.
func (c *Core) livenessReading(a *model.Agent, host string, pid int) LivenessState {
	a.Host, a.PID = host, pid
	st := c.livenessOf(host, pid)
	switch st {
	case LivenessDead:
		a.Alive = false
	case LivenessAlive:
		a.Alive = true
	}
	return st
}

// Who returns the agent roster with liveness derived from last_seen against
// LivenessWindow (server clock only) OR a held, unexpired claim (M13,
// LIA-344: an agent mid-work on a long silent step holds a valid claim, and
// the board already knows it), each agent's currently held task (an
// active-role task whose claim TTL has not passed) and blocked task (an
// assigned blocked row — the ops-convention human-wait row, which keeps its
// assignee without a claim TTL), searched across all boards, and a derived
// State (active / parked / idle / dead — see the constants).
//
// Parked vs dead: an agent blocked on a human action stops heartbeating
// (a blocked row's claim is not refreshable), so its last_seen goes stale
// while it waits correctly. Without the blocked-task lookup that shape is
// indistinguishable from a crash (M9 exit retro §2.4, ×2; 2026-11-06: an
// agent parked on a merge wait read dead for an hour).
func (c *Core) Who(ctx context.Context) ([]model.Agent, error) {
	rows, err := store.ListAgents(ctx, c.db)
	if err != nil {
		return nil, model.Internalf("list agents: %v", err)
	}
	boards, err := store.ListBoards(ctx, c.db)
	if err != nil {
		return nil, model.Internalf("list boards: %v", err)
	}
	// active/blocked status per board, cached for the task lookups.
	activeByBoard := make(map[string]string, len(boards))
	blockedByBoard := make(map[string]string, len(boards))
	for _, br := range boards {
		b, err := boardToModel(br)
		if err != nil {
			return nil, err
		}
		if st, ok := b.Workflow.ByRole(model.RoleActive); ok {
			activeByBoard[br.Key] = st.Key
		}
		if st, ok := b.Workflow.ByRole(model.RoleBlocked); ok {
			blockedByBoard[br.Key] = st.Key
		}
	}
	now := c.clock.Now()
	out := make([]model.Agent, 0, len(rows))
	for _, r := range rows {
		a := model.Agent{
			Name:         r.Name,
			Capabilities: r.Capabilities,
			Roles:        r.Roles,
			FirstSeen:    r.FirstSeen,
			LastSeen:     r.LastSeen,
		}
		for _, br := range boards {
			if st, ok := activeByBoard[br.Key]; ok {
				held, err := store.HeldTaskOf(ctx, c.db, br.Key, r.Name, st, now)
				if err != nil {
					return nil, model.Internalf("held task lookup: %v", err)
				}
				if held != "" && a.HeldTask == nil {
					h := held
					a.HeldTask = &h
				}
			}
			if st, ok := blockedByBoard[br.Key]; ok {
				bk, err := store.BlockedTaskOf(ctx, c.db, br.Key, r.Name, st)
				if err != nil {
					return nil, model.Internalf("blocked task lookup: %v", err)
				}
				if bk != "" && a.BlockedTask == nil {
					b := bk
					a.BlockedTask = &b
				}
			}
		}
		// The liveness law (M13, LIA-344): board traffic within the window
		// OR a held, unexpired claim (HeldTaskOf already encodes
		// claim_expires_at > now plus the merge-wait exemption) — an agent
		// mid-work on a long silent step holds a valid claim, and the board
		// already knows it; a false dead alarm is worse than the window.
		a.Alive = now.Sub(r.LastSeen) <= LivenessWindow || a.HeldTask != nil
		st := c.livenessReading(&a, r.Host, r.PID)
		switch {
		// The aging reading comes first: a row past the stale window is
		// old, not just silent — it subsumes every finer reading (the
		// global who has no board, so it reads the default window).
		case now.Sub(r.LastSeen) >= DefaultStaleWindow:
			a.State = AgentStateStale
		case st == LivenessDead:
			a.State = AgentStateDead
		case a.HeldTask != nil:
			a.State = AgentStateActive
		case a.BlockedTask != nil:
			a.State = AgentStateParked
		case a.Alive:
			a.State = AgentStateIdle
		default:
			a.State = AgentStateDead
		}
		out = append(out, a)
	}
	return out, nil
}

// WhoBoard returns ONE board's roster (M11, LIA-129): the agents that have
// touched that board (its board_agents rows), most recent per-board touch
// first.
//
// The law: liveness is the per-board touch — `alive` is derived from the
// board's last_touch against LivenessWindow — an agent alive on another
// board (or globally) that has not touched THIS board in the window is dead
// on this board — OR a held, unexpired claim on this board (M13, LIA-344:
// the claim check is per-board; the held-task row carries the board, so a
// claim on another board does not keep the agent alive here). That is what
// makes the dispatcher's cross-board refusal possible: R4 on board A selects
// from board A's live agents only. The held/blocked rows are scoped to this
// board (a claim on another board does not park the agent here). last_seen
// in the response is the per-board touch. Capabilities and first_seen stay
// global (the agents table is server-wide configuration). An unknown board
// is NOT_FOUND (the board-scoped read contract).
//
// A board_agents row whose global agent row has since been deleted is
// skipped: the roster lists agents, not ghosts.
func (c *Core) WhoBoard(ctx context.Context, board string) ([]model.Agent, error) {
	b, wf, err := c.boardAndWorkflow(ctx, c.db, board)
	if err != nil {
		return nil, err
	}
	// The board's own stale window (boards.stale_window, seconds):
	// 0 = inherit the engine default (30 days), positive = the board's
	// own aging threshold — the per-board override pattern (input cap,
	// retention, the automerge bounds).
	staleWindow := DefaultStaleWindow
	if b.StaleWindow > 0 {
		staleWindow = time.Duration(b.StaleWindow) * time.Second
	}
	rows, err := store.ListBoardAgents(ctx, c.db, board)
	if err != nil {
		return nil, model.Internalf("list board agents: %v", err)
	}
	activeStatus, hasActive := wf.ByRole(model.RoleActive)
	blockedStatus, hasBlocked := wf.ByRole(model.RoleBlocked)
	now := c.clock.Now()
	out := make([]model.Agent, 0, len(rows))
	for _, r := range rows {
		g, err := store.GetAgent(ctx, c.db, r.Name)
		if err != nil {
			return nil, model.Internalf("load agent %s: %v", r.Name, err)
		}
		if g == nil {
			continue // deleted since its last touch
		}
		if g.Kind == string(model.AgentKindOperator) {
			// LIA-282: operators take no part in the roster (defensive —
			// the touch paths skip them, so this row cannot exist; the
			// kind filter is the law, not the touch discipline).
			continue
		}
		alive := now.Sub(r.LastTouch) <= LivenessWindow
		a := model.Agent{
			Name:         g.Name,
			Capabilities: g.Capabilities,
			Roles:        g.Roles,
			FirstSeen:    g.FirstSeen,
			LastSeen:     r.LastTouch,
		}
		if hasActive {
			held, err := store.HeldTaskOf(ctx, c.db, board, g.Name, activeStatus.Key, now)
			if err != nil {
				return nil, model.Internalf("held task lookup: %v", err)
			}
			if held != "" {
				h := held
				a.HeldTask = &h
				// The claim law (M13, LIA-344), per-board: the held-task
				// row carries THIS board, so a claim on another board does
				// not keep the agent alive here.
				alive = true
			}
		}
		if hasBlocked {
			bk, err := store.BlockedTaskOf(ctx, c.db, board, g.Name, blockedStatus.Key)
			if err != nil {
				return nil, model.Internalf("blocked task lookup: %v", err)
			}
			if bk != "" {
				bk2 := bk
				a.BlockedTask = &bk2
			}
		}
		a.Alive = alive
		st := c.livenessReading(&a, g.Host, g.PID)
		switch {
		// The aging reading comes first: no touch on this board in the
		// window (the board's own when set) — old, not just silent.
		case now.Sub(r.LastTouch) >= staleWindow:
			a.State = AgentStateStale
		case st == LivenessDead:
			a.State = AgentStateDead
		case a.HeldTask != nil:
			a.State = AgentStateActive
		case a.BlockedTask != nil:
			a.State = AgentStateParked
		case a.Alive:
			a.State = AgentStateIdle
		default:
			a.State = AgentStateDead
		}
		out = append(out, a)
	}
	return out, nil
}

// Stats returns board monitoring data across all boards (plan §18.3):
// per-status counts, the oldest blocked task, per-agent done/active flow,
// the "waiting on whom" block (M12, LIA-186), the attention mark list,
// the FAIL-pending review-verdict list (M11, LIA-128; terminal rows
// excluded, M13, LIA-530 — a terminal row carries no pending
// decision), the global last seq, and process uptime.
//
// Semantics (documented, MVP-scale):
//   - by_status sums per-board counts by status key
//   - by_agent[agent].active = tasks in the active role assigned to the agent
//   - by_agent[agent].done   = tasks in an end role whose last move to the
//     end was made by the agent (updated_by); rollups credit "board"
//   - waiting_on.oldest_by_status = per non-terminal status key, the
//     oldest row in that status (key + now - updated_at, the same
//     proxy law as blocked_oldest); terminal statuses do not wait
//   - waiting_on.held = active-role rows with their claim age (the claim
//     start being claim_expires_at minus the workflow TTL — the engine's
//     own claimTTL formula), closest to lapse first
//   - waiting_on.dead_reviewer = review-role rows whose reviewer is not
//     alive on the board (per-board liveness: last touch within
//     LivenessWindow; an absent roster row is dead) — the dead-reviewer
//     stall (LIA-145) made board-visible
//   - done_open_pr = RETIRED (M13, LIA-530): it was the
//     terminal-rows-with-open-PR list (M12, LIA-275); terminal rows
//     carry no pending decision, so the list is never set again. The
//     field stays on the wire (omitempty) for contract stability —
//     clients built on the old shape keep working against servers
//     that still set it
//   - fail_pending = task keys with a FAIL verdict on an open-or-
//     merged PR, excluding terminal rows (M13, LIA-530: a terminal
//     row carries no pending decision)
//   - attention = rows carrying a stored attention mark — terminal
//     rows never surface (the sweep computes no mark for an end-role
//     row, and a mark set before the row ended is cleared by the next
//     tick — the retired mention-unresolved class was the one role-less
//     exception, M13, LIA-348, retired by LIA-713)
func (c *Core) Stats(ctx context.Context) (*model.Stats, error) {
	boards, err := store.ListBoards(ctx, c.db)
	if err != nil {
		return nil, model.Internalf("list boards: %v", err)
	}
	return c.statsFor(ctx, boards, nil, nil)
}

// StatsBoard is the board-scoped stats read (M14, LIA-611): Stats over
// exactly one board — the summary's counts section (the per-status row
// counts, the oldest blocked, the waiting-on-merge block). A pure read:
// the same statsFor walk, one board. Unknown board = the NOT_FOUND
// envelope (fail-closed, like every board read).
func (c *Core) StatsBoard(ctx context.Context, board string) (*model.Stats, error) {
	br, err := store.GetBoard(ctx, c.db, board)
	if err != nil {
		return nil, err
	}
	if br == nil {
		return nil, model.NotFound("board " + board)
	}
	return c.statsFor(ctx, []*store.BoardRow{br}, nil, nil)
}

// StatsAll is the merged cross-board stats view (M13, LIA-347): Stats
// over the boards the caller can reach (the mode B ownership law,
// union.go), with the per-board attention arrays (Boards — board-key
// ascending, every reachable board gets a row, an empty array when the
// board is quiet) and the unreachable boards named (Skipped, sorted —
// a locked-out board is visible, not silent). The combined waiting_on
// (and every other aggregate) spans the reachable boards.
func (c *Core) StatsAll(ctx context.Context, caller string) (*model.Stats, error) {
	boards, err := store.ListBoards(ctx, c.db)
	if err != nil {
		return nil, model.Internalf("list boards: %v", err)
	}
	sort.Slice(boards, func(i, j int) bool { return boards[i].Key < boards[j].Key })
	reachable, skipped, err := c.reachableBoards(ctx, boards, caller)
	if err != nil {
		return nil, err
	}
	perBoard := map[string][]string{}
	perBoardCost := map[string]*float64{}
	st, err := c.statsFor(ctx, reachable, perBoard, perBoardCost)
	if err != nil {
		return nil, err
	}
	rows := make([]model.StatsBoard, 0, len(reachable))
	for _, br := range reachable {
		keys := perBoard[br.Key]
		if keys == nil {
			keys = []string{}
		}
		sort.Strings(keys)
		row := model.StatsBoard{Board: br.Key, Attention: keys}
		// The board's cost total (LIA-445): present when the board's
		// cost bound is set (the map's presence IS the opt-in signal).
		if total, ok := perBoardCost[br.Key]; ok {
			row.CostTotal = total
		}
		rows = append(rows, row)
	}
	st.Boards = rows
	if len(skipped) > 0 {
		st.Skipped = skipped
	}
	return st, nil
}

// statsFor is the Stats computation over one board list (every board in
// the plain view, the caller's reachable subset in the merged view).
// perBoardAttention, when non-nil, collects each board's attention keys
// for the per-board breakdown. perBoardCost, when non-nil, collects each
// board's cost total for the per-board breakdown (present only for a
// board whose attention.cost_bound is set — the presence IS the opt-in
// signal, LIA-445).
func (c *Core) statsFor(ctx context.Context, boards []*store.BoardRow,
	perBoardAttention map[string][]string, perBoardCost map[string]*float64) (*model.Stats, error) {
	byStatus := map[string]int{}
	byAgent := map[string]model.AgentStats{}
	var oldest *store.TaskRow
	var attention []string
	failPendingSet := map[string]bool{}
	waitingMergeSet := map[string]bool{}
	prPollerFacts, prPollerStateless := 0, 0
	oldestInStatus := map[string]*store.TaskRow{}
	var held []model.HeldRow
	var deadReviewer []model.DeadReviewerRow
	// The review funnel (R5 of the review-rules rollout): the in-review
	// rows (key, class, reviewer, time in review, the firing mark) and
	// the trailing-24h completion counts by path — pure composition of
	// the stored decisions, the event log, and the roster (no new
	// state, no new events).
	var reviewFunnelRows []model.ReviewFunnelRow
	var reviewFunnelCounts model.ReviewFunnelCounts
	// The per-board cost rollups (LIA-445): the board's cost bound and
	// the sum of the rows' reported costs, collected as the boards are
	// walked (zero = the board has no reports; the bound is 0 = OFF).
	boardCostBound := map[string]float64{}
	boardCostTotal := map[string]float64{}
	for _, br := range boards {
		b, err := boardToModel(br)
		if err != nil {
			return nil, err
		}
		boardCostBound[br.Key] = b.Workflow.Attention.CostBound
		counts, err := store.TaskCountByStatus(ctx, c.db, br.Key)
		if err != nil {
			return nil, model.Internalf("task counts: %v", err)
		}
		for s, n := range counts {
			byStatus[s] += n
		}
		// per-agent flow from the full task list (small boards).
		tasks, err := store.AllTasks(ctx, c.db, br.Key)
		if err != nil {
			return nil, model.Internalf("all tasks: %v", err)
		}
		// Per-board liveness for the dead-reviewer flag: the law is the
		// per-board touch (an agent alive on another board is dead here;
		// an absent roster row is dead).
		roster, err := c.WhoBoard(ctx, br.Key)
		if err != nil {
			return nil, model.Internalf("who board: %v", err)
		}
		aliveAgents := map[string]bool{}
		for _, ag := range roster {
			aliveAgents[ag.Name] = ag.Alive
		}
		// The board's PR facts (loaded before the task loop so the
		// waiting-on-merge bucket joins the rows against them in-loop,
		// and the fail-pending + poller-visibility counts below reuse
		// the same load).
		facts, err := store.ListPRFactsForBoard(ctx, c.db, br.Key)
		if err != nil {
			return nil, model.Internalf("board pr facts: %v", err)
		}
		for _, t := range tasks {
			st, ok := b.Workflow.Status(t.Status)
			if !ok {
				continue
			}
			// The waiting-on-merge bucket (M12, LIA-220): the rows the
			// per-status counts read as "work happening" while they are
			// parked on the owner's merge.
			if awaitingMerge(st.Role, t, facts) {
				waitingMergeSet[t.Key] = true
			}
			if st.Role == model.RoleActive && t.Assignee != "" {
				s := byAgent[t.Assignee]
				s.Active++
				byAgent[t.Assignee] = s
			}
			if st.Role == model.RoleEnd && t.UpdatedBy != "" {
				s := byAgent[t.UpdatedBy]
				s.Done++
				byAgent[t.UpdatedBy] = s
			}
			// The done-row-with-open-PR stall signal (M12, LIA-275) is
			// RETIRED (M13, LIA-530): terminal rows carry no pending
			// decision, so no stats list surfaces them. The member
			// stays on the wire (omitempty, never set again) for
			// contract stability; its orphan-fact exclusion (M13,
			// LIA-521) retires with it — an orphan fact stays
			// correctable through the report surface (prfacts.go),
			// which no longer needs the flag as its witness.
			// The attention mark list: the mark is engine-written, and
			// the sweep never leaves one on a terminal row (an end-role
			// row computes to no mark, and a mark set before the row
			// ended is cleared by the next tick — the retired
			// mention-unresolved class was the one role-less exception,
			// M13, LIA-348, retired by LIA-713), so the list carries no
			// stale terminal entry (M13, LIA-530).
			if t.AttentionReason != nil {
				attention = append(attention, t.Key)
				if perBoardAttention != nil {
					perBoardAttention[br.Key] = append(perBoardAttention[br.Key], t.Key)
				}
			}
			// The cost rollup (LIA-445): unreported rows contribute
			// nothing; the sum is over the whole board (a done row's
			// report is the board's cost, like a cancelled one's).
			if t.Cost != nil {
				boardCostTotal[br.Key] += *t.Cost
			}
			// The "waiting on whom" block (M12, LIA-186): terminal
			// statuses do not wait.
			if st.Role != model.RoleEnd {
				if cur, seen := oldestInStatus[t.Status]; !seen ||
					t.UpdatedAt.Before(cur.UpdatedAt) ||
					(t.UpdatedAt.Equal(cur.UpdatedAt) && t.Key < cur.Key) {
					oldestInStatus[t.Status] = t
				}
			}
			if st.Role == model.RoleActive && t.Assignee != "" && t.ClaimExpiresAt != nil {
				claimStart := t.ClaimExpiresAt.Add(-time.Duration(b.Workflow.Claim.TTLMin) * time.Minute)
				held = append(held, model.HeldRow{
					Key:       t.Key,
					Assignee:  t.Assignee,
					ClaimAgeH: c.clock.Now().Sub(claimStart).Hours(),
				})
			}
			if st.Role == model.RoleReview && t.Reviewer != "" && !aliveAgents[t.Reviewer] {
				deadReviewer = append(deadReviewer, model.DeadReviewerRow{
					Key:      t.Key,
					Reviewer: t.Reviewer,
					AgeH:     c.clock.Now().Sub(t.UpdatedAt).Hours(),
				})
			}
			// The funnel's in-review row (R5): the row's recorded class
			// ("" = uncomputed), its reviewer, its time in review (the
			// most recent move INTO the review role — the last-activity
			// timestamp is the fallback when the move is not in the
			// log), and the firing attention mark (the "why is it stuck"
			// one-liner, when one stands).
			if st.Role == model.RoleReview {
				row := model.ReviewFunnelRow{
					Key:      t.Key,
					Class:    recordedClass(t),
					Reviewer: t.Reviewer,
				}
				if t.AttentionReason != nil {
					row.Mark = *t.AttentionReason
				}
				if reviewSt, ok := b.Workflow.ByRole(model.RoleReview); ok {
					if entry := c.reviewEntryTime(ctx, t.ID, reviewSt.Key); entry != nil {
						row.AgeH = c.clock.Now().Sub(*entry).Hours()
					} else {
						row.AgeH = c.clock.Now().Sub(t.UpdatedAt).Hours()
					}
				}
				reviewFunnelRows = append(reviewFunnelRows, row)
			}
		}
		// FAIL review verdicts beside an open-or-merged PR (M11, LIA-128,
		// docs/github-integration.md §8): the task keys the owner
		// should see before merging — a FAIL on a closed-unmerged PR is
		// stale (the PR is gone), so it does not count, and a FAIL beside
		// a TERMINAL row is stale the same way (M13, LIA-530: a terminal
		// row carries no pending decision — the work is closed, the
		// verdict is history). Reuses the board's fact load taken before
		// the task loop.
		terminalTasks := map[string]bool{}
		for _, t := range tasks {
			if ts, ok := b.Workflow.Status(t.Status); ok && ts.Role == model.RoleEnd {
				terminalTasks[t.Key] = true
			}
		}
		for _, f := range facts {
			if f.ReviewVerdict != model.PRVerdictFail {
				continue
			}
			if f.State != model.PRStateOpen && f.State != model.PRStateMerged {
				continue
			}
			if terminalTasks[f.TaskKey] {
				continue
			}
			failPendingSet[f.TaskKey] = true
		}
		// PR poller visibility (M12, LIA-206): count every fact, and
		// the ones with no observed state — a token that lost access to
		// the repo reports not-found for every PR, so every fact stays
		// stateless and the merged-pr / terminal-prs marks go blind.
		prPollerFacts += len(facts)
		for _, f := range facts {
			if f.State == "" {
				prPollerStateless++
			}
		}
		if blockedSt, ok := b.Workflow.ByRole(model.RoleBlocked); ok {
			ob, err := store.OldestBlocked(ctx, c.db, br.Key, blockedSt.Key)
			if err != nil {
				return nil, model.Internalf("oldest blocked: %v", err)
			}
			if ob != nil && (oldest == nil || ob.UpdatedAt.Before(oldest.UpdatedAt)) {
				oldest = ob
			}
		}
		// The funnel's trailing-24h completion counts (R5): the
		// auto-merge act by its proof, the review exits by the actor's
		// kind — the board's event log is the source.
		c.reviewFunnelCounts(ctx, br.Key, b.Workflow, &reviewFunnelCounts)
	}
	last, err := store.LastSeq(ctx, c.db)
	if err != nil {
		return nil, model.Internalf("last seq: %v", err)
	}
	out := &model.Stats{
		ByStatus: byStatus,
		ByAgent:  byAgent,
		LastSeq:  last,
		UptimeS:  c.UptimeS(),
	}
	if len(attention) > 0 {
		sort.Strings(attention)
		out.Attention = attention
	}
	if len(failPendingSet) > 0 {
		failPending := make([]string, 0, len(failPendingSet))
		for k := range failPendingSet {
			failPending = append(failPending, k)
		}
		sort.Strings(failPending)
		out.FailPending = failPending
	}
	// The waiting-on-merge block (M12, LIA-220): absent when nothing
	// waits (omitempty) — a quiet board shows nothing new.
	if len(waitingMergeSet) > 0 {
		waitingMerge := make([]string, 0, len(waitingMergeSet))
		for k := range waitingMergeSet {
			waitingMerge = append(waitingMerge, k)
		}
		sort.Strings(waitingMerge)
		out.WaitingOnMerge = &model.WaitingOnMerge{Count: len(waitingMerge), Keys: waitingMerge}
	}
	// The review funnel (R5): present when the boards carry review rows
	// or the window had completions (omitempty: a quiet board shows
	// nothing new, like every other member here).
	if len(reviewFunnelRows) > 0 || reviewFunnelCounts != (model.ReviewFunnelCounts{}) {
		sort.Slice(reviewFunnelRows, func(i, j int) bool {
			return reviewFunnelRows[i].Key < reviewFunnelRows[j].Key
		})
		out.ReviewFunnel = &model.ReviewFunnel{InReview: reviewFunnelRows, Last24h: reviewFunnelCounts}
	}
	if prPollerFacts > 0 {
		// The board has PR facts: surface the poller's visibility.
		out.PRPoller = &model.PRPoller{Facts: prPollerFacts, Stateless: prPollerStateless}
	}
	// The done-row-with-open-PR member (M12, LIA-275) is retired and
	// never set again (M13, LIA-530) — see the task-loop tombstone.
	if oldest != nil {
		ageH := c.clock.Now().Sub(oldest.UpdatedAt).Hours()
		out.BlockedOldest = &model.BlockedOldest{Key: oldest.Key, AgeH: ageH}
	}
	// The "waiting on whom" block (M12, LIA-186): always present (the
	// empty shapes are meaningful — an empty map says "nothing waits").
	waiting := &model.WaitingOn{OldestByStatus: map[string]model.OldestInStatus{}}
	for status, row := range oldestInStatus {
		waiting.OldestByStatus[status] = model.OldestInStatus{
			Key:  row.Key,
			AgeH: c.clock.Now().Sub(row.UpdatedAt).Hours(),
		}
	}
	sort.Slice(held, func(i, j int) bool { return held[i].ClaimAgeH > held[j].ClaimAgeH })
	if len(held) > 0 {
		waiting.Held = held
	}
	sort.Slice(deadReviewer, func(i, j int) bool { return deadReviewer[i].Key < deadReviewer[j].Key })
	if len(deadReviewer) > 0 {
		waiting.DeadReviewer = deadReviewer
	}
	out.WaitingOn = waiting
	// The cost rollup (LIA-445): present only when the board's
	// attention.cost_bound is set (0/absent = OFF — byte-for-byte today)
	// and the list is ONE board (a multi-board plain view has no single
	// "the board" to roll up — the merged view's per-board rows carry
	// the totals).
	if len(boards) == 1 {
		br := boards[0]
		if boardCostBound[br.Key] > 0 {
			total := boardCostTotal[br.Key]
			bound := boardCostBound[br.Key]
			out.CostTotal = &total
			out.CostBound = &bound
		}
	}
	if perBoardCost != nil {
		for _, br := range boards {
			if boardCostBound[br.Key] > 0 {
				total := boardCostTotal[br.Key]
				perBoardCost[br.Key] = &total
			}
		}
	}
	return out, nil
}

// Export returns the full board snapshot (plan §18.1 / P6). The snapshot is
// taken on the single-connection pool inside one read, so it is consistent:
// a file copy of the DB at the same instant round-trips byte-identically.
func (c *Core) Export(ctx context.Context, board string) (*model.Export, error) {
	b, err := c.GetBoard(ctx, board)
	if err != nil {
		return nil, err
	}
	tasks, err := store.AllTasks(ctx, c.db, board)
	if err != nil {
		return nil, model.Internalf("all tasks: %v", err)
	}
	modelTasks := make([]model.Task, 0, len(tasks))
	for _, t := range tasks {
		m, err := c.taskToModel(ctx, c.db, t)
		if err != nil {
			return nil, err
		}
		modelTasks = append(modelTasks, *m)
	}
	crows, err := store.CommentsForExport(ctx, c.db, board)
	if err != nil {
		return nil, model.Internalf("comments: %v", err)
	}
	// The board's documents and their revision logs (schema v33,
	// LIA-677): the snapshot carries the whole entity, so a restore
	// reproduces documents, revisions, and shas byte-for-byte.
	docs, err := store.AllDocuments(ctx, c.db, board)
	if err != nil {
		return nil, model.Internalf("documents: %v", err)
	}
	modelDocs := make([]model.Document, 0, len(docs))
	for _, d := range docs {
		modelDocs = append(modelDocs, *c.docToModel(d))
	}
	docRevs, err := store.AllDocumentRevisions(ctx, c.db, board)
	if err != nil {
		return nil, model.Internalf("document revisions: %v", err)
	}
	docIDToKey := map[int64]string{}
	for _, d := range docs {
		docIDToKey[d.ID] = d.Key
	}
	modelDocRevs := make([]model.DocumentRevision, 0, len(docRevs))
	for _, r := range docRevs {
		modelDocRevs = append(modelDocRevs, revToModel(r, docIDToKey[r.DocID]))
	}
	// comment task keys, resolved once
	taskKey := map[int64]string{}
	for _, t := range tasks {
		taskKey[t.ID] = t.Key
	}
	comments := make([]model.Comment, 0, len(crows))
	for _, r := range crows {
		var at *string
		if r.At != nil {
			at = r.At
		}
		comments = append(comments, model.Comment{ID: r.ID, CommentSeq: r.ID, Task: taskKey[r.TaskID], Author: r.Author, Body: r.Body, At: at, CreatedAt: r.CreatedAt})
	}
	agents, err := c.Who(ctx)
	if err != nil {
		return nil, err
	}
	// The export is a golden/backup artifact: order its agent list by name
	// so a byte-identical round-trip does not depend on roster tie-breaks.
	sort.Slice(agents, func(i, j int) bool { return agents[i].Name < agents[j].Name })
	last, err := store.LastSeq(ctx, c.db)
	if err != nil {
		return nil, model.Internalf("last seq: %v", err)
	}
	return &model.Export{
		Version:           ExportVersion,
		ExportedAt:        c.clock.Now(),
		Board:             *b,
		Workflow:          *b.Workflow,
		Tasks:             modelTasks,
		Comments:          comments,
		Agents:            agents,
		Documents:         modelDocs,
		DocumentRevisions: modelDocRevs,
		LastSeq:           last,
	}, nil
}

// Health is the liveness probe payload (version stamped at serve start).
func (c *Core) Health(ctx context.Context) model.Health {
	last, _ := store.LastSeq(ctx, c.db)
	return model.Health{
		OK:      true,
		Version: c.version,
		Seq:     last,
		UptimeS: c.UptimeS(),
	}
}

// recordedClass — the row's recorded review decision's class ("" when
// the row carries none: the uncomputed row). The funnel's class reader
// (R5 of the review-rules rollout, LIA-729): a sibling of the
// review-reflex's own reader, named apart so the two pieces merge in
// any order (the reflex's lands in its own PR); the consolidation is
// a post-merge cleanup, not a merge-order dependency.
func recordedClass(t *store.TaskRow) string {
	if t.ReviewDecisionJSON == nil {
		return ""
	}
	var d model.ReviewDecision
	if err := json.Unmarshal([]byte(*t.ReviewDecisionJSON), &d); err != nil {
		return ""
	}
	return d.Class
}

// reviewEntryTime returns the time of the task's most recent move INTO
// the given status (the review role, for the funnel's time-in-review) —
// the event log is the source (the row's own last-activity timestamp is
// the caller's fallback when the move is not in the log). Newest first:
// the first matching move is the answer.
func (c *Core) reviewEntryTime(ctx context.Context, taskID int64, status string) *time.Time {
	rows, err := store.EventsForTask(ctx, c.db, taskID, 200)
	if err != nil {
		return nil
	}
	for _, e := range rows {
		if e.Kind != string(model.EventTaskMoved) {
			continue
		}
		var d struct {
			To string `json:"to"`
		}
		if json.Unmarshal([]byte(e.DataJSON), &d) != nil || d.To != status {
			continue
		}
		at := e.At
		return &at
	}
	return nil
}

// reviewFunnelCounts adds the board's trailing-24h review completions
// to the funnel counts (R5): the auto-merge act by the proof that backed
// it (an absent proof — a pre-field record — is the bar, the only proof
// of its time), and the review exits: a review → active move is the
// rejection, a review → end move is the approval, bucketed by the
// acting agent's kind (an agent-kind actor — including the record-exit
// close of an all-PRs-merged row — is agent-approved; an operator-kind
// actor is human-approved). The system actors (the board's own sweeps)
// are not verdicts: a claim-expiry recycle is not an approval.
func (c *Core) reviewFunnelCounts(ctx context.Context, board string, wf *model.Workflow, counts *model.ReviewFunnelCounts) {
	cutoff := c.clock.Now().Add(-ReviewFunnelWindow)
	// The auto-merge act (by the proof that backed it).
	merges, err := store.ListEventsFiltered(ctx, c.db, model.EventFilter{
		Board: board, Kind: string(model.EventAutoMerge), Tail: ReviewFunnelEventTail,
	})
	if err == nil {
		for _, e := range merges {
			if e.At.Before(cutoff) {
				continue
			}
			var d struct {
				Proof string `json:"proof"`
			}
			json.Unmarshal([]byte(e.DataJSON), &d)
			if d.Proof == "relaxed" {
				counts.AutoMergedRelaxed++
			} else {
				counts.AutoMergedBar++
			}
		}
	}
	reviewSt, hasReview := wf.ByRole(model.RoleReview)
	if !hasReview {
		return
	}
	endSt, hasEnd := wf.ByRole(model.RoleEnd)
	// The review exits (the approval by the actor's kind, the
	// rejection), from the task-move events.
	moves, err := store.ListEventsFiltered(ctx, c.db, model.EventFilter{
		Board: board, Kind: string(model.EventTaskMoved), Tail: ReviewFunnelEventTail,
	})
	if err != nil {
		return
	}
	kindCache := map[string]string{}
	for _, e := range moves {
		if e.At.Before(cutoff) {
			continue
		}
		var d struct {
			From string `json:"from"`
			To   string `json:"to"`
		}
		if json.Unmarshal([]byte(e.DataJSON), &d) != nil || d.From != reviewSt.Key {
			continue
		}
		if e.Actor == "board" || e.Actor == "board-poller" {
			continue // the system's recycles are not verdicts
		}
		if d.To == wf.Claim.To {
			counts.Rejected++
			continue
		}
		if !hasEnd || d.To != endSt.Key {
			continue
		}
		kind, ok := kindCache[e.Actor]
		if !ok {
			kind = "unknown"
			if a, err := store.GetAgent(ctx, c.db, e.Actor); err == nil && a != nil {
				kind = a.Kind
			}
			kindCache[e.Actor] = kind
		}
		switch kind {
		case "agent":
			counts.AgentApproved++
		case "operator":
			counts.HumanApproved++
		}
	}
}
