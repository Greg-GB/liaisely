-- schema v43 (layer 2 of the forge law — the Gitea observation's
-- fact-repo column): the observed forge's repo identity for Gitea
-- observations (pi's note 2 on the forge-law thread: making the
-- forge explicit on the fact hardens it against a same-numbered
-- GitHub collision). '' = unrecorded: the GitHub observations (the
-- single-forge construction, every historical row) read byte-for-byte
-- as today, and the wire omits the field when empty. Poller-written on
-- a Gitea state observation; the engine preserves the stamp across
-- every other report (the orthogonality law).
ALTER TABLE pr_facts ADD COLUMN repo TEXT NOT NULL DEFAULT '';