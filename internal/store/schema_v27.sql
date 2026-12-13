-- schema v27 (docs/ci-failure-wake.md, LIA-468): the check half of the
-- pr_facts row — the poller's observation of the bar check run beside the
-- state. check_name is the observed check run's name (the bar),
-- check_conclusion its gate-relevant conclusion (pending|success|failed);
-- empty in both = unobserved (a run absent from the head is no
-- observation, not a value). Orthogonal to the state/verdict/error
-- halves: the upsert preserves them, and they preserve it. Pre-v27 files
-- open clean on first serve: every existing row reads as unobserved —
-- byte-for-byte today's behavior.
ALTER TABLE pr_facts ADD COLUMN check_name TEXT NOT NULL DEFAULT '';
ALTER TABLE pr_facts ADD COLUMN check_conclusion TEXT NOT NULL DEFAULT '';
