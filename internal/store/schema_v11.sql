-- Liaisely schema, version 11 (M12, LIA-218,
-- docs/autonomy-design.md §5): the awaiting-merge mark — the claim-TTL
-- exemption for rows parked on the owner's merge.
--
-- awaiting_merge_since is NULL while a row's claim runs its normal TTL. It
-- is set (to the moment the exemption began) when the row is
-- merge-waiting: an active-status row whose kind "pr" artifact's poller
-- fact observes the open state. While set, the claim does not lapse to
-- ready (the reaper skips it), and the row's representation shows
-- claim_expires_at as null — the stored expiry is kept, so when the
-- exemption ends (the fact goes terminal, or the row leaves the active
-- role) the normal TTL applies from its original value: a row whose PR
-- just merged expires on the next sweep, a row whose PR merged before the
-- TTL ran out keeps its remaining TTL.
--
-- Pre-v11 files open clean on first serve (the auto-migration gate, as in
-- v5–v10): an existing row simply starts unmarked, its claim on its
-- normal TTL.

ALTER TABLE tasks ADD COLUMN awaiting_merge_since TEXT;
