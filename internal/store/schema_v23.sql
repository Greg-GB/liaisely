-- Liaisely schema, version 23 (LIA-446): the board membership tiers.
--
-- board_members generalizes the per-board ownership (v15 board_owners):
-- each row is one member of a board, in one of the three tiers.
--   owner  — today's mode B law: everything (the token management, the
--            workflow edit, the board delete, the member management);
--   editor — the board work verbs (create, comment, the status moves,
--            the claim, the handover) plus every read;
--   viewer — the reads only: the same board-scoped reads the owner has,
--            byte-for-byte (task/comments/digest/report/ask/events, the
--            monitoring reads with ?board=).
-- A board with ZERO member rows is a mode A board — byte-for-byte as
-- before the tiers (no gate, no owner, no members in the board JSON).
--
-- Exactly ONE owner row per board: the engine records it at board
-- creation; a re-set replaces it (the operator's explicit act). The
-- management routes (the owner's act) create and remove the editor and
-- viewer rows only — the owner row is never managed (transfer is out of
-- scope). The v15 board_owners table is copied into board_members (as
-- owner rows) and dropped in migrateV23; a pre-v23 DB opens clean.

CREATE TABLE IF NOT EXISTS board_members (
  board      TEXT NOT NULL,
  member     TEXT NOT NULL,
  role       TEXT NOT NULL CHECK (role IN ('owner', 'editor', 'viewer')),
  created_at TEXT NOT NULL,
  PRIMARY KEY (board, member)
);

CREATE INDEX IF NOT EXISTS idx_board_members_member ON board_members (member);
