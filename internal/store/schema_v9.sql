-- Liaisely schema, version 9 (M11, LIA-129): per-board agent liveness —
-- the multi-board roster.
--
-- The agents table is server-wide configuration: capabilities, personal
-- tokens, the global first/last seen. A board's membership and liveness
-- are facts about that board: one row per (board, agent), stamped by every
-- request the agent makes to it (the per-board touch). The board-scoped
-- roster (who?board=) and the dispatcher's R4 wake read this table — a
-- wake on one board routes to that board's live agents, never across
-- boards.
--
-- The seed: every pre-existing (board, agent) pair inherits the agent's
-- GLOBAL last_seen. A single-board-era deployment keeps today's behavior
-- at t0 (every agent is a member of every board it existed with, with
-- today's liveness); the per-board touches written after the upgrade then
-- refine each row, and a board created later starts empty (an agent joins
-- it on its first request).

CREATE TABLE IF NOT EXISTS board_agents (
  board      TEXT NOT NULL,
  name       TEXT NOT NULL,
  last_touch TEXT NOT NULL,
  PRIMARY KEY (board, name)
);

INSERT OR IGNORE INTO board_agents (board, name, last_touch)
SELECT b.key, a.name, a.last_seen
FROM agents a, boards b;
