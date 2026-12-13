-- schema v25 (M14, LIA-454, docs/github-integration-design.md §10):
-- the issue_facts table: one fact per (board, task, issue ref) — the
-- observed state of the issue a kind="issue" artifact references, the
-- closed evidence, the last_reported stamp (staleness made visible)
-- and the failure class of a failed query (a class, never a message).
-- The pr_facts shape minus the verdict half: a close carries no
-- judgment, and the bridge's observation is the board's own.
CREATE TABLE IF NOT EXISTS issue_facts (
  board         TEXT NOT NULL,
  task_key      TEXT NOT NULL,
  issue_ref     TEXT NOT NULL,
  state         TEXT NOT NULL DEFAULT '',
  closed_at     TEXT,
  last_reported TEXT NOT NULL,
  reported_by   TEXT NOT NULL,
  error_class   TEXT NOT NULL DEFAULT '',
  PRIMARY KEY (board, task_key, issue_ref)
);
