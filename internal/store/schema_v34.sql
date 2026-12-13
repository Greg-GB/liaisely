-- Liaisely schema, version 34 (LIA-679): the document references and
-- the document search index.
--
-- documents.refs_json — the document's structured refs list: same-board
-- task keys (the reverse of the task->document artifact reference).
-- Validated at the document's create/update (the engine refuses a
-- dangling ref at write); the store stores what it is given.
--
-- doc_search is a REGULAR FTS5 virtual table (the task_search idiom,
-- v14) holding one row per document, rowid = documents.id; board and
-- key are UNINDEXED filter/join columns, never search terms; text is
-- the indexed column: title and body, newline-joined. Regular, not
-- contentless (the v14 finding: a contentless table's stored columns
-- cannot be read back, and its 'delete' command corrupts the index
-- when the rowid is absent). The backfill seeds the index from every
-- existing document; maintenance is in-source: the index row commits
-- in the same transaction as the source write or delete, so the index
-- can never drift.
ALTER TABLE documents ADD COLUMN refs_json TEXT NOT NULL DEFAULT '[]';

CREATE VIRTUAL TABLE IF NOT EXISTS doc_search USING fts5(
  board UNINDEXED,
  key UNINDEXED,
  text
);

INSERT INTO doc_search (rowid, board, key, text)
SELECT id, board, key, title || char(10) || body
FROM documents
WHERE (SELECT count(*) FROM doc_search) = 0;
