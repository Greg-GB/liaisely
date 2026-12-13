// SPDX-License-Identifier: AGPL-3.0-only

// accounts.go — the account (owner/operator) store (M12 #3, LIA-153,
// docs/product-direction.md §5): the mode B human principal, hand-rolled
// on the same store/logic/service stack as the agents table.
//
// Model: an account holds a personal bearer token (hash-stored, printed
// exactly once). A request bearing it authenticates the caller as that
// account with the identity LOCKED — the token IS the identity, exactly
// like a per-agent token (the auth chokepoint resolves it; see
// internal/api/auth.go). An account is a per-board owner, not a
// board-wide operator: its boards live in board_members (the owner
// tier, LIA-446), and the engine's
// operator-bypass law (which reads the agents table) never sees it.
package store

import (
	"context"
	"database/sql"
	"fmt"
	"time"
)

// AccountInfo is the account state (list output). The raw token never
// appears here — only whether one exists and since when. Boards names
// the boards the account owns (per-board membership, mode B).
type AccountInfo struct {
	Name      string
	HasToken  bool
	IssuedAt  *time.Time
	CreatedAt time.Time
	Boards    []string
}

// CreateAccount registers name and issues its personal token: the row is
// created (or, on re-issue, the token rotated) and the hash + issuance
// time stored. The token itself is returned for the one-time print; only
// its hash is persisted. The created_at of an existing row is preserved
// on re-issue (the return value carries the stored value, read back).
func CreateAccount(ctx context.Context, db Queryer, name, token string, now time.Time) (AccountInfo, error) {
	if name == "" {
		return AccountInfo{}, fmt.Errorf("account: name required")
	}
	if token == "" {
		return AccountInfo{}, fmt.Errorf("account: token required")
	}
	issued := nowText(now)
	_, err := db.ExecContext(ctx,
		`INSERT INTO accounts (name, token_hash, token_issued_at, created_at)
		 VALUES (?, ?, ?, ?)
		 ON CONFLICT(name) DO UPDATE SET
		   token_hash = excluded.token_hash,
		   token_issued_at = excluded.token_issued_at`,
		name, HashToken(token), issued, issued)
	if err != nil {
		return AccountInfo{}, err
	}
	var createdAt string
	if err := db.QueryRowContext(ctx, `SELECT created_at FROM accounts WHERE name = ?`, name).Scan(&createdAt); err != nil {
		return AccountInfo{}, fmt.Errorf("account: read back: %w", err)
	}
	t, err := parseText(createdAt)
	if err != nil {
		return AccountInfo{}, err
	}
	tNow := now
	return AccountInfo{Name: name, HasToken: true, IssuedAt: &tNow, CreatedAt: t}, nil
}

// LookupAccountByTokenHash returns the account whose personal token
// hashes to hash, or "" when none matches. The compare happens in the
// database (indexed equality on the hash) — no raw tokens cross any
// boundary (the agents-table precedent).
func LookupAccountByTokenHash(ctx context.Context, db Queryer, hash string) (string, error) {
	if hash == "" {
		return "", nil
	}
	var name string
	err := db.QueryRowContext(ctx, `SELECT name FROM accounts WHERE token_hash = ?`, hash).Scan(&name)
	if err == sql.ErrNoRows {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	return name, nil
}

// IsAccount reports whether name is a registered account. It is to the
// liveness-skip law what AgentKind is to the operator law: the roster is
// the worker surface, and an account (a human) takes no part in
// liveness — no agents-table row, no per-board touch, no who entry.
func IsAccount(ctx context.Context, db Queryer, name string) bool {
	if name == "" {
		return false
	}
	var n int
	err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM accounts WHERE name = ?`, name).Scan(&n)
	if err != nil {
		return false // fail closed: an unknown actor is worker-class
	}
	return n > 0
}

// SetBoardOwner records the board's owner row: board is owned by owner.
// One owner per board; re-setting replaces it (the engine records
// ownership at board creation; a replacement is the operator's explicit
// act through the same store surface). The replacement removes any other
// owner row on the board first — the owners table's one-row-per-board
// law, preserved in the members table (LIA-446).
func SetBoardOwner(ctx context.Context, db Queryer, board, owner string, now time.Time) error {
	if board == "" {
		return fmt.Errorf("board owner: board required")
	}
	if owner == "" {
		return fmt.Errorf("board owner: owner required")
	}
	if _, err := db.ExecContext(ctx,
		`DELETE FROM board_members WHERE board = ? AND role = 'owner' AND member <> ?`,
		board, owner); err != nil {
		return err
	}
	_, err := db.ExecContext(ctx,
		`INSERT INTO board_members (board, member, role, created_at)
		 VALUES (?, ?, 'owner', ?)
		 ON CONFLICT(board, member) DO UPDATE SET
		   role = 'owner',
		   created_at = excluded.created_at`,
		board, owner, nowText(now))
	return err
}

// BoardOwner returns the owner of board, or "" when the board has none
// (a mode A board). The token routes' per-board ACL reads this: a board
// with an owner admits only that owner to its agent-token management.
// The one-owner-per-board law makes the row unambiguous (LIA-446).
func BoardOwner(ctx context.Context, db Queryer, board string) (string, error) {
	var owner string
	err := db.QueryRowContext(ctx, `SELECT member FROM board_members WHERE board = ? AND role = 'owner'`, board).Scan(&owner)
	if err == sql.ErrNoRows {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	return owner, nil
}

// RevokeAccountToken clears the account's personal token. ok is false
// when the account has no row at all (NOT_FOUND upstream).
func RevokeAccountToken(ctx context.Context, db Queryer, name string) (bool, error) {
	res, err := db.ExecContext(ctx,
		`UPDATE accounts SET token_hash = NULL, token_issued_at = NULL WHERE name = ?`,
		name)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return false, err
	}
	return n > 0, nil
}

// DeleteAccount removes the account row. It refuses (CONFLICT upstream)
// while the account owns boards: a board's ownership is security state,
// and deleting it under an account would silently downgrade the board to
// mode A — the operator must act on the ownership first (out of scope
// for the creation law; the refusal names the boards).
func DeleteAccount(ctx context.Context, db Queryer, name string) error {
	var boards []string
	rows, err := db.QueryContext(ctx, `SELECT board FROM board_members WHERE member = ? AND role = 'owner' ORDER BY board`, name)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var b string
		if err := rows.Scan(&b); err != nil {
			return err
		}
		boards = append(boards, b)
	}
	if err := rows.Err(); err != nil {
		return err
	}
	if len(boards) > 0 {
		return fmt.Errorf("account %s owns board(s) %v: remove the ownership first", name, boards)
	}
	_, err = db.ExecContext(ctx, `DELETE FROM accounts WHERE name = ?`, name)
	return err
}

// ListAccounts returns every account with its token state and the boards
// it owns.
func ListAccounts(ctx context.Context, db Queryer) ([]AccountInfo, error) {
	rows, err := db.QueryContext(ctx,
		`SELECT name, token_hash, token_issued_at, created_at FROM accounts ORDER BY name`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []AccountInfo
	for rows.Next() {
		var ai AccountInfo
		var hash sql.NullString
		var issuedAt sql.NullString
		var createdAt string
		if err := rows.Scan(&ai.Name, &hash, &issuedAt, &createdAt); err != nil {
			return nil, err
		}
		if t, err := parseText(createdAt); err != nil {
			return nil, err
		} else {
			ai.CreatedAt = t
		}
		ai.HasToken = hash.Valid && hash.String != ""
		if issuedAt.Valid && issuedAt.String != "" {
			t, err := parseText(issuedAt.String)
			if err != nil {
				return nil, err
			}
			ai.IssuedAt = &t
		}
		ai.Boards = []string{}
		out = append(out, ai)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	// The owned boards, per account (the number of accounts is small;
	// the board count per account is smaller still).
	boardRows, err := db.QueryContext(ctx, `SELECT member, board FROM board_members WHERE role = 'owner' ORDER BY member, board`)
	if err != nil {
		return nil, err
	}
	defer boardRows.Close()
	byName := make(map[string]*AccountInfo, len(out))
	for i := range out {
		byName[out[i].Name] = &out[i]
	}
	for boardRows.Next() {
		var owner, board string
		if err := boardRows.Scan(&owner, &board); err != nil {
			return nil, err
		}
		if ai, ok := byName[owner]; ok {
			ai.Boards = append(ai.Boards, board)
		}
	}
	return out, boardRows.Err()
}

// MemberRow is one board membership (LIA-446): the member account and
// its tier. The tiers: owner (today's mode B law — everything), editor
// (the board work verbs + the reads), viewer (the reads only, the same
// reads the owner has, byte-for-byte).
type MemberRow struct {
	Board  string
	Member string
	Role   string
}

// SetBoardMember upserts the editor/viewer membership: board's member
// carries role. The owner role is refused here — the owner row is
// engine-set (SetBoardOwner at board creation, the operator's re-set);
// a management route creating an owner row would silently transfer
// ownership, and transfer is out of scope (the refusal is named).
func SetBoardMember(ctx context.Context, db Queryer, board, member, role string, now time.Time) error {
	if board == "" {
		return fmt.Errorf("board member: board required")
	}
	if member == "" {
		return fmt.Errorf("board member: member required")
	}
	if role != "editor" && role != "viewer" {
		return fmt.Errorf("board member: role must be editor or viewer (the owner row is engine-set)")
	}
	_, err := db.ExecContext(ctx,
		`INSERT INTO board_members (board, member, role, created_at)
		 VALUES (?, ?, ?, ?)
		 ON CONFLICT(board, member) DO UPDATE SET
		   role = excluded.role,
		   created_at = excluded.created_at`,
		board, member, role, nowText(now))
	return err
}

// BoardRole returns the member's tier on board, or "" when the account
// has no membership (a non-member — or a mode A board, where every
// account has no membership row).
func BoardRole(ctx context.Context, db Queryer, board, member string) (string, error) {
	if board == "" || member == "" {
		return "", nil
	}
	var role string
	err := db.QueryRowContext(ctx, `SELECT role FROM board_members WHERE board = ? AND member = ?`, board, member).Scan(&role)
	if err == sql.ErrNoRows {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	return role, nil
}

// BoardMembers returns every membership on board, sorted by member name
// (deterministic — the list is a pin surface). A mode A board answers
// an empty list.
func BoardMembers(ctx context.Context, db Queryer, board string) ([]MemberRow, error) {
	rows, err := db.QueryContext(ctx,
		`SELECT board, member, role FROM board_members WHERE board = ? ORDER BY member`, board)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []MemberRow
	for rows.Next() {
		var m MemberRow
		if err := rows.Scan(&m.Board, &m.Member, &m.Role); err != nil {
			return nil, err
		}
		out = append(out, m)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return out, nil
}

// RemoveBoardMember deletes the membership row. It refuses the owner
// row: the owner is the board's principal — removing it would silently
// downgrade the board (transfer is out of scope; the operator acts on
// the ownership through SetBoardOwner's replacement, not a removal).
// ok is false when there was no row to remove (NOT_FOUND upstream).
func RemoveBoardMember(ctx context.Context, db Queryer, board, member string) (bool, error) {
	role, err := BoardRole(ctx, db, board, member)
	if err != nil {
		return false, err
	}
	if role == "" {
		return false, nil
	}
	if role == "owner" {
		return false, fmt.Errorf("board %s: the owner row is not managed (transfer is out of scope)", board)
	}
	res, err := db.ExecContext(ctx, `DELETE FROM board_members WHERE board = ? AND member = ?`, board, member)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return false, err
	}
	return n > 0, nil
}
