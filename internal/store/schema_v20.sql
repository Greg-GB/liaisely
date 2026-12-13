-- Liaisely schema, version 20 (LIA-401): the server-side session table.
--
-- A session is the one-time-token-entry credential: the board page
-- exchanges its bearer token ONCE for a session id (POST
-- /api/v1/sessions) and then rides the session. The id is a secret
-- ("sess_" + base64url 24 random bytes) and is shown exactly once — in
-- the create response; only its SHA-256 hash is stored (id_hash, the
-- lookup key, exactly like the agent token hashes), plus a short
-- non-secret prefix (id_prefix) so listings can name a session without
-- exposing the credential.
--
-- subject + kind are the identity the exchange fixed (LOCKED at login):
-- the request riding the session carries exactly the identity the token
-- carried — the same class rules everywhere (an agent-kind session
-- cannot touch the admin surface, an operator-kind session can set the
-- gate field, a shared-kind session is the shared class with the X-Agent
-- frozen at login). "shared" is the subject of a shared-token login
-- without X-Agent (the class marker, never an agent row).
--
-- 30-day expiry (expires_at); last_used_at refreshes on every
-- authenticated request. An expired session is refused (401) and pruned
-- on sight (the auth path deletes it as it sees it).

CREATE TABLE IF NOT EXISTS sessions (
  id_hash TEXT PRIMARY KEY,
  id_prefix TEXT NOT NULL,
  subject TEXT NOT NULL,
  kind TEXT NOT NULL,
  created_at TEXT NOT NULL,
  expires_at TEXT NOT NULL,
  last_used_at TEXT NOT NULL
);

-- The listing scope (a locked caller sees its own subject's sessions)
-- and the on-sight expiry prune.
CREATE INDEX IF NOT EXISTS sessions_subject_idx ON sessions (subject);
CREATE INDEX IF NOT EXISTS sessions_expires_idx ON sessions (expires_at);
