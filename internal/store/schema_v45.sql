-- v45: the forge-side review request.
-- The last observed requested-reviewer set on an open PR rides the
-- fact row as a JSON array of the forge logins ('' = never observed =
-- every historical row, byte-for-byte today's fact shape; an empty
-- array = observed, no reviewers requested). The engine diffs the
-- observed set against the stored one and wakes each newly added
-- registered board agent once (the review-request wake); the stored
-- set is the transition-dedupe anchor — a re-poll without a change
-- wakes nothing, and a removal followed by a re-request re-arms.
ALTER TABLE pr_facts ADD COLUMN requested_reviewers_json TEXT NOT NULL DEFAULT '';