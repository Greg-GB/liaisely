// SPDX-License-Identifier: AGPL-3.0-only

// accounts_test.go — the mode B store pins (M12 #3, LIA-153,
// docs/product-direction.md §5): the account token cycle (mint, hash
// lookup, re-issue, revoke), the per-board ownership rows, and the
// delete refusal while an account owns boards.
package store

import (
	"context"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func openAccountsDB(t *testing.T) *DB {
	t.Helper()
	db, err := Open(filepath.Join(t.TempDir(), "accounts.db"))
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	t.Cleanup(func() { db.Close() })
	return db
}

func TestAccountTokenCycle(t *testing.T) {
	ctx := context.Background()
	db := openAccountsDB(t)
	now := time.Date(2026, 11, 16, 12, 0, 0, 0, time.UTC)

	tok1, err := MintToken()
	if err != nil {
		t.Fatalf("mint: %v", err)
	}
	info, err := CreateAccount(ctx, db, "alice", tok1, now)
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	if info.Name != "alice" || !info.HasToken || info.IssuedAt == nil || !info.IssuedAt.Equal(now) || !info.CreatedAt.Equal(now) {
		t.Fatalf("create result = %+v", info)
	}

	// Hash lookup: the token IS the identity; an unknown hash yields "".
	if got, err := LookupAccountByTokenHash(ctx, db, HashToken(tok1)); err != nil || got != "alice" {
		t.Fatalf("lookup by token = %q, %v, want alice", got, err)
	}
	if got, err := LookupAccountByTokenHash(ctx, db, HashToken("lia_"+strings.Repeat("0", 64))); err != nil || got != "" {
		t.Fatalf("lookup unknown hash = %q, %v, want empty", got, err)
	}
	if got, err := LookupAccountByTokenHash(ctx, db, ""); err != nil || got != "" {
		t.Fatalf("lookup empty hash = %q, %v, want empty", got, err)
	}
	// IsAccount: a registered account is account-class; an unknown or
	// empty name is not (fail-closed, like the operator law).
	if !IsAccount(ctx, db, "alice") || IsAccount(ctx, db, "nobody") || IsAccount(ctx, db, "") {
		t.Fatal("IsAccount: want alice true, nobody/empty false")
	}

	// Re-issue: the new token works, the old one stops, and the
	// created_at of the row is preserved.
	tok2, err := MintToken()
	if err != nil {
		t.Fatalf("mint 2: %v", err)
	}
	info2, err := CreateAccount(ctx, db, "alice", tok2, now.Add(time.Hour))
	if err != nil {
		t.Fatalf("re-issue: %v", err)
	}
	if !info2.CreatedAt.Equal(now) {
		t.Fatalf("re-issue keeps created_at %v, got %v", now, info2.CreatedAt)
	}
	if got, _ := LookupAccountByTokenHash(ctx, db, HashToken(tok1)); got != "" {
		t.Fatalf("old token still valid after re-issue: %q", got)
	}
	if got, _ := LookupAccountByTokenHash(ctx, db, HashToken(tok2)); got != "alice" {
		t.Fatalf("new token lookup = %q, want alice", got)
	}

	// Revoke: the token stops working, the row survives with
	// has_token false.
	ok, err := RevokeAccountToken(ctx, db, "alice")
	if err != nil || !ok {
		t.Fatalf("revoke = %v, %v, want true", ok, err)
	}
	if got, _ := LookupAccountByTokenHash(ctx, db, HashToken(tok2)); got != "" {
		t.Fatalf("token valid after revoke: %q", got)
	}
	if !IsAccount(ctx, db, "alice") {
		t.Fatal("revoke keeps the account row")
	}
	rows, err := ListAccounts(ctx, db)
	if err != nil || len(rows) != 1 || rows[0].Name != "alice" || rows[0].HasToken || rows[0].IssuedAt != nil || len(rows[0].Boards) != 0 {
		t.Fatalf("list after revoke = %+v, %v", rows, err)
	}
	// Revoking an unknown account: false, no error.
	if ok, err := RevokeAccountToken(ctx, db, "nobody"); err != nil || ok {
		t.Fatalf("revoke unknown = %v, %v, want false/nil", ok, err)
	}

	// Delete: refused while the account owns boards (ownership is
	// security state, the refusal names the boards); allowed once the
	// ownership is gone.
	if err := SetBoardOwner(ctx, db, "b1", "alice", now); err != nil {
		t.Fatalf("set owner: %v", err)
	}
	if err := DeleteAccount(ctx, db, "alice"); err == nil || !strings.Contains(err.Error(), "owns board(s)") || !strings.Contains(err.Error(), "b1") {
		t.Fatalf("delete while owned must refuse naming the board, got %v", err)
	}
	if err := SetBoardOwner(ctx, db, "b1", "bob", now); err != nil {
		t.Fatalf("transfer owner: %v", err)
	}
	if err := DeleteAccount(ctx, db, "alice"); err != nil {
		t.Fatalf("delete after transfer: %v", err)
	}
	// Deleting a missing row is a no-op.
	if err := DeleteAccount(ctx, db, "alice"); err != nil {
		t.Fatalf("delete missing row must be a no-op: %v", err)
	}
}

func TestAccountBoardOwnership(t *testing.T) {
	ctx := context.Background()
	db := openAccountsDB(t)
	now := time.Date(2026, 11, 16, 12, 0, 0, 0, time.UTC)

	if owner, err := BoardOwner(ctx, db, "b1"); err != nil || owner != "" {
		t.Fatalf("owner of unknown board = %q, %v, want empty", owner, err)
	}
	if err := SetBoardOwner(ctx, db, "b1", "alice", now); err != nil {
		t.Fatalf("set: %v", err)
	}
	if owner, _ := BoardOwner(ctx, db, "b1"); owner != "alice" {
		t.Fatalf("owner = %q, want alice", owner)
	}
	// Re-setting replaces (the operator's explicit act through the same
	// store surface).
	if err := SetBoardOwner(ctx, db, "b1", "bob", now); err != nil {
		t.Fatalf("replace: %v", err)
	}
	if owner, _ := BoardOwner(ctx, db, "b1"); owner != "bob" {
		t.Fatalf("owner after replace = %q, want bob", owner)
	}
	if err := SetBoardOwner(ctx, db, "", "alice", now); err == nil {
		t.Fatal("set with an empty board must fail")
	}
	if err := SetBoardOwner(ctx, db, "b1", "", now); err == nil {
		t.Fatal("set with an empty owner to empty owner must fail")
	}
}

func TestListAccountsWithBoards(t *testing.T) {
	ctx := context.Background()
	db := openAccountsDB(t)
	now := time.Date(2026, 11, 16, 12, 0, 0, 0, time.UTC)
	for _, name := range []string{"alice", "bob", "carol"} {
		tok, err := MintToken()
		if err != nil {
			t.Fatalf("mint %s: %v", name, err)
		}
		if _, err := CreateAccount(ctx, db, name, tok, now); err != nil {
			t.Fatalf("create %s: %v", name, err)
		}
	}
	if err := SetBoardOwner(ctx, db, "zeta", "alice", now); err != nil {
		t.Fatalf("set zeta: %v", err)
	}
	if err := SetBoardOwner(ctx, db, "alpha", "alice", now); err != nil {
		t.Fatalf("set alpha: %v", err)
	}
	if err := SetBoardOwner(ctx, db, "mid", "bob", now); err != nil {
		t.Fatalf("set mid: %v", err)
	}
	rows, err := ListAccounts(ctx, db)
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	byName := map[string]AccountInfo{}
	for _, r := range rows {
		byName[r.Name] = r
	}
	if len(rows) != 3 {
		t.Fatalf("list = %d rows, want 3", len(rows))
	}
	// Sorted by name; an account's boards sorted; no boards = an empty
	// slice (the JSON is [] not null).
	if rows[0].Name != "alice" || rows[1].Name != "bob" || rows[2].Name != "carol" {
		t.Fatalf("list not sorted by name: %+v", rows)
	}
	if a := byName["alice"]; len(a.Boards) != 2 || a.Boards[0] != "alpha" || a.Boards[1] != "zeta" {
		t.Fatalf("alice boards = %v, want [alpha zeta]", a.Boards)
	}
	if b := byName["bob"]; len(b.Boards) != 1 || b.Boards[0] != "mid" {
		t.Fatalf("bob boards = %v, want [mid]", b.Boards)
	}
	if c := byName["carol"]; c.Boards == nil || len(c.Boards) != 0 {
		t.Fatalf("carol boards = %v, want an empty slice", c.Boards)
	}
}
