-- schema v28 (LIA-464, process liveness): host + pid on the agents
-- table. The agent CLI registers its own host:pid with the claim /
-- heartbeat traffic (opt-in: a client that sends neither, the columns stay '' / 0 and
-- the liveness law is byte-for-byte today's touch-based reading). The
-- board probes the PID only when the registered host is the board's own
-- host (a single-container deployment): a dead PID may advance a
-- lapse (the reaper reaps the claim now), never extend one; the TTL
-- remains the arbiter.
ALTER TABLE agents ADD COLUMN host TEXT NOT NULL DEFAULT '';
ALTER TABLE agents ADD COLUMN pid INTEGER NOT NULL DEFAULT 0;
