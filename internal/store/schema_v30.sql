-- schema v30 (LIA-575, the task's risk level): the agent-declared
-- risk level the auto-merge gate chain consults (owner decision
-- 2026-11-25: high forces human merge, medium requires a posted
-- review verdict, low runs the normal chain). Stored as the
-- lowercase level name; the empty string is ABSENT (pre-v30 rows by
-- construction), and absent behaves as low — a pre-v30 file opens
-- clean, byte-for-byte today's gate policy. The engine validates the
-- value on write (low|medium|high; the patch surface rejects
-- anything else with BAD_REQUEST).
ALTER TABLE tasks ADD COLUMN risk TEXT NOT NULL DEFAULT '';
