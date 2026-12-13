-- schema v33: the board-scoped document entity
-- (docs/document-sharing-design.md, LIA-677).
--
-- documents — one row per live document. The key is "DOC-<id>", the
-- documents sequence's own numbering (distinct from the task key space,
-- which rides the board's key_prefix). AUTOINCREMENT is the law: a
-- deleted key is never reused, so "the key is unusable afterwards"
-- (deletion is a revision) is a property of the sequence, not a check.
--
-- doc_revisions — the append-only revision log: one record per
-- create/update/transfer/delete (version, sha256 of the stored body
-- bytes, actor, note, at). The document's current sha is the latest
-- revision's sha. The log is the audit: a deleted document's body
-- stays in it (deletion is never erasure), and a title-only revision
-- keeps the body's sha with its note as the explanation.
--
-- A pre-v33 DB opens clean on first serve: no documents exist until
-- one is created — byte-for-byte today's board.

CREATE TABLE IF NOT EXISTS documents (
  id           INTEGER PRIMARY KEY AUTOINCREMENT,
  board        TEXT NOT NULL REFERENCES boards(key),
  key          TEXT NOT NULL,
  title        TEXT NOT NULL,
  body         TEXT NOT NULL,
  sha          TEXT NOT NULL,
  owner        TEXT NOT NULL,
  labels_json  TEXT NOT NULL DEFAULT '[]',
  version      INTEGER NOT NULL DEFAULT 1,
  created_by   TEXT NOT NULL,
  updated_by   TEXT NOT NULL,
  created_at   TEXT NOT NULL,
  updated_at   TEXT NOT NULL,
  UNIQUE (board, key)
);
CREATE INDEX IF NOT EXISTS idx_documents_board ON documents(board);

CREATE TABLE IF NOT EXISTS doc_revisions (
  id        INTEGER PRIMARY KEY AUTOINCREMENT,
  board     TEXT NOT NULL,
  doc_id    INTEGER NOT NULL REFERENCES documents(id),
  version   INTEGER NOT NULL,
  sha       TEXT NOT NULL,
  actor     TEXT NOT NULL,
  note      TEXT NOT NULL DEFAULT '',
  at        TEXT NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_doc_revisions_doc   ON doc_revisions(doc_id);
CREATE INDEX IF NOT EXISTS idx_doc_revisions_board ON doc_revisions(board);
