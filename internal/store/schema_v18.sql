-- Liaisely schema, version 18 (M13, LIA-342): the ordered-container
-- flag (tasks.ordered).
--
-- ordered marks a task as an ORDERED CONTAINER: creating a child of an
-- ordered parent auto-sets the child's blocked_by to the newest existing
-- sibling (creation order becomes run order — blocked_by is the engine's
-- ordering primitive, no new scheduling surface). The flag is a per-task
-- boolean on the container itself; default false (no auto-blockers —
-- every pre-v18 row reads as a plain, non-ordered parent by
-- construction, like every other NOT NULL DEFAULT column added this way).
-- The engine stores it as 0/1 INTEGER (the SQLite boolean convention).

ALTER TABLE tasks ADD COLUMN ordered INTEGER NOT NULL DEFAULT 0;
