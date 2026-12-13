-- Liaisely schema, version 12 (LIA-282): the principal kind of an agent
-- row — "agent" (the worker default) or "operator" (the human authority
-- token).
--
-- The column is NOT NULL DEFAULT 'agent', so every pre-v12 row — and every
-- row the liveness upserts create — is a worker principal by construction:
-- the migration is backward compatible, and no existing personal token
-- changes meaning. Only a token issued with the operator kind (token add
-- --kind operator) writes 'operator'. The engine reads the kind by actor
-- name for its bypass law (fail closed: a missing row is agent-class).

ALTER TABLE agents ADD COLUMN kind TEXT NOT NULL DEFAULT 'agent';
