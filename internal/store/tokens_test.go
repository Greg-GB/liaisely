// SPDX-License-Identifier: AGPL-3.0-only

// tokens_test.go — the D3 store gate (plan M6 §5): the v2→v3 migration
// (a pre-D3 DB upgrades with NULLs, rows intact) and the token
// add/list/revoke/lookup cycle on the store itself.
package store

import (
	"context"
	"database/sql"
	"encoding/hex"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Greg-GB/liaisely/internal/model"

	_ "modernc.org/sqlite"
)

// buildV2DB creates a database at schema v2 (no token columns) with one
// pre-existing agent row: the exact shape of every M0–M5 deployment.
func buildV2DB(t *testing.T, path string) {
	t.Helper()
	raw, err := sql.Open("sqlite", "file:"+path)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	defer raw.Close()
	if _, err := raw.ExecContext(context.Background(),
		"CREATE TABLE schema_version (version INTEGER PRIMARY KEY, applied_at TEXT NOT NULL)"); err != nil {
		t.Fatalf("schema_version: %v", err)
	}
	for _, f := range []string{"schema.sql", "schema_v2.sql"} {
		body, err := schemaFS.ReadFile(f)
		if err != nil {
			t.Fatalf("read %s: %v", f, err)
		}
		if _, err := raw.ExecContext(context.Background(), string(body)); err != nil {
			t.Fatalf("apply %s: %v", f, err)
		}
	}
	// Record v1 and v2 as applied (what a live M0–M5 DB holds).
	for _, v := range []int{1, 2} {
		if _, err := raw.ExecContext(context.Background(),
			"INSERT INTO schema_version (version, applied_at) VALUES (?, ?)",
			v, nowText(time.Now())); err != nil {
			t.Fatalf("record v%d: %v", v, err)
		}
	}
	if _, err := raw.ExecContext(context.Background(),
		`INSERT INTO agents (name, capabilities_json, first_seen, last_seen)
		 VALUES ('alice', '[]', ?, ?)`,
		nowText(time.Now()), nowText(time.Now())); err != nil {
		t.Fatalf("insert agent: %v", err)
	}
}

// TestD3_MigrateV2ToV3: opening a pre-D3 DB applies only v3; the existing
// agent row survives with NULL token columns.
func TestD3_MigrateV2ToV3(t *testing.T) {
	path := filepath.Join(t.TempDir(), "v2.db")
	buildV2DB(t, path)

	db, err := Open(path)
	if err != nil {
		t.Fatalf("open (migrate): %v", err)
	}
	defer db.Close()
	ctx := context.Background()

	// The new columns exist...
	var count int
	if err := db.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM pragma_table_info('agents')
		  WHERE name IN ('token_hash', 'token_issued_at')`).Scan(&count); err != nil {
		t.Fatalf("pragma: %v", err)
	}
	if count != 2 {
		t.Fatalf("token columns = %d, want 2", count)
	}
	// ...and the pre-existing row is intact, without a token.
	var name string
	var hash sql.NullString
	var lastSeen string
	if err := db.QueryRowContext(ctx,
		`SELECT name, token_hash, last_seen FROM agents WHERE name = 'alice'`).
		Scan(&name, &hash, &lastSeen); err != nil {
		t.Fatalf("read alice: %v", err)
	}
	if hash.Valid {
		t.Fatalf("alice token_hash = %q, want NULL on upgrade", hash.String)
	}
	if lastSeen == "" {
		t.Fatalf("alice last_seen lost in migration")
	}
}

// TestD3_TokenCycle: add → list → lookup → re-issue → revoke, plus the
// not-found paths.
func TestD3_TokenCycle(t *testing.T) {
	db, err := Open(filepath.Join(t.TempDir(), "tok.db"))
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	defer db.Close()
	ctx := context.Background()
	now := time.Now()

	// add
	if _, err := SetAgentToken(ctx, db, "alice", "", "tok-1", now); err != nil {
		t.Fatalf("set: %v", err)
	}
	// lookup: the hash resolves to its owner; a stranger's token resolves to ""
	owner, kind, err := LookupAgentByTokenHash(ctx, db, HashToken("tok-1"))
	if err != nil || owner != "alice" || kind != string(model.AgentKindAgent) {
		t.Fatalf("lookup tok-1 = %q (kind %q), %v; want alice/agent", owner, kind, err)
	}
	other, _, err := LookupAgentByTokenHash(ctx, db, HashToken("tok-x"))
	if err != nil || other != "" {
		t.Fatalf("lookup tok-x = %q, %v; want empty", other, err)
	}
	// list
	infos, err := ListAgentTokens(ctx, db)
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	if len(infos) != 1 || !infos[0].HasToken || infos[0].IssuedAt == nil {
		t.Fatalf("list = %+v, want alice with a token", infos)
	}
	if infos[0].Kind != string(model.AgentKindAgent) {
		t.Fatalf("list kind = %q, want agent (the default)", infos[0].Kind)
	}
	// re-issue: the old token stops resolving, the new one works
	if _, err := SetAgentToken(ctx, db, "alice", "", "tok-2", now.Add(time.Second)); err != nil {
		t.Fatalf("re-issue: %v", err)
	}
	stale, _, _ := LookupAgentByTokenHash(ctx, db, HashToken("tok-1"))
	if stale != "" {
		t.Fatalf("stale token still resolves to %q", stale)
	}
	if owner, _, _ := LookupAgentByTokenHash(ctx, db, HashToken("tok-2")); owner != "alice" {
		t.Fatalf("re-issued token: lookup = %q, want alice", owner)
	}
	// revoke
	if ok, err := RevokeAgentToken(ctx, db, "alice"); err != nil || !ok {
		t.Fatalf("revoke = %v, %v; want ok", ok, err)
	}
	if owner, _, _ := LookupAgentByTokenHash(ctx, db, HashToken("tok-2")); owner != "" {
		t.Fatalf("revoked token still resolves to %q", owner)
	}
	if infos, err = ListAgentTokens(ctx, db); err != nil {
		t.Fatalf("list after revoke: %v", err)
	}
	if len(infos) != 1 {
		t.Fatalf("list after revoke = %d rows, want 1 (row survives, token cleared)", len(infos))
	}
	if infos[0].HasToken {
		t.Fatalf("list after revoke still shows a token")
	}
	// not-found paths
	if ok, err := RevokeAgentToken(ctx, db, "nobody"); err != nil || ok {
		t.Fatalf("revoke unknown = %v, %v; want not ok", ok, err)
	}
	if _, err := SetAgentToken(ctx, db, "", "", "tok", now); err == nil {
		t.Fatalf("set with empty agent: want error")
	}
}

// TestLIA282_StoreOperatorKind: the v11→v12 migration (the kind column
// upgrades with the 'agent' default), the operator mint, the kind on the
// lookup/list surface, and the AgentKind fail-closed default.
func TestLIA282_StoreOperatorKind(t *testing.T) {
	db, err := Open(filepath.Join(t.TempDir(), "op.db"))
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	defer db.Close()
	ctx := context.Background()
	now := time.Now()

	// A pre-v12 row (the liveness upsert) is agent-class by the default.
	if err := UpsertAgent(ctx, db, "worker", "", 0, now); err != nil {
		t.Fatalf("upsert: %v", err)
	}
	if kind, err := AgentKind(ctx, db, "worker"); err != nil || kind != string(model.AgentKindAgent) {
		t.Fatalf("worker kind = %q, %v; want agent (the default)", kind, err)
	}
	// An unknown actor is agent-class (the bypass law fails closed).
	if kind, err := AgentKind(ctx, db, "nobody"); err != nil || kind != string(model.AgentKindAgent) {
		t.Fatalf("unknown kind = %q, %v; want agent", kind, err)
	}

	// Operator mint: the kind rides the token lookup and the list.
	info, err := SetAgentToken(ctx, db, "boss", string(model.AgentKindOperator), "tok-op", now)
	if err != nil {
		t.Fatalf("set operator: %v", err)
	}
	if info.Kind != string(model.AgentKindOperator) {
		t.Fatalf("mint kind = %q, want operator", info.Kind)
	}
	if kind, err := AgentKind(ctx, db, "boss"); err != nil || kind != string(model.AgentKindOperator) {
		t.Fatalf("boss kind = %q, %v; want operator", kind, err)
	}
	owner, kind, err := LookupAgentByTokenHash(ctx, db, HashToken("tok-op"))
	if err != nil || owner != "boss" || kind != string(model.AgentKindOperator) {
		t.Fatalf("operator lookup = %q (kind %q), %v; want boss/operator", owner, kind, err)
	}
	infos, err := ListAgentTokens(ctx, db)
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	byName := map[string]string{}
	for _, i := range infos {
		byName[i.Agent] = i.Kind
	}
	if byName["boss"] != string(model.AgentKindOperator) || byName["worker"] != string(model.AgentKindAgent) {
		t.Fatalf("list kinds = %+v; want boss=operator, worker=agent", byName)
	}

	// An unknown kind is refused (the kind is engine law, not free text).
	if _, err := SetAgentToken(ctx, db, "x", "guru", "tok-x", now); err == nil {
		t.Fatalf("set with unknown kind: want error")
	}
}

// TestLIA531_KindlessMintPreservesKind: the kindless mint law (M13,
// LIA-531). The principal kind is a grant on the row, not a property of
// the token: a kindless re-mint (kind "" — the CLI flag's default, the
// API's absent parameter) preserves an existing row's class, and the NEW
// token authenticates as the preserved class; an EXPLICIT kind still
// sets or changes the row (agent demotes — an explicit act); a
// brand-new row defaults to agent.
func TestLIA531_KindlessMintPreservesKind(t *testing.T) {
	db, err := Open(filepath.Join(t.TempDir(), "k531.db"))
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	defer db.Close()
	ctx := context.Background()
	now := time.Now()

	// The operator row (minted with the explicit kind, like
	// `token add <name> --kind operator`).
	if _, err := SetAgentToken(ctx, db, "boss", string(model.AgentKindOperator), "tok-op-1", now); err != nil {
		t.Fatalf("mint operator: %v", err)
	}

	// A kindless re-mint (the incident: a plain `token add`, no kind)
	// must preserve the grant.
	info, err := SetAgentToken(ctx, db, "boss", "", "tok-op-2", now.Add(time.Second))
	if err != nil {
		t.Fatalf("kindless re-mint: %v", err)
	}
	if info.Kind != string(model.AgentKindOperator) {
		t.Fatalf("kindless re-mint kind = %q, want operator (the stored class, not the input)", info.Kind)
	}
	if kind, err := AgentKind(ctx, db, "boss"); err != nil || kind != string(model.AgentKindOperator) {
		t.Fatalf("boss kind after kindless mint = %q, %v; want operator", kind, err)
	}
	// The NEW token authenticates as the preserved class…
	owner, kind, err := LookupAgentByTokenHash(ctx, db, HashToken("tok-op-2"))
	if err != nil || owner != "boss" || kind != string(model.AgentKindOperator) {
		t.Fatalf("new token lookup = %q (kind %q), %v; want boss/operator", owner, kind, err)
	}
	// …and the replaced token is dead.
	if owner, _, err := LookupAgentByTokenHash(ctx, db, HashToken("tok-op-1")); err != nil || owner != "" {
		t.Fatalf("replaced token must not resolve, got %q, %v", owner, err)
	}

	// An explicit kind=agent still sets the row: the demotion is an
	// explicit act, and it lands.
	info, err = SetAgentToken(ctx, db, "boss", string(model.AgentKindAgent), "tok-ag", now.Add(2*time.Second))
	if err != nil {
		t.Fatalf("explicit agent re-mint: %v", err)
	}
	if info.Kind != string(model.AgentKindAgent) {
		t.Fatalf("explicit agent kind = %q, want agent", info.Kind)
	}
	if kind, err := AgentKind(ctx, db, "boss"); err != nil || kind != string(model.AgentKindAgent) {
		t.Fatalf("boss kind after explicit agent = %q, %v; want agent (the explicit demotion)", kind, err)
	}
	owner, kind, err = LookupAgentByTokenHash(ctx, db, HashToken("tok-ag"))
	if err != nil || owner != "boss" || kind != string(model.AgentKindAgent) {
		t.Fatalf("demoted token lookup = %q (kind %q), %v; want boss/agent", owner, kind, err)
	}

	// A brand-new row defaults to agent on a kindless mint.
	info, err = SetAgentToken(ctx, db, "worker", "", "tok-w", now.Add(3*time.Second))
	if err != nil {
		t.Fatalf("kindless new-row mint: %v", err)
	}
	if info.Kind != string(model.AgentKindAgent) {
		t.Fatalf("new-row kind = %q, want agent (the default)", info.Kind)
	}
	if kind, err := AgentKind(ctx, db, "worker"); err != nil || kind != string(model.AgentKindAgent) {
		t.Fatalf("worker kind = %q, %v; want agent", kind, err)
	}
}

// TestLIA917_ShortToken pins LIA-917: the hand-typed token is 36 chars
// ("lia_" + 32 hex = 16 random bytes, the 128-bit floor), and a
// pre-change 68-char token still authenticates — the lookup is by hash,
// and the hash never sees the token's shape. No migration, no re-pair.
func TestLIA917_ShortToken(t *testing.T) {
	tok, err := MintToken()
	if err != nil {
		t.Fatalf("mint: %v", err)
	}
	if len(tok) != 36 || !strings.HasPrefix(tok, "lia_") {
		t.Fatalf("mint shape = %d chars %q; want 36 chars with the lia_ prefix", len(tok), tok)
	}
	if _, err := hex.DecodeString(tok[4:]); err != nil {
		t.Fatalf("mint body is not hex: %v", err)
	}
	if tok2, err := MintToken(); err != nil || tok2 == tok {
		t.Fatalf("second mint = %q, %v; want a different token", tok2, err)
	}

	db, err := Open(filepath.Join(t.TempDir(), "old.db"))
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	defer db.Close()
	ctx := context.Background()
	// The old shape: "lia_" + 64 hex = 68 chars, minted before LIA-917.
	old := "lia_" + strings.Repeat("ab", 32)
	if len(old) != 68 {
		t.Fatalf("old-shape fixture = %d chars; want 68", len(old))
	}
	if _, err := SetAgentToken(ctx, db, "veteran", "", old, time.Now()); err != nil {
		t.Fatalf("set: %v", err)
	}
	owner, _, err := LookupAgentByTokenHash(ctx, db, HashToken(old))
	if err != nil || owner != "veteran" {
		t.Fatalf("old-shape lookup = %q, %v; want veteran", owner, err)
	}
}
