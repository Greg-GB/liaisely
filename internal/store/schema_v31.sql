-- schema v31: the late-hold observation half on pr_facts (M14, LIA-613):
-- the no-auto label's appearance AFTER the first green sweep, the engine
-- twin of the prose-only no-auto-at-creation law (AGENTS.md verification
-- convention 5; the #326/#330 incidents in docs/rulebook-history.md).
--
-- no_auto_pr_label / no_auto_row_label: the label's two faces as the
-- poller observed them at the last state observation of an open PR
-- (booleans — the poller applies its configured label name; the engine
-- never learns the name). Current-value halves: a new state
-- observation overwrites them.
-- first_green_at: the first bar-check success observation (sticky).
-- label_at_first_green: the face snapshot beside it (both faces absent
-- at first green = 0).
-- late_hold_at: the appearance episode — first green recorded, the
-- label absent at first green, present on a later sweep (sticky; one
-- episode per PR row). The attention sweep marks the row from this
-- column; the mark clears when the PR goes terminal or the row leaves
-- the active role.
ALTER TABLE pr_facts ADD COLUMN no_auto_pr_label INTEGER NOT NULL DEFAULT 0;
ALTER TABLE pr_facts ADD COLUMN no_auto_row_label INTEGER NOT NULL DEFAULT 0;
ALTER TABLE pr_facts ADD COLUMN first_green_at TEXT;
ALTER TABLE pr_facts ADD COLUMN label_at_first_green INTEGER NOT NULL DEFAULT 0;
ALTER TABLE pr_facts ADD COLUMN late_hold_at TEXT;
