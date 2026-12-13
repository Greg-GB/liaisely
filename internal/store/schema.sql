-- Liaisely schema, version 1.
--
-- Conventions:
--   * timestamps are UTC RFC3339Nano TEXT; the server clock is the only clock
--   * JSON columns (labels, data) are stored as TEXT and decoded by the store
--   * task keys are "<board key_prefix>-<task id>", unique per board
--   * events.seq is GLOBAL (across boards) and strictly monotonic — it is the
--     long-poll cursor and the export/backup parity anchor

-- schema_version is created and maintained by store.Migrate, not here.

CREATE TABLE IF NOT EXISTS boards (
  id            INTEGER PRIMARY KEY AUTOINCREMENT,
  key           TEXT NOT NULL UNIQUE,
  name          TEXT NOT NULL,
  key_prefix    TEXT NOT NULL DEFAULT 'LIA',
  workflow_json TEXT NOT NULL,
  created_at    TEXT NOT NULL
);

CREATE TABLE IF NOT EXISTS tasks (
  id               INTEGER PRIMARY KEY AUTOINCREMENT,
  board            TEXT NOT NULL REFERENCES boards(key),
  key              TEXT NOT NULL,
  title            TEXT NOT NULL,
  description      TEXT NOT NULL DEFAULT '',
  status           TEXT NOT NULL,
  priority         INTEGER NOT NULL DEFAULT 2,
  assignee         TEXT NOT NULL DEFAULT '',
  reviewer         TEXT NOT NULL DEFAULT '',
  labels_json      TEXT NOT NULL DEFAULT '[]',
  parent_id        INTEGER REFERENCES tasks(id) ON DELETE SET NULL,
  claim_expires_at TEXT,
  -- set only while the task sits in the blocked role:
  blocked_status   TEXT,
  blocked_reason   TEXT,
  created_by       TEXT NOT NULL,
  updated_by       TEXT NOT NULL,
  a2a_id           TEXT UNIQUE,
  created_at       TEXT NOT NULL,
  updated_at       TEXT NOT NULL,
  version          INTEGER NOT NULL DEFAULT 1,
  UNIQUE (board, key)
);

CREATE INDEX IF NOT EXISTS idx_tasks_board_status ON tasks(board, status);
CREATE INDEX IF NOT EXISTS idx_tasks_assignee     ON tasks(assignee);
CREATE INDEX IF NOT EXISTS idx_tasks_parent       ON tasks(parent_id);
CREATE INDEX IF NOT EXISTS idx_tasks_claim        ON tasks(status, claim_expires_at);

-- Dependencies (blocked_by). blocker_key is a task key in the SAME board.
CREATE TABLE IF NOT EXISTS task_blockers (
  task_id     INTEGER NOT NULL REFERENCES tasks(id) ON DELETE CASCADE,
  blocker_key TEXT NOT NULL,
  PRIMARY KEY (task_id, blocker_key)
);
CREATE INDEX IF NOT EXISTS idx_blockers_blocker ON task_blockers(blocker_key);

CREATE TABLE IF NOT EXISTS comments (
  id         INTEGER PRIMARY KEY AUTOINCREMENT,
  task_id    INTEGER NOT NULL REFERENCES tasks(id) ON DELETE CASCADE,
  author     TEXT NOT NULL,
  body       TEXT NOT NULL,
  at         TEXT,
  created_at TEXT NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_comments_task ON comments(task_id);

CREATE TABLE IF NOT EXISTS events (
  seq       INTEGER PRIMARY KEY,
  board     TEXT NOT NULL,
  task_id   INTEGER,
  kind      TEXT NOT NULL,
  actor     TEXT NOT NULL,
  data_json TEXT NOT NULL DEFAULT '{}',
  at        TEXT NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_events_board_seq ON events(board, seq);

CREATE TABLE IF NOT EXISTS agents (
  name              TEXT PRIMARY KEY,
  capabilities_json TEXT NOT NULL DEFAULT '[]',
  first_seen        TEXT NOT NULL,
  last_seen         TEXT NOT NULL
);
