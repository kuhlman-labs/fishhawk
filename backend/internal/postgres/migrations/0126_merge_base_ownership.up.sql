-- 0126: ADR-152 D1-D2 base ownership (#4832, E97.5).
--
-- merge_base_occupancies holds one row per run whose merge dispatch claim
-- (merge_dispatch_claims, 0108) is bound to a base: the run OCCUPIES that
-- (account, repo, base_ref) until its dispatch is observed merged or closed,
-- or a first dispatch's typed refusal ends it. mergequeue.ClaimMergeDispatchAt
-- writes it in the SAME transaction as the claim, under the per-base advisory
-- lock; admission refuses an occupied base (mergequeue README § "Base
-- ownership").
--
-- account_id is NULL for the untenanted scope. It is written from
-- runs.account_id inside the claim transaction, never from caller input.
--
-- occupied_since is kept across re-claims of the same base. uncertain_at is
-- set when the dispatch outcome is uncertain (dispatch_failed, an orphan
-- release); an uncertain occupancy never moves to another repo or base.
--
-- RLS is OFF by design, as for merge_candidate_queue_entries (0101) and
-- merge_dispatch_claims (0108): every read and write scopes by account
-- explicitly (account_id IS NOT DISTINCT FROM the base's account). The table
-- carries no free-text column.
--
-- path mirrors merge_dispatch_claims.path so both widen together.
--
-- Additive: one new table, so a reverted binary ignores its rows.
CREATE TABLE merge_base_occupancies (
    run_id         UUID        PRIMARY KEY REFERENCES runs (id) ON DELETE CASCADE,
    account_id     UUID        NULL,
    repo           TEXT        NOT NULL CHECK (repo <> ''),
    base_ref       TEXT        NOT NULL CHECK (base_ref <> ''),
    path           TEXT        NOT NULL CHECK (path IN ('inline', 'delegated', 'queue')),
    head_sha       TEXT        NOT NULL CHECK (head_sha <> ''),
    occupied_since TIMESTAMPTZ NOT NULL DEFAULT clock_timestamp(),
    claimed_at     TIMESTAMPTZ NOT NULL,
    uncertain_at   TIMESTAMPTZ NULL
);

CREATE INDEX merge_base_occupancies_base_idx ON merge_base_occupancies (repo, base_ref, account_id);
