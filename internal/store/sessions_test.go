// SPDX-License-Identifier: AGPL-3.0-only

// sessions_test.go — the LIA-421 store pins for the session store
// (sessions.go, LIA-401): the mint shape, the create law (subject
// required, kind is engine law, only the hash + prefix are stored), the
// lookup (never returns the secret, expired rows still surface for the
// caller to prune), touch, revoke, and the listing's subject scoping.
package store_test

import (
	"context"
	"encoding/base64"
	"strings"
	"testing"
	"time"

	"github.com/Greg-GB/liaisely/internal/store"
)

// TestMintSessionID — the shape law: "sess_" + 32 base64url characters
// (24 random bytes), and mints never collide.
func TestMintSessionID(t *testing.T) {
	id, err := store.MintSessionID()
	if err != nil {
		t.Fatalf("mint: %v", err)
	}
	if !strings.HasPrefix(id, store.SessionIDPrefix) {
		t.Fatalf("mint = %q, want the %q prefix", id, store.SessionIDPrefix)
	}
	randomPart := strings.TrimPrefix(id, store.SessionIDPrefix)
	if _, err := base64.RawURLEncoding.DecodeString(randomPart); err != nil {
		t.Fatalf("random part %q is not base64url: %v", randomPart, err)
	}
	if len(randomPart) != 32 {
		t.Fatalf("random part = %d chars, want 32 (24 bytes)", len(randomPart))
	}
	seen := map[string]bool{id: true}
	for i := 0; i < 1000; i++ {
		n, err := store.MintSessionID()
		if err != nil {
			t.Fatalf("mint %d: %v", i, err)
		}
		if seen[n] {
			t.Fatalf("mint %d collided with an earlier mint", i)
		}
		seen[n] = true
	}
}

// TestCreateSession — the create law: an empty subject is refused, the
// kind is a closed set, and the stored row carries the hash and the 13
// character prefix — never the id.
func TestCreateSession(t *testing.T) {
	ctx := context.Background()
	db, err := store.Open(t.TempDir() + "/sess.db")
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	now := time.Now().UTC()

	if _, err := store.CreateSession(ctx, db, "", "agent", now); err == nil {
		t.Fatalf("create with an empty subject must fail")
	}
	for _, bad := range []string{"admin", "human", ""} {
		if _, err := store.CreateSession(ctx, db, "somebody", bad, now); err == nil {
			t.Fatalf("create with kind %q must fail (the kind is engine law)", bad)
		}
	}
	s, err := store.CreateSession(ctx, db, "hermes", "agent", now)
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	if !strings.HasPrefix(s.ID, store.SessionIDPrefix) {
		t.Fatalf("created id = %q, want the sess_ prefix", s.ID)
	}
	if len(s.IDPrefix) != 13 {
		t.Fatalf("id prefix = %d chars (%q), want 13", len(s.IDPrefix), s.IDPrefix)
	}
	if !strings.HasPrefix(s.ID, s.IDPrefix) {
		t.Fatalf("id %q does not start with its prefix %q", s.ID, s.IDPrefix)
	}
	if s.IDHash == "" || s.IDHash == s.ID {
		t.Fatalf("id hash = %q: must be stored, and must not be the id itself", s.IDHash)
	}
	if s.ExpiresAt.Sub(s.CreatedAt) != store.SessionTTL {
		t.Fatalf("ttl = %v, want %v (30 days)", s.ExpiresAt.Sub(s.CreatedAt), store.SessionTTL)
	}
	// The secret is not stored: no row may carry the full id.
	var stored string
	if err := db.QueryRowContext(ctx,
		`SELECT id_prefix FROM sessions WHERE id_hash = ?`, s.IDHash).Scan(&stored); err != nil {
		t.Fatalf("stored lookup: %v", err)
	}
	if stored == s.ID || strings.Contains(stored, strings.TrimPrefix(s.ID, store.SessionIDPrefix)) {
		t.Fatalf("the stored prefix %q exposes the full secret", stored)
	}
}

// TestLookupSession — an empty hash and an unknown hash both return
// (nil, nil); a match returns the row WITHOUT the id (the secret is
// gone); the row is returned even when expired (the caller decides).
func TestLookupSession(t *testing.T) {
	ctx := context.Background()
	db, err := store.Open(t.TempDir() + "/sesslk.db")
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	now := time.Now().UTC()
	s, err := store.CreateSession(ctx, db, "hermes", "agent", now)
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	if got, err := store.LookupSession(ctx, db, ""); err != nil || got != nil {
		t.Fatalf("empty hash = (%v, %v), want (nil, nil)", got, err)
	}
	if got, err := store.LookupSession(ctx, db, "no-such-hash"); err != nil || got != nil {
		t.Fatalf("unknown hash = (%v, %v), want (nil, nil)", got, err)
	}
	got, err := store.LookupSession(ctx, db, s.IDHash)
	if err != nil {
		t.Fatalf("lookup: %v", err)
	}
	if got == nil {
		t.Fatalf("lookup of a created session returned nil")
	}
	if got.ID != "" {
		t.Fatalf("lookup returned the secret id %q: the lookup must never surface it", got.ID)
	}
	if got.IDHash != s.IDHash || got.Subject != "hermes" || got.Kind != "agent" {
		t.Fatalf("lookup row mismatch: %+v", got)
	}
	// An expired row still surfaces (the prune rides the refusal).
	if _, err := db.ExecContext(ctx, `UPDATE sessions SET expires_at = ? WHERE id_hash = ?`,
		now.Add(-time.Hour).Format(time.RFC3339Nano), s.IDHash); err != nil {
		t.Fatalf("expire: %v", err)
	}
	exp, err := store.LookupSession(ctx, db, s.IDHash)
	if err != nil {
		t.Fatalf("lookup expired: %v", err)
	}
	if exp == nil || !exp.ExpiresAt.Before(now) {
		t.Fatalf("expired session must still be returned for the caller to prune: %+v", exp)
	}
}

// TestTouchSessionAndDelete — the touch is best-effort (a miss is a
// no-op); the revoke returns ok only when a row existed, and is
// idempotent in effect.
func TestTouchSessionAndDelete(t *testing.T) {
	ctx := context.Background()
	db, err := store.Open(t.TempDir() + "/sessdel.db")
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	now := time.Now().UTC()
	s, err := store.CreateSession(ctx, db, "hermes", "agent", now)
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	if err := store.TouchSession(ctx, db, "", now); err != nil {
		t.Fatalf("touch empty hash must be a no-op: %v", err)
	}
	later := now.Add(time.Minute)
	if err := store.TouchSession(ctx, db, s.IDHash, later); err != nil {
		t.Fatalf("touch: %v", err)
	}
	got, err := store.LookupSession(ctx, db, s.IDHash)
	if err != nil {
		t.Fatalf("lookup: %v", err)
	}
	if got.LastUsedAt != later {
		t.Fatalf("last used = %v, want %v", got.LastUsedAt, later)
	}
	// A touch on a gone row is a no-op, not an error.
	if ok, err := store.DeleteSession(ctx, db, s.IDHash); err != nil || !ok {
		t.Fatalf("first delete = (%v, %v), want (true, nil)", ok, err)
	}
	if err := store.TouchSession(ctx, db, s.IDHash, later); err != nil {
		t.Fatalf("touch gone row must be a no-op: %v", err)
	}
	if ok, err := store.DeleteSession(ctx, db, s.IDHash); err != nil || ok {
		t.Fatalf("second delete = (%v, %v), want (false, nil) (idempotent in effect)", ok, err)
	}
}

// TestListSessions — the listing is created-order, the rows carry only
// the prefix, and the subject scoping: "" is the operator/shared view
// (ALL), a subject sees only its own.
func TestListSessions(t *testing.T) {
	ctx := context.Background()
	db, err := store.Open(t.TempDir() + "/sessls.db")
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	now := time.Now().UTC()
	s1, _ := store.CreateSession(ctx, db, "hermes", "agent", now)
	s2, _ := store.CreateSession(ctx, db, "opencode", "agent", now.Add(time.Minute))
	s3, _ := store.CreateSession(ctx, db, "shared", "shared", now.Add(2*time.Minute))

	all, err := store.ListSessions(ctx, db, "")
	if err != nil {
		t.Fatalf("list all: %v", err)
	}
	if len(all) != 3 {
		t.Fatalf("list all = %d rows, want 3", len(all))
	}
	if all[0].IDHash != s1.IDHash || all[1].IDHash != s2.IDHash || all[2].IDHash != s3.IDHash {
		t.Fatalf("list order = %v %v %v, want created order", all[0].IDPrefix, all[1].IDPrefix, all[2].IDPrefix)
	}
	for _, row := range all {
		if row.ID != "" {
			t.Fatalf("listing row %q carries the secret id", row.ID)
		}
	}
	own, err := store.ListSessions(ctx, db, "hermes")
	if err != nil {
		t.Fatalf("list scoped: %v", err)
	}
	if len(own) != 1 || own[0].IDHash != s1.IDHash {
		t.Fatalf("scoped list = %d rows, want only hermes's session", len(own))
	}
}
