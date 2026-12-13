// SPDX-License-Identifier: AGPL-3.0-only

// roster.go — the board's read-only token roster (M13, LIA-324): the
// union of the board's agents (per-board liveness, the held task — the
// WhoBoard law) and the token inventory (kind, has_token, issued_at).
// The page's roster view reads it beside the who box.
package logic

import (
	"context"
	"sort"
	"time"

	"github.com/Greg-GB/liaisely/internal/model"
	"github.com/Greg-GB/liaisely/internal/store"
)

// Roster returns the board's read-only roster (M13, LIA-324).
//
// The union law: (a) every agent with a token-inventory row (the agents
// table: kind, has_token, issued_at — the TokenInfo projection, never a
// token value or hash) and (b) every agent that touched the board
// (per-board liveness from the board_agents touch, the held task). A
// token holder that never touched the board appears with absent
// liveness (alive false, no last_seen) — the credential is the roster's
// point; an agent that touched the board without a token appears with
// has_token false. Liveness carries the claim law (M13, LIA-344): a held,
// unexpired claim on the board keeps the agent alive past the touch window
// — the WhoBoard predicate, so the page's who box and roster view agree.
//
// The WhoBoard ghost law carries over: a board_agents row whose global
// agent row has since been deleted is skipped — the roster lists agents,
// not ghosts. Operators (LIA-282) are listed (the inventory names the
// kind; the human authority's credential is roster-relevant) but take no
// liveness: the touch paths skip them, so alive is false and last_seen
// absent, as the data says.
//
// Unknown board = NOT_FOUND (the board-scoped read contract). Sorted by
// name: stable for the page.
func (c *Core) Roster(ctx context.Context, board string) ([]model.RosterItem, error) {
	b, wf, err := c.boardAndWorkflow(ctx, c.db, board)
	if err != nil {
		return nil, err
	}
	// The board's own stale window (boards.stale_window, seconds):
	// 0 = inherit the engine default (30 days) — the per-board override
	// pattern (input cap, retention, the automerge bounds), the same
	// reading as the board-scoped who, so the page's two views agree.
	staleWindow := DefaultStaleWindow
	if b.StaleWindow > 0 {
		staleWindow = time.Duration(b.StaleWindow) * time.Second
	}
	inventory, err := store.ListAgentTokens(ctx, c.db)
	if err != nil {
		return nil, model.Internalf("list tokens: %v", err)
	}
	touches, err := store.ListBoardAgents(ctx, c.db, board)
	if err != nil {
		return nil, model.Internalf("list board agents: %v", err)
	}

	byName := make(map[string]int, len(inventory))
	out := make([]model.RosterItem, 0, len(inventory)+len(touches))
	for _, ti := range inventory {
		item := model.RosterItem{
			Name:     ti.Agent,
			Kind:     ti.Kind,
			HasToken: ti.HasToken,
			IssuedAt: ti.IssuedAt,
		}
		// Roles are global configuration (the agents table): the
		// inventory item's qualification shows beside its credential.
		if g, err := store.GetAgent(ctx, c.db, ti.Agent); err == nil && g != nil && g.Kind != string(model.AgentKindOperator) {
			item.Roles = g.Roles
		}
		out = append(out, item)
		byName[ti.Agent] = len(out) - 1
	}

	activeStatus, hasActive := wf.ByRole(model.RoleActive)
	now := c.clock.Now()
	for _, r := range touches {
		g, err := store.GetAgent(ctx, c.db, r.Name)
		if err != nil {
			return nil, model.Internalf("load agent %s: %v", r.Name, err)
		}
		if g == nil {
			continue // deleted since its last touch
		}
		if g.Kind == string(model.AgentKindOperator) {
			// LIA-282: operators take no board liveness (the touch paths
			// skip them, so this row cannot exist; the kind filter is the
			// law, not the touch discipline — the WhoBoard posture). A
			// tokened operator is still listed via the inventory above
			// (has_token, alive false); a non-tokened one is not.
			continue
		}
		idx, ok := byName[r.Name]
		if !ok {
			idx = len(out)
			out = append(out, model.RosterItem{Name: r.Name, Kind: g.Kind})
			byName[r.Name] = idx
		}
		item := &out[idx]
		item.Roles = g.Roles
		ts := r.LastTouch
		item.Alive = now.Sub(ts) <= LivenessWindow
		item.Stale = now.Sub(ts) >= staleWindow
		item.LastSeen = &ts
		if hasActive {
			held, err := store.HeldTaskOf(ctx, c.db, board, r.Name, activeStatus.Key, now)
			if err != nil {
				return nil, model.Internalf("held task lookup: %v", err)
			}
			if held != "" {
				h := held
				item.HeldTask = &h
				// The claim law (M13, LIA-344): a held, unexpired claim on
				// this board is liveness — same predicate as WhoBoard, so
				// the page's who box and roster view never disagree.
				item.Alive = true
			}
		}
	}

	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out, nil
}
