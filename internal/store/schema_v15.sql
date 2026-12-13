-- Liaisely schema, version 15 (M12 #3, LIA-153,
-- docs/product-perimeter.md §5): the public auth (mode B) tables — the
-- account (owner/operator) store and per-board membership.
--
-- accounts: the mode B human principal. A personal bearer token
-- (hash-stored, printed exactly once) authenticates the caller as this
-- account with the identity LOCKED — the token IS the identity, exactly
-- like a per-agent token. An account takes no part in liveness (it is a
-- human, not a worker: no agents-table row is created for it) and is NOT
-- a board-wide operator (the engine's operator-bypass law reads the
-- agents table; the account's authority is per-board, below).
CREATE TABLE IF NOT EXISTS accounts (
  name            TEXT PRIMARY KEY,
  token_hash      TEXT,
  token_issued_at TEXT,
  created_at      TEXT NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_accounts_token ON accounts (token_hash);

-- board_owners: per-board membership (mode B): which account created
-- which board — and thereby which agent tokens it issues (the token
-- routes' per-board ACL). One owner per board, set at board creation by
-- the engine. A board WITHOUT a row here is a mode A board (shared-token
-- managed) — which is what makes a no-account deployment byte-for-byte
-- mode A: zero accounts, zero ownership rows, every path as today.
CREATE TABLE IF NOT EXISTS board_owners (
  board      TEXT PRIMARY KEY,
  owner      TEXT NOT NULL,
  created_at TEXT NOT NULL
);
