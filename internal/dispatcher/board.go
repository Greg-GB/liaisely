// SPDX-License-Identifier: AGPL-3.0-only

//go:build dispatch

// Package dispatcher is the M6 component P9: a fast, disciplined consumer
// of the board event log that turns board state into agent attention
// (plan M6 §4.1). It runs as its own process (`liaisely dispatch`) and
// degrades the system to pure-pull MVP behavior when it is down — push is
// an attention signal, never an assignment (plan M6 §7).
//
// The dispatcher is a pure client of the public REST surface. It never
// touches the engine, the board database, or another agent's identity; it
// acts only as its own named identity (Identity) and only with the verbs a
// well-behaved agent has: watch events, read state, post mention comments.
package dispatcher

import (
	"context"
	"time"

	"github.com/Greg-GB/liaisely/internal/api"
	"github.com/Greg-GB/liaisely/internal/model"
)

// Board is the REST surface the dispatcher consumes — a deliberately
// narrow subset of service.Service. The narrowness IS the invariant
// (plan M6 §7.1): the interface has no Claim, no Move, no Approve, so the
// dispatcher cannot assign work even in principle.
type Board interface {
	// Who returns the agent roster with liveness (the R2–R4 target set).
	Who(ctx context.Context) ([]model.Agent, error)
	// WhoBoard returns ONE board's roster (M11): the agents that
	// have touched it, liveness from the per-board touch. R4's target set
	// is its board's live agents — a wake on board A never routes to an
	// agent that is not alive on A (the cross-board refusal).
	WhoBoard(ctx context.Context, board string) ([]model.Agent, error)
	// ListBoards lists boards (the "*" scope).
	ListBoards(ctx context.Context) ([]model.Board, error)
	// GetBoard returns a board with its workflow (roles, per board).
	GetBoard(ctx context.Context, key string) (*model.Board, error)
	// WaitEvents long-polls one board's events after since.
	WaitEvents(ctx context.Context, board string, since int64, timeout time.Duration) (*model.EventsPage, error)
	// WaitEventsAll long-polls the global event stream after since.
	WaitEventsAll(ctx context.Context, since int64, timeout time.Duration) (*model.EventsPage, error)
	// ListTasks lists a board's tasks, filtered (aging-rule scans).
	ListTasks(ctx context.Context, board string, f model.TaskFilter, limit, cursor int) (*model.Page[model.Task], error)
	// GetTask returns one task (R1's reviewer lookup). The named actor
	// rides the X-Agent header (the read-seen watermark stamps
	// server-side from the resolved identity).
	GetTask(ctx context.Context, board, key, actor string) (*model.TaskState, error)
	// ListComments lists a task's comments (R5 reply detection).
	ListComments(ctx context.Context, board, key string, limit, cursor int) (*model.Page[model.Comment], error)
	// AddComment posts a comment (the layer-1 mention; at = the target).
	AddComment(ctx context.Context, board, key, body, at, actor string) (*model.Comment, error)
}

// Compile-time proof the REST client satisfies the (narrow) contract.
var _ Board = (*api.Remote)(nil)

// Identity is the dispatcher's board identity: its name in `who`, the
// author of its comments, and the actor of its events. It is excluded from
// every target list (the dispatcher never pings itself).
const Identity = "dispatcher"

// scopeKey is the cursors-table key for the configured scope: the board
// key, or "*" for the global stream.
func scopeKey(board string) string {
	if board == "*" {
		return "*"
	}
	return board
}
