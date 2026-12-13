-- schema v38 (the steps feature, PR 1): the task's checklist — an
-- ordered list of {text, state} steps (state: pending | done |
-- cancelled). Agent-declared data, exactly like the risk level: the
-- engine stores, returns, and validates the shape; it never enforces
-- order or completeness. Stored as a JSON array; '[]' is the absent
-- value (a pre-v38 row reads as an empty checklist by construction)
-- — the never-NULL convention of the other list columns.
ALTER TABLE tasks ADD COLUMN steps_json TEXT NOT NULL DEFAULT '[]';
