-- Liaisely schema, version 17 (M13, LIA-338): the per-board event
-- retention window. boards.retention is the board's seconds bound for
-- the archive compaction pass (the --retention server job): 0 = inherit
-- the server flag (byte-for-byte today), a positive value = the
-- board's own window.
-- Pre-v17 files open clean on first serve: every board reads 0 = inherit.
ALTER TABLE boards ADD COLUMN retention INTEGER NOT NULL DEFAULT 0;
