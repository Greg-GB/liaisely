-- Liaisely schema, version 16 (M13, LIA-339): the per-board free-text
-- input cap. boards.input_cap is the board's byte bound for the
-- free-text mutation fields (description, comment body, note — the
-- LIA-318 boundary): 0 = inherit the engine default (byte-for-byte
-- today), a positive value = the board's own cap.
-- Pre-v16 files open clean on first serve: every board reads 0 = inherit.
ALTER TABLE boards ADD COLUMN input_cap INTEGER NOT NULL DEFAULT 0;
