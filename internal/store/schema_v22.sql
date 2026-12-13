-- Liaisely schema, version 22 (LIA-445): the row's reported cost.
--
-- tasks.cost is the agent's cost report for the row, in the board's
-- reporting unit (the board picks the scale — money, tokens, whatever
-- the `cost_bound` setting is expressed in): NULL while unreported.
--
-- The report arrives ON THE NOTE (the note is the evidence surface —
-- one law, documented in the quickstart): a done (a terminal move with
-- a note) or a handover note may carry the pinned `cost:` field; the
-- engine parses it in the same write transaction and stores the value.
-- The value is the row's cost SO FAR (cumulative): a later report
-- overwrites (the handover's successor reports the running total at
-- done — the rollup sums the stored value once per row).
--
-- The cost-bound mark class (the attention sweep, docs/autonomy-design.md
-- §1/§4b) reads this column; a pre-v22 DB upgrades with NULL =
-- unreported (byte-for-byte unchanged on reads).

ALTER TABLE tasks ADD COLUMN cost REAL;
