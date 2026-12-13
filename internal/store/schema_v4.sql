-- Liaisely schema, version 4 (M7 D4, plan M7 §4.5): the events seq
-- high-water mark.
--
-- Retention compaction (D4) deletes OLD rows from the hot events table.
-- The seq allocator must never hand out a seq that was deleted: events.seq
-- is GLOBAL and strictly monotonic — the long-poll cursor and the
-- backup-parity anchor (invariant §2.4). The pre-D4 allocator
-- (MAX(hot seq) + 1) is not delete-safe: after a compaction, a fresh event
-- would reuse an archived seq and the replay union would overlap.
--
-- seq_meta holds the highest seq ever allocated. AppendEvent takes
-- MAX(counter, hot max) + 1 inside its write transaction and advances the
-- counter in the same transaction — the single-writer (BEGIN IMMEDIATE)
-- ordering makes this race-free. The table is deliberately generic
-- (key/value) so later durable counters have a home without another
-- migration.

CREATE TABLE IF NOT EXISTS seq_meta (
  key   TEXT PRIMARY KEY,
  value INTEGER NOT NULL
);
INSERT OR IGNORE INTO seq_meta (key, value)
  VALUES ('events_seq', (SELECT COALESCE(MAX(seq), 0) FROM events));
