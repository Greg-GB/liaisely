-- schema v26 (LIA-469, docs/pr-review-comments.md): the
-- pr_comment_cursors table — the PR comment surfacing's position, one
-- row per (board, task, PR ref). Per endpoint, the max GitHub comment
-- ID already surfaced (0 = unseeded: the first observation seeds the
-- position and surfaces nothing — the PR's existing history is not the
-- board's to replay). GitHub comment IDs are monotonically increasing
-- per table, so "newer than the last observed position" is an ID
-- comparison.
CREATE TABLE IF NOT EXISTS pr_comment_cursors (
  board         TEXT NOT NULL,
  task_key      TEXT NOT NULL,
  pr_ref        TEXT NOT NULL,
  issue_cursor  INTEGER NOT NULL DEFAULT 0,
  review_cursor INTEGER NOT NULL DEFAULT 0,
  updated_at    TEXT NOT NULL,
  PRIMARY KEY (board, task_key, pr_ref)
);
