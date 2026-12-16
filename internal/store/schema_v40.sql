-- schema v40 (the board's GitHub repo binding): the boards row carries
-- the repo the board's PR artifacts are observed against when the
-- artifact itself carries no URL — the board-level binding between the
-- deployment's credential reach and each board's repos. Empty string =
-- unset: the deployment's LIAISELY_GITHUB_REPO answers (the single-repo
-- construction, byte-for-byte). An artifact whose URL names a github.com
-- PR still outranks this binding (the per-artifact identity, the
-- cross-repo construction); the binding is the URL-less fallback, read
-- LIVE per observation (no restart to repoint a board).
ALTER TABLE boards ADD COLUMN github_repo TEXT NOT NULL DEFAULT '';