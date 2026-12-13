-- schema v29 (LIA-577, live auto-merge bounds): the board-level
-- override for the diff-bound gate. 0 (the default) = inherit the
-- startup env bound (the LIAISELY_AUTO_MERGE_MAX_* resolution);
-- positive = the board's own live bound, read per gate evaluation
-- (board > env > documented constant). Pre-v29 files open clean:
-- every existing board reads as 0/0, byte-for-byte today's policy.
ALTER TABLE boards ADD COLUMN automerge_max_files INTEGER NOT NULL DEFAULT 0;
ALTER TABLE boards ADD COLUMN automerge_max_lines INTEGER NOT NULL DEFAULT 0;
