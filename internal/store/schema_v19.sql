-- Liaisely schema, version 19 (M13, LIA-367): the last-gate-refusal
-- mark (tasks.last_gate_refusal).
--
-- last_gate_refusal is the auto-merge policy's last refusal reason for
-- a row: the refusing gate's reason string from the row's last sweep
-- (the gate chain in internal/ghpoll/policy.go). It is the board-visible
-- trace of why a row waits in the owner's merge queue (rendered beside
-- the awaiting-merge mark on the board page) instead of living only in
-- the policy's debug log on the deploy host. The policy's sweep writes
-- it only when the stored reason changes (the no-churn law: identical
-- sweeps write nothing, so no version churn); the merge act and leaving
-- the active role clear it. Board-written system data, never agent-set
-- (the write is the engine's RecordGateRefusal path alone).
--
-- Nullable, no backfill: every pre-v19 row reads as "no refusal" by
-- construction (NULL).

ALTER TABLE tasks ADD COLUMN last_gate_refusal TEXT;
