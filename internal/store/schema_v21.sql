-- Liaisely schema, version 21 (LIA-441): per-agent roles.
--
-- agents.roles_json is the agent's fixed-vocabulary role set
-- ("developer", "reviewer" — the model.RoleVocabulary). Roles are law,
-- not configuration: the engine enforces "the reviewer must carry the
-- reviewer role" (the patch-time law and the review-routing reflex).
-- Existing rows upgrade with NULL = no roles (the decode treats NULL as
-- the empty set — a pre-roles DB is byte-for-byte unchanged on reads).

ALTER TABLE agents ADD COLUMN roles_json TEXT;
