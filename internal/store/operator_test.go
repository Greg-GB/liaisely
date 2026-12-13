// SPDX-License-Identifier: AGPL-3.0-only

// operator_test.go — LIA-282 store pins: the principal-kind column and
// the reader-side fail-closed law:
//
//   - every reader normalizes a legacy row (kind explicitly empty) to the
//     worker default: GetAgent, AgentKind, LookupAgentByTokenHash,
//     ListAgentTokens — schema v12 makes kind NOT NULL DEFAULT 'agent', so
//     a live writer cannot produce the shape; the normalization is the
//     reader's law, pinned against raw rows
//   - a read failure is an error (a closed handle): the actor-class
//     callers fail closed to agent upstream, so the store must surface
//     the failure, not hide it as "agent"
//   - an empty hash is a miss, not an error
package store

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"github.com/Greg-GB/liaisely/internal/model"
)

// seedLegacyRow inserts an agents row with an explicitly EMPTY kind: the
// pre-v12 reader shape every kind reader must normalize. token may be ""
// (a row without a personal token).
func seedLegacyRow(t *testing.T, db *DB, name, token string) {
	t.Helper()
	var hash, issued any
	if token != "" {
		hash = HashToken(token)
		issued = nowText(time.Now())
	}
	if _, err := db.ExecContext(context.Background(),
		`INSERT INTO agents (name, capabilities_json, first_seen, last_seen, token_hash, token_issued_at, kind)
		 VALUES (?, '[]', ?, ?, ?, ?, '')`,
		name, nowText(time.Now()), nowText(time.Now()), hash, issued); err != nil {
		t.Fatalf("seed legacy row %s: %v", name, err)
	}
}

// The normalization law, reader by reader, on raw legacy rows.
func TestLIA282_StoreKindNormalization(t *testing.T) {
	db := openAgentsTestDB(t)
	ctx := context.Background()
	seedLegacyRow(t, db, "legacy-tok", "tok-legacy")
	seedLegacyRow(t, db, "legacy-bare", "")

	// GetAgent normalizes to the worker default.
	row, err := GetAgent(ctx, db, "legacy-tok")
	if err != nil || row == nil {
		t.Fatalf("get legacy row: %v, %+v", err, row)
	}
	if row.Kind != string(model.AgentKindAgent) {
		t.Fatalf("GetAgent kind = %q, want the worker default", row.Kind)
	}

	// AgentKind normalizes; a missing row is agent-class (the fail-closed
	// default, pinned in tokens_test.go).
	if kind, err := AgentKind(ctx, db, "legacy-bare"); err != nil || kind != string(model.AgentKindAgent) {
		t.Fatalf("AgentKind legacy = %q, %v; want agent", kind, err)
	}

	// LookupAgentByTokenHash: an empty hash is a miss, not an error; a
	// legacy row's hash resolves with the normalized kind.
	if name, kind, err := LookupAgentByTokenHash(ctx, db, ""); err != nil || name != "" || kind != "" {
		t.Fatalf("empty hash = %q/%q, %v; want a miss", name, kind, err)
	}
	if name, kind, err := LookupAgentByTokenHash(ctx, db, HashToken("tok-legacy")); err != nil ||
		name != "legacy-tok" || kind != string(model.AgentKindAgent) {
		t.Fatalf("legacy lookup = %q/%q, %v; want legacy-tok/agent", name, kind, err)
	}

	// ListAgentTokens normalizes every row.
	infos, err := ListAgentTokens(ctx, db)
	if err != nil {
		t.Fatalf("list tokens: %v", err)
	}
	byName := map[string]TokenInfo{}
	for _, ti := range infos {
		byName[ti.Agent] = ti
	}
	if bare := byName["legacy-bare"]; bare.Kind != string(model.AgentKindAgent) || bare.HasToken {
		t.Fatalf("list legacy-bare = %+v, want kind agent, no token", bare)
	}
	if tok := byName["legacy-tok"]; tok.Kind != string(model.AgentKindAgent) || !tok.HasToken {
		t.Fatalf("list legacy-tok = %+v, want kind agent, token", tok)
	}
}

// A read failure must surface as an error: a closed handle proves no
// class, and the actor-class callers (isOperatorActor) fail closed to
// agent only on the error they receive here.
func TestLIA282_StoreFailClosed(t *testing.T) {
	closed, err := Open(filepath.Join(t.TempDir(), "closed.db"))
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	closed.Close()
	ctx := context.Background()

	if _, err := AgentKind(ctx, closed, "x"); err == nil {
		t.Fatal("AgentKind on a closed handle must fail")
	}
	if _, _, err := LookupAgentByTokenHash(ctx, closed, HashToken("x")); err == nil {
		t.Fatal("LookupAgentByTokenHash on a closed handle must fail")
	}
	if _, err := ListAgentTokens(ctx, closed); err == nil {
		t.Fatal("ListAgentTokens on a closed handle must fail")
	}
	if _, err := GetAgent(ctx, closed, "x"); err == nil {
		t.Fatal("GetAgent on a closed handle must fail")
	}
}
