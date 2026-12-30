// SPDX-License-Identifier: AGPL-3.0-only

// events.go — the activity long-poll (plan §18.3):
//
//	GET /api/v1/events?since=&timeout=&board=
//
// The client passes its last durable seq and gets back every event after it
// (capped at the engine's MaxEventBatch = 200). A cursorless read (no
// since) is the tail of the log — the last 200 events (LIA-652) — not the
// head: a new client wants the recent state, not the log's first day. The server holds the request
// until a new event lands or the timeout expires; a timeout is a SUCCESS
// with empty items (the caller re-polls with the same since). This is the
// idle-loop primitive for remote agents and the `watch`/`log` CLI commands.
//
// Superset beyond §18.3 (documented, also in openapi.json):
//   - board: per-board scope ("" = the global log across all boards, the
//     §18.3 default)
//   - timeout: 0 is legal and means "no wait, return the snapshot now"
//   - tail/limit: the filtered snapshot read (the service's
//     EventsSnapshot). Present on the request, the read returns what is
//     already committed — the timeout is ignored, and the filter law is
//     the engine's (tail and since are mutually exclusive, non-negative
//     values, kind/actor/task are equality filters — task is a task key,
//     board-scoped when board is set)
//   - kind/actor/task WITHOUT a tail or limit: the filtered long-poll (the
//     service's WaitEventsFiltered, M12 LIA-245). The request is held
//     until a MATCHING event commits after since — the same wait contract
//     as the unfiltered path (a timeout is a SUCCESS with empty items; the
//     caller re-polls with the same since); non-matching events are
//     skipped without resetting the cursor
//
// Durability: the wait is a hint, not a contract — the engine always
// re-reads the durable event log (plan §19), so no event is ever lost,
// across restarts included: since replays.
package api

import (
	"context"
	"net/http"
	"strconv"
	"time"

	"github.com/Greg-GB/liaisely/internal/model"
)

// maxEventsTimeout is the plan's long-poll ceiling (§21 limits): 55 s. The
// HTTP deadline adds a safety margin on top so a stuck engine wait cannot
// hold a connection forever; the margin is server-side only.
const (
	maxEventsTimeout = 55 * time.Second
	eventsDeadline   = 5 * time.Second
)

// events — GET /api/v1/events → {items:[event...], last_seq}.
func (s *Server) events(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()

	since := int64(0)
	if v := q.Get("since"); v != "" {
		n, err := strconv.ParseInt(v, 10, 64)
		if err != nil || n < 0 {
			s.writeError(w, model.BadRequest("since must be a non-negative integer"))
			return
		}
		since = n
	}

	timeout := 30 * time.Second // the MCP default (§18.4); 0 = snapshot
	if v := q.Get("timeout"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 0 || n > 55 {
			s.writeError(w, model.BadRequest("timeout must be an integer 0..55 (seconds)"))
			return
		}
		timeout = time.Duration(n) * time.Second
	}

	board := q.Get("board") // "" = global log (the §18.3 default scope)

	// The board-scoped event log (LIA-446): the membership gate, the
	// read class ("" = the global log — not board-scoped, ungated here).
	if board != "" && !s.boardACL(w, r, board, aclRead) {
		return
	}

	tail := 0
	if v := q.Get("tail"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 0 {
			s.writeError(w, model.BadRequest("tail must be a non-negative integer"))
			return
		}
		tail = n
	}
	kind := q.Get("kind") // equality filter; "" = any
	actor := q.Get("actor")
	task := q.Get("task") // task-key equality filter; "" = any task
	limit := 0
	if v := q.Get("limit"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 0 {
			s.writeError(w, model.BadRequest("limit must be a non-negative integer"))
			return
		}
		limit = n
	}

	var (
		page *model.EventsPage
		err  error
	)
	if tail > 0 || limit > 0 {
		// A tail or limit is a SNAPSHOT read (the service's
		// EventsSnapshot): it returns what is already committed — the
		// timeout is ignored. The engine owns the filter law; the face
		// just carries the parameters.
		page, err = s.svc.EventsSnapshot(r.Context(), model.EventFilter{
			Board: board, Since: since, Tail: tail, Kind: kind, Actor: actor, Task: task, Limit: limit,
		})
	} else if entry, admitted := s.waiters.tryEnter(board); admitted {
		// The long-poll: held until an event commits after since (a
		// timeout is a SUCCESS with empty items; the caller re-polls with
		// the same since). kind/actor/task without a tail or limit make it
		// a FILTERED wait (M12, LIA-245): held until a MATCHING event
		// commits; non-matching events are skipped without resetting the
		// cursor.
		// Waiter presence (G4, LIA-263): counted for the duration of
		// the long-poll attachment — the fresh gauge behind
		// lia_longpoll_waiters (the wait histogram keeps the durations).
		// The pool count (LIA-254) is the admission decision: a scope
		// at the cap falls through to the snapshot branch below.
		defer s.waiters.leave(entry)
		s.eventWaiters.Add(1)
		defer s.eventWaiters.Add(-1)
		// The held-channel registry's set/clear seam (the long-poll
		// route, docs/dispatcher-engagement.md §1/§4, LIA-755): a
		// board-scoped long-poll by an identified agent IS a held
		// channel for that agent — the reachability proof the delivery
		// gate reads. The connection's life is the channel's life:
		// register on entry, clear on return (a dead connection is a
		// dead channel; the not-reached event is the board's record of
		// it). The global log (board "") and an identity-less read
		// record nothing — the registry is per-board and per-identity
		// by law.
		if agent := ctxAgent(r.Context()); agent != "" && board != "" {
			s.svc.RegisterChannel(board, agent)
			defer s.svc.UnregisterChannel(board, agent)
		}
		// The engine returns on timeout with whatever it has (possibly
		// empty); the HTTP deadline is the safety net past that.
		ctx, cancel := context.WithTimeout(r.Context(), timeout+eventsDeadline)
		defer cancel()
		// The shutdown seam (the SIGTERM clean-shutdown fix): the wait
		// context's cancel is the waiter's release — releaseAll at
		// shutdown cancels it, the wait loop returns the committed
		// snapshot as a success (its own documented exit), and the
		// connection drains instead of outliving the stop-signal window.
		s.waiters.attach(entry, cancel)
		if kind != "" || actor != "" || task != "" {
			page, err = s.svc.WaitEventsFiltered(ctx, board, since, timeout, model.EventFilter{
				Kind: kind, Actor: actor, Task: task,
			})
		} else if board == "" {
			page, err = s.svc.WaitEventsAll(ctx, since, timeout)
		} else {
			page, err = s.svc.WaitEvents(ctx, board, since, timeout)
		}
		if err != nil && ctx.Err() != nil {
			// The shutdown seam: the wait context died while the wait's
			// first snapshot read had not yet landed — the race between
			// releaseAll (or a late attach's at-once release) and the
			// wait's entry. Serve the committed snapshot instead of an
			// error: returning the current state is the wait contract's
			// own exit, so a shutting-down server answers a held
			// connection with a clean 200, never a 5xx. The request
			// context is still alive (Shutdown drains; it does not
			// cancel), and the store is open until the drain ends.
			page, err = s.svc.EventsSnapshot(r.Context(), model.EventFilter{
				Board: board, Since: since, Kind: kind, Actor: actor, Task: task,
			})
		}
	} else {
		// Waiter cap (LIA-254): the board scope already holds
		// WaiterCap long-polls — a stuck-waiter flood. This waiter
		// DEGRADES to the snapshot of what is already committed (the
		// same read the tail/limit branches take): the timeout is
		// ignored, and the caller re-polls with the same since. A
		// waiter becomes a poller, never a queue — non-waiters on the
		// board are never blocked behind a held connection.
		page, err = s.svc.EventsSnapshot(r.Context(), model.EventFilter{
			Board: board, Since: since, Kind: kind, Actor: actor, Task: task,
		})
	}
	if err != nil {
		s.writeError(w, err)
		return
	}
	if page.Items == nil {
		page.Items = []model.Event{}
	}
	writeJSON(w, http.StatusOK, page)
}
