-- Liaisely schema, version 2 (M2).
--
-- Adds the A2A join table: the A2A id space (task UUIDs, context IDs,
-- A2A-side state) next to the board's task rows. The tasks.a2a_id column
-- already exists from v1; this table carries the rest. See a2a.go for the
-- design rationale.

CREATE TABLE IF NOT EXISTS a2a_tasks (
  a2a_id       TEXT PRIMARY KEY,
  context_id   TEXT NOT NULL,
  board        TEXT NOT NULL REFERENCES boards(key),
  task_key     TEXT NOT NULL,
  status_state TEXT NOT NULL,   -- A2A task state, e.g. TASK_STATE_WORKING
  status_at    TEXT NOT NULL,   -- UTC RFC3339Nano
  user_message TEXT NOT NULL,   -- JSON a2a.Message (the original request)
  history_json TEXT NOT NULL DEFAULT '[]',
  version      INTEGER NOT NULL DEFAULT 1,
  created_at   TEXT NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_a2a_context ON a2a_tasks(context_id);
CREATE INDEX IF NOT EXISTS idx_a2a_state   ON a2a_tasks(status_state, status_at);
