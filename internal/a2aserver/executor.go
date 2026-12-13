// SPDX-License-Identifier: AGPL-3.0-only

// executor.go implements the A2A SDK's AgentExecutor: it maps A2A messages
// onto board tasks and keeps the A2A task alive for the board task's
// lifetime (a long-running execution, one per A2A task).
//
// Flow:
//
//	message/send (new)     → create the board task (stamped with the A2A id),
//	                          yield the initial Task (submitted), then watch
//	                          the board until the task is terminal.
//	message/send (follow-up) → the board task is NOT touched (A2A conversation
//	                          history is A2A-side); re-emit the current board
//	                          state and keep watching while the task is open.
//	tasks/cancel            → move the board task to the workflow's cancelled
//	                          end status; the board's claim rules still apply
//	                          (NOT_ASSIGNEE when another agent holds it — the
//	                          board is the law).
//
// The board is the source of truth: each watch pass re-reads the live board
// task and yields a TaskStatusUpdateEvent only when the mapped A2A state
// changes. This is what makes I7 live cross-face propagation work — a
// move made on the CLI, REST, or MCP face shows up to A2A subscribers.
package a2aserver

import (
	"context"
	"fmt"
	"iter"
	"log/slog"
	"strings"
	"time"

	"github.com/a2aproject/a2a-go/v2/a2a"
	"github.com/a2aproject/a2a-go/v2/a2asrv"

	"github.com/Greg-GB/liaisely/internal/logic"
	"github.com/Greg-GB/liaisely/internal/model"
	"github.com/Greg-GB/liaisely/internal/store"
)

// watchPoll bounds the executor's wait between live-state re-reads. The
// engine's bus is a fast path for local mutations; the poll additionally
// covers mutations made by other faces/processes (REST, CLI, MCP, another
// server) that cannot reach this process's bus.
const watchPoll = 250 * time.Millisecond

// defaultPriority is the priority an A2A-created task gets (2 = medium;
// the board's REST face applies the same default).
const defaultPriority = 2

// maxWatch bounds the caller-supplied watch deadline (LIA-466): the
// deadline is the CALLER's patience, not the board's — a watch that outlives
// a day of agent work has stopped expressing patience and is just a
// different feature. Larger values are clamped, not rejected: a clamped
// deadline still expresses the caller's bound, a rejection would punish a
// metadata typo.
const maxWatch = 24 * time.Hour

// Executor maps A2A requests onto board operations.
type Executor struct {
	core     *logic.Core
	db       *store.DB
	defBoard string
	defAgent string
	log      *slog.Logger
}

type actorKey struct{}

// NewExecutor builds the A2A executor. defaultBoard is used for messages
// that carry no board metadata, when it is set. defAgent is the host
// default actor for identity-less mutations ("" = the face identity).
func NewExecutor(core *logic.Core, db *store.DB, defaultBoard, defAgent string, log *slog.Logger) *Executor {
	return &Executor{core: core, db: db, defBoard: defaultBoard, defAgent: defAgent, log: log}
}

// actor resolves the board identity for one A2A mutation: the per-call
// identity the host auth layer attached to the request context (a
// per-agent token's locked owner, or X-Agent on the shared token) > the
// host default agent > the face identity, so the audit log can say who
// did what (LIA-165).
func (e *Executor) actor(ctx context.Context) string {
	if a := AgentFrom(ctx); a != "" {
		return a
	}
	if e.defAgent != "" {
		return e.defAgent
	}
	return boardActor
}

// Execute implements a2asrv.AgentExecutor. Every invocation runs in a
// dedicated goroutine; the returned sequence stays open until the board
// task is terminal, the board task disappears, or ctx is canceled.
func (e *Executor) Execute(ctx context.Context, execCtx *a2asrv.ExecutorContext) iter.Seq2[a2a.Event, error] {
	return func(yield func(a2a.Event, error) bool) {
		if execCtx.Message == nil {
			yield(nil, a2a.NewError(a2a.ErrInvalidParams, "message is required"))
			return
		}
		if execCtx.StoredTask != nil {
			e.followUp(ctx, execCtx, yield)
			return
		}
		e.createTask(ctx, execCtx, yield)
	}
}

// Cancel implements a2asrv.AgentExecutor: it moves the board task to the
// workflow's cancelled end status and yields the canceled status update.
func (e *Executor) Cancel(ctx context.Context, execCtx *a2asrv.ExecutorContext) iter.Seq2[a2a.Event, error] {
	return func(yield func(a2a.Event, error) bool) {
		row, err := store.GetA2ATask(ctx, e.db, string(execCtx.TaskID))
		if err != nil {
			yield(nil, a2aErr(err))
			return
		}
		if row == nil {
			yield(nil, a2a.NewError(a2a.ErrTaskNotFound, "task "+string(execCtx.TaskID)+" not found"))
			return
		}
		board, key := row.Board, row.TaskKey
		wf, t, ok := e.liveState(ctx, board, key)
		if !ok {
			yield(nil, a2a.NewError(a2a.ErrTaskNotFound, "board task "+key+" no longer exists"))
			return
		}
		switch mapState(wf, t) {
		case a2a.TaskStateCompleted, a2a.TaskStateCanceled:
			yield(nil, a2a.NewError(a2a.ErrTaskNotCancelable, "task "+key+" is already terminal"))
			return
		}
		cancelledKey, err := cancelledEnd(wf)
		if err != nil {
			yield(nil, a2aErr(err))
			return
		}
		if _, err := e.core.MoveTask(ctx, board, key, cancelledKey, "cancelled via A2A", nil, e.actor(ctx)); err != nil {
			yield(nil, a2aErr(err))
			return
		}
		yield(a2a.NewStatusUpdateEvent(execCtx, a2a.TaskStateCanceled, nil), nil)
	}
}

// createTask handles a new task: resolve the board, create the board task
// (stamped with the A2A id so both id spaces resolve), yield the initial
// Task, then watch the board.
func (e *Executor) createTask(ctx context.Context, execCtx *a2asrv.ExecutorContext, yield func(a2a.Event, error) bool) {
	board, err := e.resolveBoard(ctx, execCtx.Metadata)
	if err != nil {
		yield(nil, a2aErr(err))
		return
	}
	text := messageText(execCtx.Message)
	if text == "" {
		yield(nil, a2a.NewError(a2a.ErrInvalidParams, "message carries no text parts"))
		return
	}
	spec := model.TaskSpec{
		Title:       firstLine(text),
		Description: text,
		Priority:    defaultPriority,
		A2AID:       string(execCtx.TaskID),
	}
	t, err := e.core.CreateTask(ctx, board, spec, e.actor(ctx))
	if err != nil {
		yield(nil, a2aErr(err))
		return
	}
	contextID := execCtx.ContextID
	if contextID == "" {
		contextID = a2a.NewContextID()
	}
	now := time.Now().UTC()
	yield(&a2a.Task{
		ID:        execCtx.TaskID,
		ContextID: contextID,
		Status:    a2a.TaskStatus{State: a2a.TaskStateSubmitted, Timestamp: &now},
		History:   []*a2a.Message{execCtx.Message},
		Metadata:  map[string]any{metaBoard: board, metaTaskKey: t.Key},
	}, nil)
	e.watch(ctx, execCtx, board, t.Key, a2a.TaskStateSubmitted, watchDeadline(execCtx.Metadata), yield)
}

// followUp handles a message that references an existing task: the board
// task is NOT modified (A2A conversation history is A2A-side), the current
// board state is re-emitted, and the watch continues while the task is open.
func (e *Executor) followUp(ctx context.Context, execCtx *a2asrv.ExecutorContext, yield func(a2a.Event, error) bool) {
	row, err := store.GetA2ATask(ctx, e.db, string(execCtx.TaskID))
	if err != nil {
		yield(nil, a2aErr(err))
		return
	}
	if row == nil {
		yield(nil, a2a.NewError(a2a.ErrTaskNotFound, "task "+string(execCtx.TaskID)+" not found"))
		return
	}
	wf, t, ok := e.liveState(ctx, row.Board, row.TaskKey)
	if !ok {
		yield(nil, a2a.NewError(a2a.ErrTaskNotFound, "board task "+row.TaskKey+" no longer exists"))
		return
	}
	st := mapState(wf, t)
	yield(a2a.NewStatusUpdateEvent(execCtx, st, nil), nil)
	if st == a2a.TaskStateCompleted || st == a2a.TaskStateCanceled {
		return
	}
	e.watch(ctx, execCtx, row.Board, row.TaskKey, st, watchDeadline(execCtx.Metadata), yield)
}

// watch keeps the A2A task in sync with the board task until the task is
// terminal, the board task disappears, ctx is canceled, or — when the
// caller set a watch deadline (metaWatchDeadline, LIA-466) — the deadline
// passes first. The board is the law: each pass re-reads the live state and
// yields only on a mapped-state change, so events made on any face (REST,
// CLI, MCP, A2A) propagate. The deadline is A2A-face semantics, not engine
// law: the board task and its workflow are untouched either way.
//
// Outcomes when a deadline is set:
//   - the board task is terminal when the deadline passes, and that terminal
//     is observed on a pass after the deadline: the status update is yielded
//     with metadata[late]=true — a late outcome, distinguishable from an
//     on-time one, recorded but never silently consumed as a success;
//   - the board task is still open when the deadline passes: the watch ends
//     with an explicit timeout error naming the board task.
//
// No deadline (0) = today's watch-until-terminal behavior, byte-for-byte.
//
// Wake strategy: the engine's in-process bus is a fast path for mutations
// made by this process (it carries the durable event seq); the bounded wait
// additionally covers mutations made by other faces/processes that cannot
// reach this bus.
func (e *Executor) watch(ctx context.Context, execCtx *a2asrv.ExecutorContext, board, key string, lastState a2a.TaskState, deadline time.Duration, yield func(a2a.Event, error) bool) {
	var deadlineAt time.Time
	if deadline > 0 {
		deadlineAt = time.Now().UTC().Add(deadline)
	}
	baseline, err := store.LastSeq(ctx, e.db)
	if err != nil {
		e.log.Warn("a2a watch: read last seq", "err", err)
		baseline = 0
	}
	for {
		wctx, cancel := context.WithTimeout(ctx, watchPoll)
		advanced := e.core.Bus().Wait(wctx, baseline)
		cancel()
		if ctx.Err() != nil {
			return // interrupted: the board state stands, nothing to report
		}
		if advanced {
			if seq, err := store.LastSeq(ctx, e.db); err == nil {
				baseline = seq
			}
		}
		wf, t, ok := e.liveState(ctx, board, key)
		if !ok {
			return
		}
		st := mapState(wf, t)
		if st != lastState {
			ev := a2a.NewStatusUpdateEvent(execCtx, st, nil)
			// A terminal observed after the caller's deadline had already
			// passed is LATE (LIA-466): the outcome is real and is
			// surfaced, but it must not be indistinguishable from an
			// on-time success.
			if !deadlineAt.IsZero() && time.Now().UTC().After(deadlineAt) {
				ev.Metadata = map[string]any{metaLate: true}
			}
			if !yield(ev, nil) {
				return
			}
			lastState = st
		}
		if st == a2a.TaskStateCompleted || st == a2a.TaskStateCanceled {
			return
		}
		// The deadline passes while the board task is still open: the
		// watch ends with an explicit timeout outcome naming the task. The
		// board workflow is untouched — the task keeps its state there.
		if !deadlineAt.IsZero() && time.Now().UTC().After(deadlineAt) {
			yield(nil, a2a.NewError(a2a.ErrServerError,
				fmt.Sprintf("watch deadline of %s elapsed; board task %s is still open (the board workflow is untouched)", deadline, key)))
			return
		}
	}
}

// watchDeadline reads the caller's watch patience from the message
// metadata (LIA-466): a number of SECONDS (float64 from the JSON wire,
// int from an in-process Go caller), clamped to maxWatch. Absent or not a
// positive number = no deadline (today's behavior).
func watchDeadline(meta map[string]any) time.Duration {
	var secs float64
	switch v := meta[metaWatchDeadline].(type) {
	case float64:
		secs = v
	case int:
		secs = float64(v)
	default:
		return 0
	}
	if secs <= 0 {
		return 0
	}
	// Convert in float: a Duration cast of a float truncates (0.1s -> 0).
	if d := time.Duration(secs * float64(time.Second)); d < maxWatch {
		return d
	}
	return maxWatch
}

// liveState loads the board workflow and live task. ok=false when the board
// or task no longer exists (the board is the law; nothing to report).
func (e *Executor) liveState(ctx context.Context, board, key string) (*model.Workflow, *model.Task, bool) {
	b, err := e.core.GetBoard(ctx, board)
	if err != nil {
		return nil, nil, false
	}
	// A machine read: anonymous (no watermark, LIA-681).
	ts, err := e.core.GetTask(ctx, board, key, "")
	if err != nil {
		return nil, nil, false
	}
	return b.Workflow, ts.Task, true
}

// resolveBoard picks the target board: message metadata > server default >
// the sole board (a message must say where it lands; with several boards
// and no hint it is a client error).
func (e *Executor) resolveBoard(ctx context.Context, meta map[string]any) (string, error) {
	if b, ok := meta[metaBoard].(string); ok && b != "" {
		return b, nil
	}
	if e.defBoard != "" {
		return e.defBoard, nil
	}
	boards, err := e.core.ListBoards(ctx)
	if err != nil {
		return "", err
	}
	switch len(boards) {
	case 1:
		return boards[0].Key, nil
	case 0:
		return "", model.NotFound("board")
	default:
		return "", model.BadRequest("multiple boards exist; set metadata[" + metaBoard + "] to pick one")
	}
}

// messageText joins a message's text parts into the task's description.
func messageText(m *a2a.Message) string {
	var b strings.Builder
	for _, p := range m.Parts {
		if t := p.Text(); t != "" {
			if b.Len() > 0 {
				b.WriteByte('\n')
			}
			b.WriteString(t)
		}
	}
	return strings.TrimSpace(b.String())
}

// firstLine extracts the title: the first line of the text, trimmed and
// capped at 500 chars.
func firstLine(s string) string {
	if i := strings.IndexByte(s, '\n'); i >= 0 {
		s = s[:i]
	}
	s = strings.TrimSpace(s)
	if len(s) > 500 {
		s = s[:500]
	}
	return s
}

// cancelledEnd returns the end-role status that is NOT the primary end —
// the workflow's "cancelled" column (W1/W2: "cancelled"). The engine allows
// moves from any non-terminal status (including blocked) to a terminal
// status, so cancel never needs an unblock detour.
func cancelledEnd(wf *model.Workflow) (string, error) {
	primary, err := wf.PrimaryEnd()
	if err != nil {
		return "", err
	}
	for _, s := range wf.Statuses {
		if s.Role == model.RoleEnd && s.Key != primary.Key {
			return s.Key, nil
		}
	}
	return "", fmt.Errorf("workflow has no non-primary end status")
}
