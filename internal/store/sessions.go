// SPDX-License-Identifier: AGPL-3.0-only

// sessions.go — server-side sessions (LIA-401): one-time token entry.
//
// The board page exchanges its bearer token ONCE for a session: the
// session id ("sess_" + base64url 24 random bytes) is shown exactly once
// in the create response; only its SHA-256 hash is stored (the lookup
// key, exactly like the agent token hashes) plus a short non-secret
// prefix so listings can name a session without exposing the credential.
// The identity is locked at login: the session's subject + kind are the
// identity the token carried (the same class rules ride the session for
// its 30 days). No new dependencies (hand-rolled, the no-new-deps law).
package store

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/base64"
	"fmt"
	"time"
)

// SessionTTL is the session lifetime: 30 days from creation.
const SessionTTL = 30 * 24 * time.Hour

// SessionIDPrefix marks a session credential in logs and shells (the
// "lia_" prefix is the token class; "sess_" is the session class).
const SessionIDPrefix = "sess_"

// sessionIDBytes is the entropy of a session id: 24 random bytes,
// base64url (32 characters) after the "sess_" prefix.
const sessionIDBytes = 24

// Session is one row of the sessions table. ID (the full credential)
// is populated only by CreateSession — the stored row carries only the
// hash and the prefix, so a lookup can never return the secret.
type Session struct {
	ID         string
	IDHash     string
	IDPrefix   string
	Subject    string
	Kind       string
	CreatedAt  time.Time
	ExpiresAt  time.Time
	LastUsedAt time.Time
}

// MintSessionID mints a session id: SessionIDPrefix + 24 random bytes,
// base64url. Both the server and any future local face mint through
// here, so the shape has exactly one definition.
func MintSessionID() (string, error) {
	b := make([]byte, sessionIDBytes)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return SessionIDPrefix + base64.RawURLEncoding.EncodeToString(b), nil
}

// sessionIDPrefix is the non-secret listing name of a session id: the
// prefix + the first 8 characters of the id's random part (13
// characters total) — enough to name a session in a listing, not enough
// to guess one (238 bits of entropy remain).
func sessionIDPrefix(id string) string {
	return id[:len(SessionIDPrefix)+8]
}

// CreateSession stores a new session for (subject, kind), locked at
// login. kind is the principal class the exchange resolved: "agent",
// "operator", "account" (a locked credential's class) or "shared" (the
// shared-token exchange — with the X-Agent, if any, frozen into
// subject). Any other value is refused (the kind is engine law, not
// free text). subject must be non-empty: the shared class without an
// X-Agent stores "shared" (the class marker), never "".
func CreateSession(ctx context.Context, db Queryer, subject, kind string, now time.Time) (Session, error) {
	if subject == "" {
		return Session{}, fmt.Errorf("session: subject required")
	}
	switch kind {
	case "agent", "operator", "account", "shared":
	default:
		return Session{}, fmt.Errorf("session: unknown principal kind %q (want agent, operator, account or shared)", kind)
	}
	id, err := MintSessionID()
	if err != nil {
		return Session{}, err
	}
	hash := HashToken(id)
	created := nowText(now)
	expires := nowText(now.Add(SessionTTL))
	_, err = db.ExecContext(ctx,
		`INSERT INTO sessions (id_hash, id_prefix, subject, kind, created_at, expires_at, last_used_at)
		 VALUES (?, ?, ?, ?, ?, ?, ?)`,
		hash, sessionIDPrefix(id), subject, kind, created, expires, created)
	if err != nil {
		return Session{}, err
	}
	return Session{
		ID:         id,
		IDHash:     hash,
		IDPrefix:   sessionIDPrefix(id),
		Subject:    subject,
		Kind:       kind,
		CreatedAt:  now,
		ExpiresAt:  now.Add(SessionTTL),
		LastUsedAt: now,
	}, nil
}

// LookupSession returns the session whose id hashes to hash, or nil
// when none matches. The row is returned even when expired: the caller
// (the auth path) decides — an expired session is refused and pruned
// on sight (DeleteSession), and the prune and the refusal ride one
// decision, not two queries.
func LookupSession(ctx context.Context, db Queryer, hash string) (s *Session, err error) {
	if hash == "" {
		return nil, nil
	}
	row := db.QueryRowContext(ctx,
		`SELECT id_prefix, subject, kind, created_at, expires_at, last_used_at
		 FROM sessions WHERE id_hash = ?`, hash)
	var (
		prefix, subj, kind string
		created, expires   string
		lastUsed           string
	)
	err = row.Scan(&prefix, &subj, &kind, &created, &expires, &lastUsed)
	if err == sql.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	createdAt, err := parseText(created)
	if err != nil {
		return nil, err
	}
	expiresAt, err := parseText(expires)
	if err != nil {
		return nil, err
	}
	lastUsedAt, err := parseText(lastUsed)
	if err != nil {
		return nil, err
	}
	return &Session{
		IDHash:     hash,
		IDPrefix:   prefix,
		Subject:    subj,
		Kind:       kind,
		CreatedAt:  createdAt,
		ExpiresAt:  expiresAt,
		LastUsedAt: lastUsedAt,
	}, nil
}

// TouchSession refreshes a session's last_used instant (best-effort:
// called from the request path outside any board transaction; a miss is
// a no-op, like a touch on a gone row).
func TouchSession(ctx context.Context, db Queryer, hash string, now time.Time) error {
	if hash == "" {
		return nil
	}
	_, err := db.ExecContext(ctx,
		`UPDATE sessions SET last_used_at = ? WHERE id_hash = ?`,
		nowText(now), hash)
	return err
}

// DeleteSession revokes (prunes) the session whose id hashes to hash.
// ok is false when no such session exists — a revoke of a gone session
// is a no-op the caller maps to 404 (not a conflict: revocation is
// idempotent in effect, and the route reports the miss).
func DeleteSession(ctx context.Context, db Queryer, hash string) (ok bool, err error) {
	res, err := db.ExecContext(ctx,
		`DELETE FROM sessions WHERE id_hash = ?`, hash)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return false, err
	}
	return n > 0, nil
}

// ListSessions returns the session rows for the listing: subject ""
// means ALL sessions (the operator/shared class); any other value
// scopes to that subject's own (a locked agent-kind caller sees its
// own). The rows carry the prefix, never the full id.
func ListSessions(ctx context.Context, db Queryer, subject string) ([]Session, error) {
	q := `SELECT id_hash, id_prefix, subject, kind, created_at, expires_at, last_used_at
	      FROM sessions`
	var args []any
	if subject != "" {
		q += ` WHERE subject = ?`
		args = append(args, subject)
	}
	q += ` ORDER BY created_at`
	rows, err := db.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Session
	for rows.Next() {
		var (
			s        Session
			created  string
			expires  string
			lastUsed string
		)
		if err := rows.Scan(&s.IDHash, &s.IDPrefix, &s.Subject, &s.Kind, &created, &expires, &lastUsed); err != nil {
			return nil, err
		}
		createdT, err := parseText(created)
		if err != nil {
			return nil, err
		}
		expiresT, err := parseText(expires)
		if err != nil {
			return nil, err
		}
		lastUsedT, err := parseText(lastUsed)
		if err != nil {
			return nil, err
		}
		s.CreatedAt = createdT
		s.ExpiresAt = expiresT
		s.LastUsedAt = lastUsedT
		out = append(out, s)
	}
	return out, rows.Err()
}
