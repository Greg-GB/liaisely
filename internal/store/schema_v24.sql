-- v24: engine-native recurring tasks (LIA-452).
-- The recurrence declaration rides the task row (NULL = no
-- declaration = today's row, byte-for-byte); runs is the engine's
-- run counter for an armed declaration (0 = none yet). The board flag
-- opts a board into the spawner (0 = the spawner never reads the
-- board). Pre-v24 files open clean on first serve: every existing row
-- reads as undeclared, every existing board as unopted-in —
-- byte-for-byte today's behavior.
ALTER TABLE tasks ADD COLUMN recurrence_json TEXT;
ALTER TABLE tasks ADD COLUMN recurrence_runs INTEGER NOT NULL DEFAULT 0;
ALTER TABLE tasks ADD COLUMN recurrence_next_due TEXT;
ALTER TABLE boards ADD COLUMN recurrence INTEGER NOT NULL DEFAULT 0;
