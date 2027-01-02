-- v44: scheduled wake.
-- The scheduled-wake declaration rides the task row (NULL = no
-- declaration = today's row, byte-for-byte); runs is the engine's
-- fire counter for an armed declaration (0 = none yet); next_due is
-- the next fire instant; last_fired stamps the previous fire (NULL =
-- never fired). The board flag opts a board into the sweep (0 = the
-- sweep never reads the board). Pre-v44 files open clean on first
-- serve: every existing row reads as undeclared, every existing board
-- as unopted-in — byte-for-byte today's behavior.
ALTER TABLE tasks ADD COLUMN scheduled_wake_json TEXT;
ALTER TABLE tasks ADD COLUMN scheduled_wake_runs INTEGER NOT NULL DEFAULT 0;
ALTER TABLE tasks ADD COLUMN scheduled_wake_next_due TEXT;
ALTER TABLE tasks ADD COLUMN scheduled_wake_last_fired TEXT;
ALTER TABLE boards ADD COLUMN scheduled_wake INTEGER NOT NULL DEFAULT 0;