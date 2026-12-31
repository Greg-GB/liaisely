// SPDX-License-Identifier: AGPL-3.0-only

// union.go — the cross-board reads (M13, LIA-347): the task list union
// (the board wildcard "*") and the merged stats view.
//
// The reachability law is the mode B ownership law (M12 #3, LIA-153):
// a board WITHOUT an owner is reachable by any caller; a board WITH
// owner O is reachable by O alone. The caller is the authenticated
// identity (a locked token's owner; the shared token's X-Agent; the
// local CLI's --agent). A board the caller cannot reach is absent from
// the union and named in its Skipped field — a locked-out board is
// visible, not silent. No new auth: the law reuses the existing
// per-board ownership rows (store.BoardOwner); it does not restrict the
// per-board read faces, only the union's membership.
package logic

import (
	"context"
	"sort"
	"strconv"

	"github.com/Greg-GB/liaisely/internal/model"
	"github.com/Greg-GB/liaisely/internal/store"
)

// reachableBoards splits the server's boards by the caller's reach
// (M13, LIA-347, the tiers extended LIA-446): a board without any
// member row is reachable by any caller; a board WITH members is
// reachable by its members (any tier — owner, editor, viewer). Input
// order is preserved for the reachable boards; skipped is sorted.
func (c *Core) reachableBoards(ctx context.Context, boards []*store.BoardRow, caller string) ([]*store.BoardRow, []string, error) {
	reachable := make([]*store.BoardRow, 0, len(boards))
	var skipped []string
	for _, br := range boards {
		owner, err := store.BoardOwner(ctx, c.db, br.Key)
		if err != nil {
			return nil, nil, model.Internalf("board owner %s: %v", br.Key, err)
		}
		if owner != "" && owner != caller {
			// The tiers (LIA-446): a member of any tier is reachable;
			// a non-member is skipped.
			role, err := store.BoardRole(ctx, c.db, br.Key, caller)
			if err != nil {
				return nil, nil, model.Internalf("board role %s: %v", br.Key, err)
			}
			if role == "" {
				skipped = append(skipped, br.Key)
				continue
			}
		}
		reachable = append(reachable, br)
	}
	sort.Strings(skipped)
	return reachable, skipped, nil
}

// ListTasksUnion is the cross-board task list (M13, LIA-347): the union
// of the board's list face (the same filters, the same per-board order)
// over every board the caller can reach, board-key ascending (stability:
// a re-read of the same state returns the same union), with one offset
// cursor across the concatenation (the per-board cursor law: an offset
// into the ordered snapshot, next_cursor when more remain). Every item
// carries its board key (taskToModel); Skipped names the boards the
// caller cannot reach, sorted. limit clamps like the per-board list.
func (c *Core) ListTasksUnion(ctx context.Context, caller string, f model.TaskFilter, limit, cursor int) (*model.TaskUnion, error) {
	if limit <= 0 {
		limit = DefaultListLimit
	}
	if limit > MaxListLimit {
		limit = MaxListLimit
	}
	boards, err := store.ListBoards(ctx, c.db)
	if err != nil {
		return nil, model.Internalf("list boards: %v", err)
	}
	// Board-key ascending: the union's stable order (the per-board order
	// lives inside each board's snapshot).
	sort.Slice(boards, func(i, j int) bool { return boards[i].Key < boards[j].Key })
	reachable, skipped, err := c.reachableBoards(ctx, boards, caller)
	if err != nil {
		return nil, err
	}
	// Concatenate the per-board snapshots (the same filtered + ordered
	// law as the per-board list face, one query per board).
	var all []*store.TaskRow
	for _, br := range reachable {
		fb := f
		if f.OpenOnly {
			// The open-only default (LIA-1270), per board: each board's
			// end-role set comes from its OWN workflow.
			terminal, err := c.terminalStatuses(ctx, br.Key)
			if err != nil {
				return nil, model.Internalf("list %s: %v", br.Key, err)
			}
			fb.StatusNotIn = appendStatusNotIn(f.StatusNotIn, terminal, f.Status)
		}
		rows, err := store.ListSnapshot(ctx, c.db, br.Key, fb)
		if err != nil {
			return nil, model.Internalf("list %s: %v", br.Key, err)
		}
		all = append(all, rows...)
	}
	total := len(all)
	if cursor > total {
		cursor = total
	}
	end := cursor + limit
	if end > total {
		end = total
	}
	out := all[cursor:end]
	next := 0
	if end < total {
		next = end
	}
	// The per-board list face fills each row's blocker keys before the
	// row -> model conversion; the union must be byte-for-byte the same
	// items, so it runs the same step (the snapshot is materialized, so
	// the nested pool lookups cannot self-deadlock).
	for _, r := range out {
		if err := store.FillBlockers(ctx, c.db, r); err != nil {
			return nil, model.Internalf("blockers %s: %v", r.Key, err)
		}
	}
	items := make([]model.Task, 0, len(out))
	for _, r := range out {
		m, err := c.taskToModel(ctx, c.db, r)
		if err != nil {
			return nil, err
		}
		items = append(items, *m)
	}
	union := &model.TaskUnion{Items: items}
	if next > 0 {
		n := strconv.Itoa(next)
		union.NextCursor = &n
	}
	if len(skipped) > 0 {
		union.Skipped = skipped
	}
	return union, nil
}
