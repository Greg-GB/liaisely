-- v35 (LIA-681): the thread-read watermark. A read of a task's thread by
-- a named agent records how far the read saw (the highest comment id).
-- The attention projection consumes it: a @mention is seen when the
-- mentioned agent's watermark reaches the mention's comment — the read
-- is the acknowledgment (a post-merge verdict needs a look, not a
-- reply). Monotonic per (task, agent): a re-read never moves it back.
CREATE TABLE IF NOT EXISTS thread_reads (
  task_id    INTEGER NOT NULL REFERENCES tasks(id) ON DELETE CASCADE,
  actor      TEXT    NOT NULL,
  comment_id INTEGER NOT NULL DEFAULT 0,
  at         TEXT    NOT NULL,
  PRIMARY KEY (task_id, actor)
);
