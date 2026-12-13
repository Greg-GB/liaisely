-- Liaisely schema, version 7 (M11, LIA-120): attention marks on tasks
-- (docs/autonomy-design.md §4b).
--
-- The attention sweep (a reaper-sibling tick in serve) marks rows that are
-- silently waiting: an active row silent past its threshold, a blocked row
-- silent past its threshold, a review row in review past its threshold, and
-- a non-terminal row whose referenced PRs are all merged while the row is
-- not closed. The mark is engine-written system data — never agent-set —
-- written only by the sweep, and it rides the task row so every read
-- surface (task JSON, board stats, board page, /metrics) sees it.
--
-- Both columns are NULL while there is no mark. Existing rows upgrade with
-- NULLs — no mark exists until the sweep writes one (the pre-v5 file-opens-
-- clean gate, repeated).

ALTER TABLE tasks ADD COLUMN attention_reason TEXT;
ALTER TABLE tasks ADD COLUMN attention_since TEXT;
