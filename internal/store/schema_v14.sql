-- Liaisely schema, version 14 (LIA-249): the task search index.
--
-- task_search is a REGULAR FTS5 virtual table (the index stores a copy
-- of the indexed text) holding one row per task, rowid = tasks.id;
-- board and key are UNINDEXED filter/join columns, never search terms;
-- text is the indexed column: title, description, and comment bodies,
-- newline-joined. Regular, not contentless (probed against the pinned
-- modernc.org/sqlite driver): a contentless table's stored columns
-- cannot be read back, so the board filter silently matches nothing,
-- and its 'delete' command corrupts the index when the rowid is
-- absent; the regular table keeps plain DELETE for the cascades.
--
-- The backfill seeds the index from every existing task; maintenance is
-- in-source: the index row commits in the same transaction as the
-- source write or delete, so the index can never drift.
CREATE VIRTUAL TABLE IF NOT EXISTS task_search USING fts5(
  board UNINDEXED,
  key UNINDEXED,
  text
);

INSERT INTO task_search (rowid, board, key, text)
SELECT t.id, t.board, t.key,
       t.title || char(10) || t.description ||
       COALESCE(char(10) || c.body, '')
FROM tasks t
LEFT JOIN (
  SELECT task_id, group_concat(body, char(10)) AS body
  FROM comments
  GROUP BY task_id
) c ON c.task_id = t.id
WHERE (SELECT count(*) FROM task_search) = 0;
