// SPDX-License-Identifier: AGPL-3.0-only

package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/Greg-GB/liaisely/internal/model"
)

// AgentRow is the raw agents table row.
type AgentRow struct {
	Name         string
	Capabilities []string
	// Roles is the fixed-vocabulary workflow role set (LIA-441):
	// "developer" / "reviewer". Law, not configuration — the engine
	// enforces the reviewer qualification against it.
	Roles     []string
	FirstSeen time.Time
	LastSeen  time.Time
	// Kind is the principal class (LIA-282): "agent" (the worker default)
	// or "operator" (the human authority token).
	Kind string
	// Host and PID are the agent's own process registration (LIA-464):
	// the CLI's host name and PID, refreshed with the liveness traffic.
	// '' / 0 = unregistered (today's touch-based reading, byte-for-byte).
	Host string
	PID  int
}

// ErrBadAgentName is the named refusal for a name that breaks the
// name-shape law (roster hygiene, the engine level): a name with leading
// or trailing whitespace, or a quote character anywhere in it. A
// malformed name is a client bug (a stray shell quote, a padded
// argument), and it is refused at the single choke point every agent row
// passes through — UpsertAgent — instead of being registered to rot the
// roster (the "'owner" incident: a CLI quote landed in the name, the row
// read dead forever, and the roster showed the owner twice).
var ErrBadAgentName = errors.New("invalid agent name")

// ValidateAgentName is the name-shape law. A name is valid when it is
// non-empty (the caller's check) and free of:
//
//   - leading or trailing whitespace — the name is what tokens, headers,
//     and log lines carry; a padded name is a distinct string to every
//     reader, and the roster would show the two paddings as two rows;
//   - a quote character (single or double) anywhere — the classic
//     stray-delimiter artifact (a shell quote that leaked into the
//     value), and the shape that mangles hand-written SQL, JSON
//     snippets, and log greps.
//
// The interior of a name is unrestricted: spaces and other characters
// inside are legal ("my agent" is a fine name).
func ValidateAgentName(name string) error {
	if name != strings.TrimSpace(name) {
		return fmt.Errorf("%w: %q has leading or trailing whitespace", ErrBadAgentName, name)
	}
	if strings.ContainsAny(name, `'")`) {
		return fmt.Errorf("%w: %q contains a quote character", ErrBadAgentName, name)
	}
	return nil
}

// UpsertAgent registers (or refreshes) an agent's liveness. Every request
// carrying an identity calls this (P4): last_seen is the liveness signal.
// host/pid (LIA-464) ride the same traffic: an empty host or a zero pid
// leaves the stored registration untouched (a client that does not
// register is untouched; a client that registered once keeps its
// registration across unregistered requests, so a died process is
// still probed on its last known PID).
//
// The name-shape law is enforced here, at the choke point: a name that
// fails ValidateAgentName is refused (ErrBadAgentName, the offending
// name named) and no row is written — every registration path (the
// request touch, the mutation touch, the first real request of a paired
// token) lands in this function, so the law cannot be bypassed from a
// face.
func UpsertAgent(ctx context.Context, db Queryer, name, host string, pid int, now time.Time) error {
	if name == "" {
		return nil
	}
	if err := ValidateAgentName(name); err != nil {
		return err
	}
	_, err := db.ExecContext(ctx,
		`INSERT INTO agents (name, capabilities_json, first_seen, last_seen, host, pid)
		 VALUES (?, '[]', ?, ?, ?, ?)
		 ON CONFLICT(name) DO UPDATE SET
		   last_seen = excluded.last_seen,
		   host      = CASE WHEN excluded.host != '' THEN excluded.host ELSE agents.host END,
		   pid       = CASE WHEN excluded.pid  >  0 THEN excluded.pid  ELSE agents.pid  END`,
		name, nowText(now), nowText(now), host, pid)
	return err
}

// BoardAgentRow is one row of the per-board liveness table (M11, LIA-129):
// an agent's membership of a board, stamped by the last request the agent
// made to it. The board-scoped roster (who?board=) and the dispatcher's
// cross-board refusal read this table; the agents table stays server-wide
// configuration (capabilities, personal tokens, the global first/last seen).
type BoardAgentRow struct {
	Board     string
	Name      string
	LastTouch time.Time
}

// TouchAgentBoard stamps (or refreshes) the per-board touch for one
// (board, agent) pair: the liveness of the board-scoped roster. It is
// called from the engine's touchAgentTx (every board mutation, local mode)
// and from the server's request path (every authenticated request carrying
// a board). Idempotent with the global upsert — the two tables are the
// same fact at two scopes.
func TouchAgentBoard(ctx context.Context, db Queryer, board, name string, now time.Time) error {
	if board == "" || name == "" {
		return nil
	}
	_, err := db.ExecContext(ctx,
		`INSERT INTO board_agents (board, name, last_touch)
		 VALUES (?, ?, ?)
		 ON CONFLICT(board, name) DO UPDATE SET last_touch = excluded.last_touch`,
		board, name, nowText(now))
	return err
}

// ListBoardAgents returns one board's roster rows, most recently touched
// first (the board-scoped who's ordering, mirroring ListAgents).
func ListBoardAgents(ctx context.Context, db Queryer, board string) ([]*BoardAgentRow, error) {
	rows, err := db.QueryContext(ctx,
		`SELECT name, last_touch FROM board_agents WHERE board = ? ORDER BY last_touch DESC`, board)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*BoardAgentRow
	for rows.Next() {
		var r BoardAgentRow
		var last string
		r.Board = board
		if err := rows.Scan(&r.Name, &last); err != nil {
			return nil, err
		}
		if r.LastTouch, err = parseText(last); err != nil {
			return nil, err
		}
		out = append(out, &r)
	}
	return out, rows.Err()
}

// DeleteBoardAgents removes a board's per-board liveness rows (the board
// delete cascade — a deleted board keeps no roster).
func DeleteBoardAgents(ctx context.Context, tx *sql.Tx, board string) error {
	_, err := tx.ExecContext(ctx, `DELETE FROM board_agents WHERE board = ?`, board)
	return err
}

// ListAgents returns the roster, most recently seen first. Operator rows
// (LIA-282) are excluded: the operator is authority, not a worker — the
// roster is the liveness surface, and operators take no part in it.
func ListAgents(ctx context.Context, db Queryer) ([]*AgentRow, error) {
	rows, err := db.QueryContext(ctx,
		`SELECT name, capabilities_json, COALESCE(roles_json, '[]'), first_seen, last_seen, kind,
		        COALESCE(host, ''), COALESCE(pid, 0)
		   FROM agents WHERE kind = 'agent' ORDER BY last_seen DESC`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*AgentRow
	for rows.Next() {
		var a AgentRow
		var caps, roles string
		var first, last string
		if err := rows.Scan(&a.Name, &caps, &roles, &first, &last, &a.Kind, &a.Host, &a.PID); err != nil {
			return nil, err
		}
		a.Capabilities, err = decodeJSONStringSlice(caps)
		if err != nil {
			return nil, fmt.Errorf("agent %s capabilities: %w", a.Name, err)
		}
		a.Roles, err = decodeJSONStringSlice(roles)
		if err != nil {
			return nil, fmt.Errorf("agent %s roles: %w", a.Name, err)
		}
		a.FirstSeen, err = parseText(first)
		if err != nil {
			return nil, err
		}
		a.LastSeen, err = parseText(last)
		if err != nil {
			return nil, err
		}
		out = append(out, &a)
	}
	return out, rows.Err()
}

// SetAgentCapabilities updates an agent's capability set (plan M7 §4.1,
// D0). Capabilities are operator-registered configuration, NOT liveness:
//
//   - an existing row keeps its first_seen AND last_seen — the setter
//     must never make an idle agent look alive (or vice versa); routing
//     reads liveness from traffic, not from configuration writes
//   - a new row is seeded with last_seen at the epoch, so a
//     pre-registered agent appears in `who` as not-alive until its first
//     real request (first_seen records when it was registered)
//
// A single upsert statement: atomic on its own, no transaction needed.
func SetAgentCapabilities(ctx context.Context, db Queryer, name string, caps []string, now time.Time) error {
	capsJSON, err := encodeJSON(caps)
	if err != nil {
		return fmt.Errorf("encode capabilities: %w", err)
	}
	epoch := time.Unix(0, 0).UTC()
	_, err = db.ExecContext(ctx,
		`INSERT INTO agents (name, capabilities_json, first_seen, last_seen)
		 VALUES (?, ?, ?, ?)
		 ON CONFLICT(name) DO UPDATE SET capabilities_json = excluded.capabilities_json`,
		name, capsJSON, nowText(now), nowText(epoch))
	return err
}

// SetAgentRoles updates an agent's fixed-vocabulary role set (LIA-441).
// Same liveness law as SetAgentCapabilities: the setter never touches
// last_seen (configuration writes are not liveness), and a new row is
// seeded with last_seen at the epoch (pre-registered = not alive until
// its first real request). Vocabulary validation lives upstream
// (model.NormalizeRoles) — the store only writes.
func SetAgentRoles(ctx context.Context, db Queryer, name string, roles []string, now time.Time) error {
	rolesJSON, err := encodeJSON(roles)
	if err != nil {
		return fmt.Errorf("encode roles: %w", err)
	}
	epoch := time.Unix(0, 0).UTC()
	_, err = db.ExecContext(ctx,
		`INSERT INTO agents (name, capabilities_json, roles_json, first_seen, last_seen)
		 VALUES (?, '[]', ?, ?, ?)
		 ON CONFLICT(name) DO UPDATE SET roles_json = excluded.roles_json`,
		name, rolesJSON, nowText(now), nowText(epoch))
	return err
}

// GetAgent returns one agent row by name (nil, nil when absent).
func GetAgent(ctx context.Context, db Queryer, name string) (*AgentRow, error) {
	row := db.QueryRowContext(ctx,
		`SELECT name, capabilities_json, COALESCE(roles_json, '[]'), first_seen, last_seen, kind,
		        COALESCE(host, ''), COALESCE(pid, 0) FROM agents WHERE name = ?`, name)
	var a AgentRow
	var caps, roles string
	var first, last string
	if err := row.Scan(&a.Name, &caps, &roles, &first, &last, &a.Kind, &a.Host, &a.PID); err != nil {
		if err == sql.ErrNoRows {
			return nil, nil
		}
		return nil, err
	}
	if a.Kind == "" {
		a.Kind = string(model.AgentKindAgent)
	}
	var err error
	a.Capabilities, err = decodeJSONStringSlice(caps)
	if err != nil {
		return nil, fmt.Errorf("agent %s capabilities: %w", name, err)
	}
	a.Roles, err = decodeJSONStringSlice(roles)
	if err != nil {
		return nil, fmt.Errorf("agent %s roles: %w", name, err)
	}
	a.FirstSeen, err = parseText(first)
	if err != nil {
		return nil, err
	}
	a.LastSeen, err = parseText(last)
	return &a, err
}

// DeleteAgent removes an agent row (and its personal token, which lives in
// the same row; plan M7 §4.6, D5). It returns false when the agent was
// never registered. Callers own the refusal policy (alive agents, held
// tasks) — the store only deletes.
func DeleteAgent(ctx context.Context, db Queryer, name string) (bool, error) {
	res, err := db.ExecContext(ctx, `DELETE FROM agents WHERE name = ?`, name)
	if err != nil {
		return false, err
	}
	if _, err := db.ExecContext(ctx, `DELETE FROM board_agents WHERE name = ?`, name); err != nil {
		return false, err
	}
	n, _ := res.RowsAffected()
	return n > 0, nil
}

// HeldTask is one active claim in the delete-refusal check (plan M7 §4.6).
type HeldTask struct {
	Board string
	Task  string
}

// ActiveHeldTasks returns, across every board, the tasks whose claim is
// still live (unexpired) for the agent. This is the delete-refusal
// predicate (D5): a review-gated task keeps its claim while under review,
// so this covers in-progress AND review work.
func ActiveHeldTasks(ctx context.Context, db Queryer, agent string, now time.Time) ([]HeldTask, error) {
	rows, err := db.QueryContext(ctx,
		`SELECT board, key FROM tasks
		  WHERE assignee = ? AND claim_expires_at IS NOT NULL AND claim_expires_at > ?
		  ORDER BY board, id`, agent, nowText(now))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []HeldTask
	for rows.Next() {
		var h HeldTask
		if err := rows.Scan(&h.Board, &h.Task); err != nil {
			return nil, err
		}
		out = append(out, h)
	}
	return out, rows.Err()
}

// HeldTaskOf returns the active claimed task key of an agent, or nil.
// activeStatus is the board workflow's active-role key; the agent's task is
// on the resolved board (callers pass the board key). A row marked
// awaiting-merge (M12, LIA-218) is held regardless of the stored expiry:
// its representation renders the claim as expiring-never while the mark
// stands, so a heartbeat that lands after the stored expiry must still
// find the merge-wait row (and re-arm its stored expiry) rather than
// claim a new task beside it.
//
// The hold-INCLUSIVE view — the roster, the stats, and the review reflex
// ask "what is this agent tied to", and a merge-wait row is part of the
// answer. The CLAIM PRIMITIVE does not use this function: the slot
// law makes a merge-wait row board-owned (it occupies no claim
// slot), so the claim paths go through HeldClaimsOf and the claim
// transaction re-arms the merge-wait rows' stored expiry (the re-arm
// law, claim.go).
func HeldTaskOf(ctx context.Context, db Queryer, board, agent, activeStatus string, now time.Time) (string, error) {
	var key string
	err := db.QueryRowContext(ctx,
		`SELECT key FROM tasks WHERE board = ? AND assignee = ? AND status = ?
		  AND (claim_expires_at IS NULL OR claim_expires_at > ? OR awaiting_merge_since IS NOT NULL)
		  ORDER BY id LIMIT 1`,
		board, agent, activeStatus, nowText(now)).Scan(&key)
	if err == sql.ErrNoRows {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	return key, nil
}

// HeldClaimsOf returns the keys of an agent's SLOT-OCCUPYING holds: the
// active-status rows assigned to the agent that are NOT awaiting-merge
// (the slot law — a merge-wait row is board-owned: the
// reaper's exemption stands on the mark alone, so the row needs no
// heartbeat to stand and occupies no claim slot). Ordered by id, like
// HeldTaskOf. Expired claims are reaped before every call site's plan,
// so "assignee + active status + unmarked" IS the held set (the same
// assumption the cap check always made).
func HeldClaimsOf(ctx context.Context, db Queryer, board, agent, activeStatus string) ([]string, error) {
	rows, err := db.QueryContext(ctx,
		`SELECT key FROM tasks WHERE board = ? AND assignee = ? AND status = ?
		  AND awaiting_merge_since IS NULL
		  ORDER BY id`,
		board, agent, activeStatus)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var key string
		if err := rows.Scan(&key); err != nil {
			return nil, err
		}
		out = append(out, key)
	}
	return out, rows.Err()
}

// BlockedTaskOf returns the key of a blocked row assigned to the agent,
// or "" (the ops-convention human-wait row: the assignee is kept on the
// row with no live claim, so there is no expiry to check — unlike the
// active claim, a parked row outlives the claim TTL by design).
func BlockedTaskOf(ctx context.Context, db Queryer, board, agent, blockedStatus string) (string, error) {
	var key string
	err := db.QueryRowContext(ctx,
		`SELECT key FROM tasks WHERE board = ? AND assignee = ? AND status = ?
		  ORDER BY id LIMIT 1`,
		board, agent, blockedStatus).Scan(&key)
	if err == sql.ErrNoRows {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	return key, nil
}
