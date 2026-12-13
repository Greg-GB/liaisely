// SPDX-License-Identifier: AGPL-3.0-only

// bridge.go is the cross-face propagation path (plan §18.5, test I7): it
// watches the engine's durable event log and re-publishes board-side state
// changes as A2A status events, so subscribers on the A2A face see
// mutations made on ANY other face (REST, CLI, MCP, another server).
//
// Design: the board's activity log is the arbiter. On every durable advance
// the bridge re-derives each affected task's A2A state from the live board
// row, overwrites the join row (SetA2ATaskState — no OCC: the board state
// is the truth), and writes a TaskStatusUpdateEvent into the SDK's in-memory
// event queue for live SSE subscribers.
//
// Convergence, not consensus: the bridge and the SDK's own store updates
// (the executor path) both write the join row. They cannot diverge because
// both derive from the same board row; the state-equality check below
// suppresses duplicate events (e.g. the create path, where the SDK already
// stored submitted before the bridge sees the task-created event).
//
// Durability: the bridge starts from the current LastSeq. Events committed
// before it starts are either already reflected in the join rows or will be
// self-healed on the next A2A read (Store.Get). Every sweep re-reads the
// live board state, so a missed or re-ordered event is self-correcting.
package a2aserver

import (
	"context"
	"database/sql"
	"log/slog"
	"time"

	"github.com/a2aproject/a2a-go/v2/a2a"
	"github.com/a2aproject/a2a-go/v2/a2asrv/eventqueue"
	"github.com/a2aproject/a2a-go/v2/a2asrv/taskstore"

	"github.com/Greg-GB/liaisely/internal/logic"
	"github.com/Greg-GB/liaisely/internal/store"
)

// bridgePoll bounds the bridge's wait between event-log sweeps. The engine's
// bus is a fast path for local mutations; the poll additionally covers
// mutations committed by other processes (REST, CLI, MCP) that cannot reach
// this process's bus.
const bridgePoll = 250 * time.Millisecond

// queueWriteTimeout caps a write into the in-memory event queue so a stuck
// subscriber cannot wedge the bridge (the queue is bounded and in-memory).
const queueWriteTimeout = time.Second

// Bridge watches the event log and mirrors board state into the A2A face.
type Bridge struct {
	core *logic.Core
	db   *store.DB
	qm   eventqueue.Manager
	log  *slog.Logger
}

// NewBridge builds the cross-face bridge.
func NewBridge(core *logic.Core, db *store.DB, qm eventqueue.Manager, log *slog.Logger) *Bridge {
	return &Bridge{core: core, db: db, qm: qm, log: log}
}

// Run watches the event log until ctx is done. It starts from the current
// LastSeq: events committed before the bridge is up are already reflected in
// the join rows (or will be self-healed on the next A2A read).
func (b *Bridge) Run(ctx context.Context) {
	baseline, err := store.LastSeq(ctx, b.db)
	if err != nil {
		b.log.Error("bridge: read last seq", "err", err)
		return
	}
	for {
		wctx, cancel := context.WithTimeout(ctx, bridgePoll)
		b.core.Bus().Wait(wctx, baseline)
		cancel()
		if ctx.Err() != nil {
			return
		}
		current, err := store.LastSeq(ctx, b.db)
		if err != nil {
			b.log.Error("bridge: read last seq", "err", err)
			continue // the poll timeout bounds the retry
		}
		if current > baseline {
			processed, ok := b.sync(ctx, baseline)
			if ok && processed > baseline {
				baseline = processed
			}
			// On a failed sweep the baseline is left untouched: the next
			// sweep re-applies, which is safe (state equality suppresses
			// duplicates).
		}
	}
}

// sync applies all durable events newer than from to the A2A join table, in
// batches of MaxEventBatch (board="" = all boards). It returns the last
// processed seq and whether the sweep completed. A mid-sweep failure returns
// the last good seq and ok=false.
func (b *Bridge) sync(ctx context.Context, from int64) (int64, bool) {
	for {
		if ctx.Err() != nil {
			return from, false
		}
		events, err := store.ListEvents(ctx, b.db, "", from, logic.MaxEventBatch)
		if err != nil {
			b.log.Error("bridge: list events", "err", err, "from", from)
			return from, false
		}
		for _, ev := range events {
			from = ev.Seq
			if ev.TaskKey == nil || *ev.TaskKey == "" {
				continue // board-level / agent-level event: no task to mirror
			}
			b.apply(ctx, ev.Board, *ev.TaskKey)
		}
		if len(events) < logic.MaxEventBatch {
			return from, true
		}
	}
}

// apply re-derives one board task's A2A state and publishes it when it
// changed. Tasks without an A2A side (created on another face) are skipped:
// there is no join row to update, and a later A2A read self-heals anyway.
func (b *Bridge) apply(ctx context.Context, board, key string) {
	row, err := store.FindA2ATaskByBoardKey(ctx, b.db, board, key)
	if err != nil {
		b.log.Error("bridge: find a2a task", "err", err, "board", board, "task", key)
		return
	}
	if row == nil {
		return
	}
	boardRow, err := b.core.GetBoard(ctx, board)
	if err != nil {
		return
	}
	// A machine sweep read: anonymous (no watermark, LIA-681).
	ts, err := b.core.GetTask(ctx, board, key, "")
	if err != nil {
		return // task vanished mid-sweep; nothing to re-derive
	}
	st := mapState(boardRow.Workflow, ts.Task)
	if string(st) == row.StatusState {
		return
	}
	now := time.Now().UTC()
	if err := store.WriteTx(ctx, b.db, func(tx *sql.Tx) error {
		_, err := store.SetA2ATaskState(ctx, tx, row.A2AID, string(st), now)
		return err
	}); err != nil {
		b.log.Error("bridge: set a2a state", "err", err, "task", row.A2AID)
		return
	}
	b.push(ctx, row, st, now)
}

// push delivers the status update to live SSE subscribers via the SDK's
// in-memory event queue. With no active subscriber (the common case) this
// is a cheap no-op: the in-memory manager accepts writers on demand.
func (b *Bridge) push(ctx context.Context, row *store.A2ATaskRow, st a2a.TaskState, at time.Time) {
	w, err := b.qm.CreateWriter(ctx, a2a.TaskID(row.A2AID))
	if err != nil {
		return
	}
	defer w.Close()
	ev := &a2a.TaskStatusUpdateEvent{
		TaskID:    a2a.TaskID(row.A2AID),
		ContextID: row.ContextID,
		Status:    a2a.TaskStatus{State: st, Timestamp: &at},
	}
	wctx, cancel := context.WithTimeout(ctx, queueWriteTimeout)
	err = w.Write(wctx, &eventqueue.Message{
		Event:       ev,
		TaskVersion: taskstore.TaskVersion(row.Version),
		Protocol:    a2a.Version,
	})
	cancel()
	if err != nil && ctx.Err() == nil {
		b.log.Debug("bridge: queue write", "err", err, "task", row.A2AID)
	}
}
