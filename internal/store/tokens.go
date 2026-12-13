// SPDX-License-Identifier: AGPL-3.0-only

// tokens.go — per-agent tokens (plan M6 §4.3, D3).
//
// Model: an agent may hold a personal bearer token. A request bearing it
// is authenticated as that agent with its identity LOCKED (the X-Agent
// header is ignored — the token IS the identity). The shared token keeps
// today's semantics exactly (X-Agent honored); local mode is untouched.
// Only the hash of a personal token is stored (schema v3); the token
// itself is printed once at creation.
package store

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"fmt"
	"time"

	"github.com/Greg-GB/liaisely/internal/model"
)

// MintToken mints a personal bearer token: 16 random bytes (128 bits —
// the entropy floor for a token typed by hand over a local network,
// LIA-917), hex, with a "lia_" prefix that marks the credential in logs
// and shells. Both the server (REST face) and the local-mode CLI mint
// through here, so the token shape has exactly one definition.
func MintToken() (string, error) {
	b := make([]byte, 16)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return "lia_" + hex.EncodeToString(b), nil
}

// TokenInfo is the token state of one agent (list output). The raw token
// never appears here — only whether one exists and since when. Kind is
// the row's principal class (LIA-282): "agent" (the default) or
// "operator".
type TokenInfo struct {
	Agent    string
	Kind     string
	HasToken bool
	IssuedAt *time.Time
}

// HashToken renders a bearer token as the column value: SHA-256, hex.
// Deterministic (no salt): personal tokens are 16 random bytes, so the
// hash adds nothing to guess; determinism is what makes the DB lookup
// the auth check.
func HashToken(token string) string {
	sum := sha256.Sum256([]byte(token))
	return hex.EncodeToString(sum[:])
}

// SetAgentToken issues (or re-issues) the personal token for name: the
// agent row is registered/refreshed and the hash + issuance time stored.
// The token itself is returned for the one-time print; only its hash is
// persisted.
//
// kind is the principal class of the row (LIA-282). An EXPLICIT kind
// (model.AgentKindAgent or model.AgentKindOperator) sets the row's class
// on insert and on re-issue alike. A KINDLESS mint (kind "") preserves an
// existing row's kind: the kind is a principal-class grant, not a token
// property, and a worker-default re-mint must never silently revoke an
// operator grant (M13, LIA-531); a brand-new row defaults to agent. Any
// other value is refused (the kind is engine law, not free text). The
// returned Kind is the row's stored class after the upsert (not the
// input): a kindless re-mint of an operator row reports operator.
func SetAgentToken(ctx context.Context, db Queryer, name string, kind string, token string, now time.Time) (TokenInfo, error) {
	if name == "" {
		return TokenInfo{}, fmt.Errorf("token: agent name required")
	}
	if token == "" {
		return TokenInfo{}, fmt.Errorf("token: token required")
	}
	switch model.AgentKind(kind) {
	case "", model.AgentKindAgent, model.AgentKindOperator:
	default:
		return TokenInfo{}, fmt.Errorf("token: unknown principal kind %q (want %q or %q)", kind, model.AgentKindAgent, model.AgentKindOperator)
	}
	issued := nowText(now)
	// The "" kind is the kindless marker in both clauses (the liveness
	// upsert's CASE precedent): a new row INSERTs the 'agent' default,
	// an existing row keeps its stored class; an explicit kind sets the
	// class in both clauses. The column is NOT NULL, so the stored value
	// never comes back empty (the guard is defense, not law).
	row := db.QueryRowContext(ctx,
		`INSERT INTO agents (name, capabilities_json, first_seen, last_seen, token_hash, token_issued_at, kind)
		 VALUES (?, '[]', ?, ?, ?, ?, CASE WHEN ? = '' THEN 'agent' ELSE ? END)
		 ON CONFLICT(name) DO UPDATE SET
		   token_hash = excluded.token_hash,
		   token_issued_at = excluded.token_issued_at,
		   kind = CASE WHEN ? = '' THEN agents.kind ELSE excluded.kind END
		 RETURNING kind`,
		name, issued, issued, HashToken(token), issued, kind, kind, kind)
	var storedKind string
	if err := row.Scan(&storedKind); err != nil {
		return TokenInfo{}, err
	}
	if storedKind == "" {
		storedKind = string(model.AgentKindAgent)
	}
	t := now
	return TokenInfo{Agent: name, Kind: storedKind, HasToken: true, IssuedAt: &t}, nil
}

// RevokeAgentToken clears the personal token of name. ok is false when
// the agent has no row at all (NOT_FOUND upstream); a row without a token
// is a no-op that still reports ok.
func RevokeAgentToken(ctx context.Context, db Queryer, name string) (ok bool, err error) {
	res, err := db.ExecContext(ctx,
		`UPDATE agents SET token_hash = NULL, token_issued_at = NULL WHERE name = ?`,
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

// LookupAgentByTokenHash returns the agent whose personal token hashes to
// hash, or "" when none matches, together with the row's principal kind
// (LIA-282: "agent" the worker default, "operator" the human authority).
// The compare happens in the database (indexed equality on the hash) — no
// raw tokens cross any boundary.
func LookupAgentByTokenHash(ctx context.Context, db Queryer, hash string) (name, kind string, err error) {
	if hash == "" {
		return "", "", nil
	}
	err = db.QueryRowContext(ctx,
		`SELECT name, kind FROM agents WHERE token_hash = ?`, hash).Scan(&name, &kind)
	if err == sql.ErrNoRows {
		return "", "", nil
	}
	if err != nil {
		return "", "", err
	}
	if kind == "" {
		kind = string(model.AgentKindAgent)
	}
	return name, kind, nil
}

// AgentKind returns the principal kind of the named agent row
// (LIA-282): model.AgentKindOperator for an operator row,
// model.AgentKindAgent for everything else — including a missing row
// (an unregistered caller is agent-class; the operator bypass law fails
// closed on unknown actors).
func AgentKind(ctx context.Context, db Queryer, name string) (string, error) {
	var kind string
	err := db.QueryRowContext(ctx, `SELECT kind FROM agents WHERE name = ?`, name).Scan(&kind)
	if err == sql.ErrNoRows {
		return string(model.AgentKindAgent), nil
	}
	if err != nil {
		return "", err
	}
	if kind == "" {
		kind = string(model.AgentKindAgent)
	}
	return kind, nil
}

// ListAgentTokens returns the token state of every registered agent.
func ListAgentTokens(ctx context.Context, db Queryer) ([]TokenInfo, error) {
	rows, err := db.QueryContext(ctx,
		`SELECT name, kind, token_hash, token_issued_at FROM agents ORDER BY name`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []TokenInfo
	for rows.Next() {
		var ti TokenInfo
		var hash sql.NullString
		var issuedAt sql.NullString
		if err := rows.Scan(&ti.Agent, &ti.Kind, &hash, &issuedAt); err != nil {
			return nil, err
		}
		if ti.Kind == "" {
			ti.Kind = string(model.AgentKindAgent)
		}
		ti.HasToken = hash.Valid && hash.String != ""
		if issuedAt.Valid && issuedAt.String != "" {
			t, err := parseText(issuedAt.String)
			if err != nil {
				return nil, err
			}
			ti.IssuedAt = &t
		}
		out = append(out, ti)
	}
	return out, rows.Err()
}
