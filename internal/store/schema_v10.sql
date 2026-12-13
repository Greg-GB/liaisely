-- Liaisely schema, version 10 (M11, LIA-127,
-- docs/autonomy-design.md §2 fear 3): the task's declared scope —
-- the path globs its work is allowed to touch.
--
-- The loop is scope-blind today: nothing stops an agent's PR from
-- touching paths outside the task's scope, and the no-new-deps and
-- wire-contract laws (go.mod, go.sum, openapi.json) are prose. paths_json
-- makes the scope task data: a JSON array of repo-relative globs ('[]'
-- = the default scope: the whole repo minus the protected trio), written
-- at creation or through the patch surface (assignee only — the
-- declaration is a claim about one's own work, like artifacts), and
-- carried to CI in the PR body's pinned Scope: line (GitHub cannot
-- reach the board; the check that diffs the PR's changed files against
-- the declaration is a separate, non-blocking workflow — the red is the
-- signal feeding the owner's queue, not a gate on the standing bar).
--
-- Same shape as labels_json: a JSON array column, '[]' by default, so a
-- pre-v10 file opens clean on first serve (the auto-migration gate, as in v5).

ALTER TABLE tasks ADD COLUMN paths_json TEXT NOT NULL DEFAULT '[]';
