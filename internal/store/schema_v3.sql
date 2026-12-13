-- Liaisely schema, version 3 (M6 D3): per-agent tokens.
--
-- agents.token_hash is the SHA-256 (hex) of the agent's personal bearer
-- token; NULL = the agent has no personal token. The raw token is never
-- stored — it is printed once at creation and only the hash is kept, so a
-- leaked DB file leaks no credentials. token_issued_at records when the
-- current token was issued (NULL when none).
--
-- Backward compatible by construction: every pre-D3 DB upgrades with
-- NULLs, and auth with a shared token is byte-for-byte unchanged
-- (plan M6 §4.3 / §7.5).

ALTER TABLE agents ADD COLUMN token_hash TEXT;
ALTER TABLE agents ADD COLUMN token_issued_at TEXT;
CREATE INDEX IF NOT EXISTS idx_agents_token ON agents(token_hash);
