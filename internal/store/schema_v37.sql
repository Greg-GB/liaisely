-- v37 (LIA-725, the review-rules rollout R2): the PR-fact diff half —
-- the changed-file list, the diff size, and the commit authors the
-- board observes for a task's PR. The routing (review.routing) reads
-- these facts when it evaluates a row's review class; the auto-merge
-- gate's paid reads converge on them (one observation, both readers).
--
-- The half is orthogonal to the others (the pr-fact report law): a
-- diff observation writes these five columns and touches nothing else;
-- a state/verdict/check observation preserves them. Unobserved = the
-- empty/zero defaults: a row with a PR whose diff half the poller has
-- not read yet has no routing facts for the diff-touching conditions
-- (they do not fire on an unobserved half — the observation is the
-- fact).
--
-- HeadSHA is the observation's change guard: the PR's head commit at
-- the last diff read. The poller re-reads the files and the authors
-- only when the head moves (a new push) — a steady sweep spends no
-- extra GitHub calls (the design's "no new calls" law: the diff read
-- happens on the fact changing, not on the sweep ticking).
ALTER TABLE pr_facts ADD COLUMN files_json TEXT NOT NULL DEFAULT '';
ALTER TABLE pr_facts ADD COLUMN diff_files INTEGER NOT NULL DEFAULT 0;
ALTER TABLE pr_facts ADD COLUMN diff_lines INTEGER NOT NULL DEFAULT 0;
ALTER TABLE pr_facts ADD COLUMN authors_json TEXT NOT NULL DEFAULT '';
ALTER TABLE pr_facts ADD COLUMN head_sha TEXT NOT NULL DEFAULT '';
