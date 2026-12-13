-- Liaisely schema, version 13 (LIA-248): the task due date.
--
-- due is the task's own schedule: the instant (UTC) by which the work
-- should be finished. NULL while unscheduled — every pre-v13 row reads
-- as unscheduled by construction (the column is nullable, no backfill).
-- Same convention as every other timestamp in the store: UTC RFC3339
-- TEXT. A past value is legal: an active-role row past its due is
-- marked overdue by the attention sweep (docs/autonomy-design.md §4b)
-- — a mark, never an auto-move.

ALTER TABLE tasks ADD COLUMN due TEXT;
