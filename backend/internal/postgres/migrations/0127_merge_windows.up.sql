-- 0127: ADR-156 operator merge window (#5753, E115.18).
--
-- merge_windows holds one row per operator merge window: a per-(account,
-- repository, base ref) record naming ONE run-less pull request the operator
-- merges outside Fishhawk between line turns. Opening raises the D3 barrier
-- (no admission, candidate or pass start on the base); the window takes
-- effect (effective_at) once the D4 blockers clear, and while in effect it
-- is an ADR-152 D2 occupancy. It closes on the named pull request observed
-- merged or closed, on release, or on its open bound (close_reason). The
-- mergequeue README § "Operator merge window" is the contract.
--
-- At most ONE window stands (closed_at IS NULL) per base: the partial unique
-- index over COALESCE(account_id, nil UUID), so untenanted windows collide
-- instead of accumulating. account_id is NULL for the untenanted scope and is
-- written from the caller's account, never from a request body. opened_by
-- and closed_by are server-derived actor subjects.
--
-- Bounds: wait_bound_seconds runs from opened_at, open_bound_seconds from
-- effective_at. Every timestamp is the database clock (clock_timestamp()),
-- so both bounds survive a restart. wait_paged_at records the ONE overdue
-- page; it never closes the window.
--
-- last_forge_error / last_forge_error_at hold the last failed forge read of
-- the named pull request, sanitised by the server and capped at 512 bytes
-- here as a backstop; a good read clears both.
--
-- merge_queue_candidates.pass_started_at is the train pass-start marker:
-- stamped in the same transaction as a candidate's verify-trigger append and
-- read by take-effect (a verifying candidate whose pass has started blocks
-- it; a built candidate whose pass has not started does not).
--
-- RLS is OFF on merge_windows by design, as for merge_candidate_queue_entries
-- (0101), merge_dispatch_claims (0108) and merge_base_occupancies (0126):
-- every read and write scopes by account explicitly (account_id IS NOT
-- DISTINCT FROM the base's account).
--
-- Additive: one new table and one nullable column, so a reverted binary
-- ignores both.
CREATE TABLE merge_windows (
    id                  UUID        PRIMARY KEY DEFAULT gen_random_uuid(),
    account_id          UUID        NULL,
    repo                TEXT        NOT NULL CONSTRAINT merge_windows_repo_check CHECK (repo <> ''),
    base_ref            TEXT        NOT NULL CONSTRAINT merge_windows_base_ref_check CHECK (base_ref <> ''),
    pr_number           BIGINT      NOT NULL CONSTRAINT merge_windows_pr_number_check CHECK (pr_number > 0),
    pr_url              TEXT        NOT NULL CONSTRAINT merge_windows_pr_url_check CHECK (pr_url <> ''),
    installation_id     BIGINT      NULL,
    opened_by           TEXT        NOT NULL CONSTRAINT merge_windows_opened_by_check CHECK (opened_by <> ''),
    opened_at           TIMESTAMPTZ NOT NULL DEFAULT clock_timestamp(),
    wait_bound_seconds  INTEGER     NOT NULL CONSTRAINT merge_windows_wait_bound_check CHECK (wait_bound_seconds > 0),
    open_bound_seconds  INTEGER     NOT NULL CONSTRAINT merge_windows_open_bound_check CHECK (open_bound_seconds > 0),
    effective_at        TIMESTAMPTZ NULL,
    wait_paged_at       TIMESTAMPTZ NULL,
    last_forge_error    TEXT        NULL,
    last_forge_error_at TIMESTAMPTZ NULL,
    closed_at           TIMESTAMPTZ NULL,
    close_reason        TEXT        NULL CONSTRAINT merge_windows_close_reason_check
                                    CHECK (close_reason IN ('pr_merged', 'pr_closed', 'released', 'open_bound_expired')),
    closed_by           TEXT        NULL CONSTRAINT merge_windows_closed_by_check CHECK (closed_by IS NULL OR closed_by <> ''),
    merge_commit_sha    TEXT        NULL CONSTRAINT merge_windows_merge_commit_sha_check CHECK (merge_commit_sha IS NULL OR merge_commit_sha <> ''),
    -- A closed window names why, and only a closed window carries a reason.
    CONSTRAINT merge_windows_closed_reason_pair_check CHECK ((closed_at IS NULL) = (close_reason IS NULL)),
    -- A window takes effect no earlier than it opened.
    CONSTRAINT merge_windows_effective_after_open_check CHECK (effective_at IS NULL OR effective_at >= opened_at),
    -- The last forge error and its instant are written and cleared together.
    CONSTRAINT merge_windows_forge_error_pair_check CHECK ((last_forge_error IS NULL) = (last_forge_error_at IS NULL)),
    CONSTRAINT merge_windows_forge_error_len_check CHECK (last_forge_error IS NULL OR octet_length(last_forge_error) <= 512)
);

-- ADR-156 D1: at most one standing window per base.
CREATE UNIQUE INDEX merge_windows_one_standing_per_base_idx
    ON merge_windows (repo, base_ref, COALESCE(account_id, '00000000-0000-0000-0000-000000000000'::uuid))
    WHERE closed_at IS NULL;

-- The pump tick's standing-window list.
CREATE INDEX merge_windows_standing_idx ON merge_windows (opened_at) WHERE closed_at IS NULL;

ALTER TABLE merge_queue_candidates ADD COLUMN pass_started_at TIMESTAMPTZ NULL;
