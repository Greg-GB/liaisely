-- Liaisely schema, version 5 (M8 D5, LIA-10): task artifact references.
--
-- The loop is PR-centric, but the PR number travelled only in comment text
-- and evidence notes (comment archaeology). Artifacts give a task a
-- structured reference to its deliverable — kind/ref/url/note, written
-- through the patch surface, assignee-gated — that the board can query
-- and render (board page, export, MCP context pack).
--
-- Same shape as labels_json: a JSON array column, '[]' by default, so a
-- pre-v5 file opens clean on first serve (the v4 auto-migration gate,
-- repeated here).

ALTER TABLE tasks ADD COLUMN artifacts_json TEXT NOT NULL DEFAULT '[]';
