-- Liaisely schema, version 6 (M10, LIA-60): per-task PR facts
-- (docs/github-integration-design.md §1).
--
-- The loop is PR-centric (the LIA-10 artifact field made the PR number
-- structured, M8 D5). What the board learned next is what a PR is DOING:
-- agents report the state they observe on GitHub, and the engine keeps
-- one fact per (board, task, pr ref) — state {open, merged, closed} plus
-- the merged evidence (merged_at, merge_commit), the last_reported stamp
-- (staleness made visible, §5) and the failure class of a failed query
-- (a class, never a secret).
--
-- Two writers, two fields, never mixed: the task's artifacts stay the
-- human-set PR IDENTITY (the patch surface, assignee-gated); pr_facts is
-- engine-written from agent reports only, and a report's ref must match
-- an existing kind="pr" artifact (the engine enforces the join — the
-- store does not).
--
-- The cascade lives with DeleteTask / DeleteBoard (deletes.go): facts are
-- a task's rows, so they die with the task. Event rows are LEFT (audit
-- log), as with comments.

CREATE TABLE IF NOT EXISTS pr_facts (
  board        TEXT NOT NULL,
  task_key     TEXT NOT NULL,
  pr_ref       TEXT NOT NULL,
  state        TEXT NOT NULL DEFAULT '',
  merged_at    TEXT,
  merge_commit TEXT NOT NULL DEFAULT '',
  last_reported TEXT NOT NULL,
  reported_by  TEXT NOT NULL,
  error_class  TEXT NOT NULL DEFAULT '',
  PRIMARY KEY (board, task_key, pr_ref)
);
