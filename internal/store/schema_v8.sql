-- Liaisely schema, version 8 (M11, LIA-128): the PR-fact review verdict
-- (docs/github-integration-design.md §8).
--
-- The M9 instance: a FAIL review verdict (LIA-63) was posted as a comment
-- on the row, but the owner merged the PR before the fix landed — the
-- board had no merge-adjacent state that could tell the owner a FAIL was
-- pending. The fix rides the pr_facts store: two verdict columns beside
-- the state columns, settable through the existing report surface.
--
-- Two writers, two fields, never mixed (the §1 law, extended): the state
-- columns stay GitHub's observation (the poller and reporting agents);
-- the verdict columns are the REVIEWER AGENT's judgment — the board's own
-- poller can never write them, and a state observation never touches them
-- (orthogonal: the verdict outlives state changes, including the merge
-- that the mark is there to warn about).
--
-- Both columns are '' while no verdict has been reported. Existing rows
-- upgrade with the empty default — no verdict exists until the reviewer
-- reports one (the pre-v5 file-opens-clean gate, repeated).

ALTER TABLE pr_facts ADD COLUMN review_verdict TEXT NOT NULL DEFAULT '';
ALTER TABLE pr_facts ADD COLUMN review_note TEXT NOT NULL DEFAULT '';
