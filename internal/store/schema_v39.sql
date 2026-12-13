-- schema v39 (the note entity, LIA-748 PR 1): the board-scoped note —
-- the engine-authored, append-only record of a done task. The provenance
-- law: a note is written by the board actor inside the done move's
-- transaction (the note exists iff the move exists), never updated,
-- never deleted — distinct from the document (DOC-), which is
-- owner-authored, versioned, sha-pinned, and mutable. The two
-- provenances stay separate entities.
--
-- Shape: one row per done task (the UNIQUE board+task_key — done is
-- terminal-final, so one note per task, ever; a cancellation writes no
-- note). The key is "NT-<id>", the notes sequence's own numbering
-- (distinct from the task key space, like the documents sequence).
-- Body is the rendered note (markdown — its own canonical form); Sha is
-- the sha256 of the exact stored body bytes (the byte-stable rendering
-- law: the same state + the same anchor re-render to identical bytes,
-- and the sha is the pin that catches a drift).
--
-- No revision log (there is no revision — the row is the log), no
-- search index (the read surface is list/get; the briefing's delivery
-- is a ranked scan of the board's recent notes, not a query), no owner
-- (the engine is the single author).
CREATE TABLE IF NOT EXISTS notes (
    id          INTEGER PRIMARY KEY AUTOINCREMENT,
    board       TEXT NOT NULL,
    key         TEXT NOT NULL,
    task_key    TEXT NOT NULL,
    title       TEXT NOT NULL,
    body        TEXT NOT NULL,
    sha         TEXT NOT NULL,
    created_by  TEXT NOT NULL,
    created_at  TEXT NOT NULL,
    UNIQUE (board, key),
    UNIQUE (board, task_key)
);
CREATE INDEX IF NOT EXISTS idx_notes_board ON notes (board, id);
