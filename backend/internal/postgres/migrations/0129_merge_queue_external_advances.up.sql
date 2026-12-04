-- 0129: ADR-152 D4 external-advance record, as amended by ADR-156 D5 (#5721,
-- E115.15).
--
-- merge_queue_external_advances holds one row per observed advance of an
-- in-scope base that was NOT a queue landing: a pull request merged (or a
-- commit pushed) outside the queue while the queue owned the base, or while
-- an operator merge window was in effect on it. The server's push observer
-- writes it through mergequeue.RecordExternalAdvance; the mergequeue README
-- § "External advances" is the contract.
--
-- Identity: ONE row per (account, repository, base ref, observed tip). The
-- unique index is over COALESCE(account_id, nil UUID), so an untenanted base
-- is one scope and a replayed push (a redelivery, or a restart) writes
-- nothing (INSERT ... ON CONFLICT DO NOTHING).
--
-- account_id is NULL for the untenanted scope and is written from the base's
-- account, never from forge input. attributed_run_id names the in-account
-- run whose dispatch evidence made the attribution fishhawk; it carries NO
-- foreign key, so the record outlives a run delete (the store checks the run
-- exists in the base's account at write time). window_id names the in-effect
-- operator merge window whose OWN named pull request merged (ADR-156 D5);
-- also no foreign key.
--
-- actor is forge-derived text the server sanitises; octet_length <= 256 is
-- the backstop. attribution_basis is a closed server vocabulary (validated in
-- the store); the database only requires it non-empty. prescan_read_failed
-- names the ONE pre-scan read that failed while the other established the
-- base in scope (ownership | merge_windows); a merge_windows failure means
-- window_id could not be read, so the pair is pinned absent.
--
-- RLS is OFF by design, as for merge_base_occupancies (0126) and
-- merge_windows (0127): every read and write scopes by account explicitly
-- (account_id IS NOT DISTINCT FROM the base's account).
--
-- Additive: one new table, so a reverted binary ignores its rows.
CREATE TABLE merge_queue_external_advances (
    id                  UUID        PRIMARY KEY DEFAULT gen_random_uuid(),
    account_id          UUID        NULL,
    repo                TEXT        NOT NULL CONSTRAINT merge_queue_external_advances_repo_check CHECK (repo <> ''),
    base_ref            TEXT        NOT NULL CONSTRAINT merge_queue_external_advances_base_ref_check CHECK (base_ref <> ''),
    observed_tip_sha    TEXT        NOT NULL CONSTRAINT merge_queue_external_advances_tip_check CHECK (observed_tip_sha <> ''),
    prior_tip_sha       TEXT        NULL CONSTRAINT merge_queue_external_advances_prior_check CHECK (prior_tip_sha IS NULL OR prior_tip_sha <> ''),
    pr_number           BIGINT      NULL CONSTRAINT merge_queue_external_advances_pr_number_check CHECK (pr_number IS NULL OR pr_number > 0),
    pr_url              TEXT        NULL CONSTRAINT merge_queue_external_advances_pr_url_check CHECK (pr_url IS NULL OR pr_url <> ''),
    pushed_commit_sha   TEXT        NULL CONSTRAINT merge_queue_external_advances_pushed_check CHECK (pushed_commit_sha IS NULL OR pushed_commit_sha <> ''),
    actor               TEXT        NULL CONSTRAINT merge_queue_external_advances_actor_check
                                    CHECK (actor IS NULL OR (actor <> '' AND octet_length(actor) <= 256)),
    attribution         TEXT        NOT NULL CONSTRAINT merge_queue_external_advances_attribution_check
                                    CHECK (attribution IN ('fishhawk', 'external', 'unknown')),
    attribution_basis   TEXT        NOT NULL CONSTRAINT merge_queue_external_advances_basis_check CHECK (attribution_basis <> ''),
    attributed_run_id   UUID        NULL,
    window_id           UUID        NULL,
    prescan_read_failed TEXT        NULL CONSTRAINT merge_queue_external_advances_prescan_check
                                    CHECK (prescan_read_failed IN ('ownership', 'merge_windows')),
    delivery_id         TEXT        NULL CONSTRAINT merge_queue_external_advances_delivery_check CHECK (delivery_id IS NULL OR delivery_id <> ''),
    observed_at         TIMESTAMPTZ NOT NULL DEFAULT clock_timestamp(),
    -- A record names what advanced the base: a pull request or a pushed commit.
    CONSTRAINT merge_queue_external_advances_subject_check CHECK (pr_number IS NOT NULL OR pushed_commit_sha IS NOT NULL),
    -- Only a fishhawk attribution names a run.
    CONSTRAINT merge_queue_external_advances_run_check CHECK (attributed_run_id IS NULL OR attribution = 'fishhawk'),
    -- A failed window read cannot name a window.
    CONSTRAINT merge_queue_external_advances_window_read_check
        CHECK (prescan_read_failed IS DISTINCT FROM 'merge_windows' OR window_id IS NULL)
);

-- ADR-152 D4 dedup identity: one record per (account, repo, base, tip).
CREATE UNIQUE INDEX merge_queue_external_advances_identity_idx
    ON merge_queue_external_advances (COALESCE(account_id, '00000000-0000-0000-0000-000000000000'::uuid), repo, base_ref, observed_tip_sha);

-- The queue read's newest-first list per base.
CREATE INDEX merge_queue_external_advances_base_idx
    ON merge_queue_external_advances (repo, base_ref, observed_at DESC);
