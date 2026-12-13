// SPDX-License-Identifier: AGPL-3.0-only

// subtree.go — the subtree bulk move (LIA-251): one call applies a move
// to a task's whole subtree. The law is per-row: every row goes through
// the normal MoveTask path — its own transaction, its own task-moved
// event, the full workflow law (terminal is final, the note gate, the
// assignee invariant, the rollup reflex). Nothing here bypasses the
// engine: the bulk path only chooses the order and collects the results.
//
// Order is post-order (children before parent, depth-first in id order),
// so the rollup law holds per row: a parent is only moved after all its
// children have had their turn. A row the workflow refuses (terminal is
// final, a foreign claim in the way, the note gate) is recorded
// with its canonical code and message, and the run continues — the
// report carries the succeeded vs refused split. No batch event kind:
// the audit log reconstructs as N ordinary task-moved events, one per
// row that moved.
package logic

import (
	"context"
	"errors"

	"github.com/Greg-GB/liaisely/internal/model"
	"github.com/Greg-GB/liaisely/internal/store"
)

// SubtreeMove moves the subtree rooted at rootKey (the root plus every
// descendant) to status, row by row, children before parent. The root
// must exist (NOT_FOUND otherwise). Per row: the from-status is re-read
// just before the move (a reflex may have moved the row between the
// subtree snapshot and its turn — the rollup is the instance), then the
// row rides MoveTask with no version precondition. Refusals are data:
// they are collected, not propagated — the row's own engine error (code
// + message) is what the report carries.
func (c *Core) SubtreeMove(ctx context.Context, board, rootKey, to, note, actor string) (*model.SubtreeMoveReport, error) {
	// The note bound (M13, LIA-318, per-board LIA-339): every row would
	// ride MoveTask's own cap, but the entry refuses before the walk
	// starts.
	capBytes, err := c.inputCapBytes(ctx, board)
	if err != nil {
		return nil, err
	}
	if err := checkInputLen("note", note, capBytes); err != nil {
		return nil, err
	}
	root, err := store.GetTaskByBoardKey(ctx, c.db, board, rootKey)
	if err != nil {
		return nil, model.Internalf("load root: %v", err)
	}
	if root == nil {
		return nil, taskNotFound(board, rootKey)
	}

	// Post-order collection: a row is listed only after every
	// descendant. The visited set breaks a corrupted parent chain
	// (parent_id is data, not a law — a cycle must not loop the walk,
	// and a shared child is listed once, not twice).
	var (
		order   []*store.TaskRow
		byID    = map[int64]*store.TaskRow{root.ID: root}
		visited = map[int64]bool{root.ID: true}
	)
	var collect func(id int64) error
	collect = func(id int64) error {
		kids, err := store.ChildrenOf(ctx, c.db, id)
		if err != nil {
			return model.Internalf("load children: %v", err)
		}
		for _, k := range kids {
			if visited[k.ID] {
				continue
			}
			visited[k.ID] = true
			byID[k.ID] = k
			if err := collect(k.ID); err != nil {
				return err
			}
		}
		order = append(order, byID[id])
		return nil
	}
	if err := collect(root.ID); err != nil {
		return nil, err
	}

	rep := &model.SubtreeMoveReport{
		Board: board,
		Root:  rootKey,
		To:    to,
		Rows:  make([]model.SubtreeRowResult, 0, len(order)),
	}
	for _, r := range order {
		cur, err := store.GetTaskByBoardKey(ctx, c.db, board, r.Key)
		if err != nil {
			return nil, model.Internalf("load %s: %v", r.Key, err)
		}
		from := ""
		if cur != nil {
			from = cur.Status
		}
		_, err = c.MoveTask(ctx, board, r.Key, to, note, nil, actor)
		res := model.SubtreeRowResult{Key: r.Key, From: from}
		if err != nil {
			var ce *model.Error
			if errors.As(err, &ce) {
				res.Code, res.Message = ce.Code, ce.Message
			} else {
				res.Code, res.Message = model.CodeInternal, err.Error()
			}
			rep.Refused++
		} else {
			res.OK = true
			rep.Succeeded++
		}
		rep.Rows = append(rep.Rows, res)
	}
	return rep, nil
}
