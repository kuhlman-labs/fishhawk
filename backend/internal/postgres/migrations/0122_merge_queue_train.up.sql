-- 0122: the persisted state of ADR-150's speculative merge train (#5646,
-- ADR-150 D2, D4, D6, D7). backend/internal/mergequeue is the only reader and
-- writer; its README ("Train") is the contract. Persistence only: nothing in
-- this migration's change builds a candidate or calls the forge.
--
-- Two per-entry columns on merge_candidate_queue_entries and four tables.
-- The entries table keeps its 0101 tenancy (no account_id, no RLS; the store
-- joins runs.account_id). The four new tables carry 0121's tenancy pattern
-- exactly: a nullable account_id, uniqueness over COALESCE(account_id, the
-- nil UUID) so untenanted rows collide instead of accumulating, and the
-- 0089/0121 tenant-isolation policy. account_id IS NULL rows stay visible
-- (the untenanted window) and an unset/empty app.account_id fails CLOSED to
-- NULL-account rows only. FORCE is required because the application connects
-- as the table owner; the 0057 superuser caveat applies unchanged, so every
-- base-keyed mergequeue train statement also carries an explicit account
-- predicate (the by-reference candidate methods key on the candidate id; see
-- the mergequeue README's "Tenancy" and "Residuals").
--
-- Every row here is derived operational state, NOT a chain fact: the audit
-- rows a train writes (merge_queue_candidate_invalidated and the later E115
-- rows) live on audit_entries. ON DELETE CASCADE from runs and entries, so
-- deleting a run is never blocked by its train rows.

-- merge_candidate_queue_entries.train_conflict_at is the D6 train-conflict
-- hold: set when the entry's candidate conflicted with its predecessor
-- candidate C(k-1). A held entry KEEPS its queue position, is skipped by the
-- derived train (never a slot, never a predecessor), and is cleared when an
-- entry ahead of it in queue order settles.
--
-- merge_candidate_queue_entries.train_barrier is the D2 train barrier: the
-- reason the entry truncates the train (an entry with no verify command has
-- no candidate verdict to build on). NULL = no barrier; the store's closed
-- vocabulary is mergequeue's.
--
-- Additive: two nullable columns, so a reverted binary keeps processing rows
-- that carry them.
ALTER TABLE merge_candidate_queue_entries
    ADD COLUMN train_conflict_at TIMESTAMPTZ NULL,
    ADD COLUMN train_barrier     TEXT        NULL
        CONSTRAINT merge_candidate_queue_entries_train_barrier_check
        CHECK (train_barrier IS NULL OR train_barrier <> '');

-- merge_queue_trains: one row per (account, repository, base ref) whose train
-- has ever held state. revision is the train revision (D7): bumped whenever
-- the derived slot list changes or a candidate is invalidated; a builder's
-- create made against an older revision is refused. stopped and its stop_*
-- columns are the persisted D6 stop (it survives a restart because it is a
-- row); resumed_* is the operator resume record, and a resume RETAINS the
-- stop columns as history. capability_outcome is the last candidate-pass
-- capability outcome on this base (D1's per-repository clamp reads the newest
-- across the repository's bases). A base with no row is the depth-1 fast
-- path: no train state is read or written.
CREATE TABLE merge_queue_trains (
    id                     UUID        PRIMARY KEY DEFAULT gen_random_uuid(),
    account_id             UUID,
    repo                   TEXT        NOT NULL CONSTRAINT merge_queue_trains_repo_check CHECK (repo <> ''),
    base_ref               TEXT        NOT NULL CONSTRAINT merge_queue_trains_base_ref_check CHECK (base_ref <> ''),
    revision               BIGINT      NOT NULL DEFAULT 0 CONSTRAINT merge_queue_trains_revision_check CHECK (revision >= 0),
    stopped                BOOLEAN     NOT NULL DEFAULT false,
    stopped_at             TIMESTAMPTZ NULL,
    stop_reason            TEXT        NULL,
    stop_detail            TEXT        NULL,
    resumed_at             TIMESTAMPTZ NULL,
    resumed_by             TEXT        NULL,
    resume_reason          TEXT        NULL,
    capability_outcome     TEXT        NULL,
    capability_recorded_at TIMESTAMPTZ NULL,
    created_at             TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at             TIMESTAMPTZ NOT NULL DEFAULT now(),
    -- A stopped train names when and why it stopped.
    CONSTRAINT merge_queue_trains_stop_check
        CHECK (NOT stopped OR (stopped_at IS NOT NULL AND COALESCE(stop_reason, '') <> '')),
    -- The operator resume record is whole or absent.
    CONSTRAINT merge_queue_trains_resume_check
        CHECK ((resumed_at IS NULL) = (resumed_by IS NULL) AND (resumed_by IS NULL OR resumed_by <> '')),
    -- A capability outcome is one of the two D1 outcomes and carries its stamp.
    CONSTRAINT merge_queue_trains_capability_check
        CHECK ((capability_outcome IS NULL) = (capability_recorded_at IS NULL)
               AND (capability_outcome IS NULL OR capability_outcome IN ('present', 'absent')))
);

CREATE UNIQUE INDEX merge_queue_trains_key_idx ON merge_queue_trains
    (repo, base_ref, COALESCE(account_id, '00000000-0000-0000-0000-000000000000'::uuid));

CREATE TRIGGER merge_queue_trains_set_updated_at
    BEFORE UPDATE ON merge_queue_trains
    FOR EACH ROW EXECUTE FUNCTION fishhawk_set_updated_at();

-- merge_queue_candidates: one row per speculative candidate C(k) (D7). id is
-- the immutable candidate identity (the branch fishhawk-queue/<base>/<id>
-- derives from it); train_revision is the CREATION revision and is never
-- rewritten. predecessor_candidate_id is an identity record with no FK, so a
-- cascading run delete is never blocked; position 1 builds on the base tip B
-- (predecessor_sha / predecessor_tree_sha), every later position on C(k-1).
-- candidate_sha / candidate_tree_sha are set when built.
--
-- admission_epoch is ADR-150 D7's fence: every candidate result (built,
-- verdict, test-merge wait, reservation) commits by compare-and-swap on the
-- candidate id, its from-state AND candidate.admission_epoch =
-- entry.admission_epoch. Admission (AdmitNext's promotion to live and its
-- stale re-claim) bumps the entry's epoch and REBINDS its live candidates'
-- admission_epoch in the same transaction, so a commit carrying the pre-bump
-- epoch changes nothing while a candidate built while its entry was held
-- still commits after admission.
--
-- At most ONE live (building, verifying, passed or failed) candidate per
-- entry, the partial unique index below. invalidated and landed are terminal.
CREATE TABLE merge_queue_candidates (
    id                         UUID        PRIMARY KEY DEFAULT gen_random_uuid(),
    account_id                 UUID,
    train_id                   UUID        NOT NULL REFERENCES merge_queue_trains (id) ON DELETE CASCADE,
    entry_id                   UUID        NOT NULL REFERENCES merge_candidate_queue_entries (id) ON DELETE CASCADE,
    run_id                     UUID        NOT NULL REFERENCES runs (id) ON DELETE CASCADE,
    position                   INT         NOT NULL CONSTRAINT merge_queue_candidates_position_check CHECK (position BETWEEN 1 AND 8),
    train_revision             BIGINT      NOT NULL CONSTRAINT merge_queue_candidates_train_revision_check CHECK (train_revision >= 0),
    admission_epoch            BIGINT      NOT NULL CONSTRAINT merge_queue_candidates_admission_epoch_check CHECK (admission_epoch >= 0),
    predecessor_candidate_id   UUID        NULL,
    predecessor_sha            TEXT        NOT NULL CONSTRAINT merge_queue_candidates_predecessor_sha_check CHECK (predecessor_sha <> ''),
    predecessor_tree_sha       TEXT        NOT NULL CONSTRAINT merge_queue_candidates_predecessor_tree_check CHECK (predecessor_tree_sha <> ''),
    head_sha                   TEXT        NOT NULL CONSTRAINT merge_queue_candidates_head_check CHECK (head_sha <> ''),
    candidate_sha              TEXT        NULL,
    candidate_tree_sha         TEXT        NULL,
    verify_config              TEXT        NOT NULL CONSTRAINT merge_queue_candidates_verify_config_check CHECK (verify_config <> ''),
    state                      TEXT        NOT NULL DEFAULT 'building' CONSTRAINT merge_queue_candidates_state_check
                                           CHECK (state IN ('building', 'verifying', 'passed', 'failed', 'invalidated', 'landed')),
    verdict_reused             BOOLEAN     NOT NULL DEFAULT false,
    invalidation_cause         TEXT        NULL,
    invalidated_at             TIMESTAMPTZ NULL,
    test_merge_wait_started_at TIMESTAMPTZ NULL,
    created_at                 TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at                 TIMESTAMPTZ NOT NULL DEFAULT now(),
    -- Position 1 builds on the base; every later position names C(k-1).
    CONSTRAINT merge_queue_candidates_predecessor_check
        CHECK ((position = 1) = (predecessor_candidate_id IS NULL)),
    -- The built pair is whole or absent, and never empty.
    CONSTRAINT merge_queue_candidates_built_pair_check
        CHECK ((candidate_sha IS NULL) = (candidate_tree_sha IS NULL)
               AND (candidate_sha IS NULL OR (candidate_sha <> '' AND candidate_tree_sha <> ''))),
    -- Only a building (or a since-invalidated) candidate may be unbuilt.
    CONSTRAINT merge_queue_candidates_built_state_check
        CHECK (state IN ('building', 'invalidated') OR candidate_sha IS NOT NULL),
    -- invalidated_at is set exactly when the candidate is invalidated.
    CONSTRAINT merge_queue_candidates_invalidated_check
        CHECK ((state = 'invalidated') = (invalidated_at IS NOT NULL)),
    -- An invalidated candidate names its D4 cause, and only it carries one.
    CONSTRAINT merge_queue_candidates_invalidation_cause_check
        CHECK ((invalidated_at IS NULL) = (invalidation_cause IS NULL)
               AND (invalidation_cause IS NULL OR invalidation_cause <> ''))
);

-- At most one LIVE candidate per entry.
CREATE UNIQUE INDEX merge_queue_candidates_live_entry_idx
    ON merge_queue_candidates (entry_id) WHERE state IN ('building', 'verifying', 'passed', 'failed');

-- The per-train live-candidate read (the invalidation pool and the d cap).
CREATE INDEX merge_queue_candidates_train_state_idx
    ON merge_queue_candidates (train_id, state);

CREATE TRIGGER merge_queue_candidates_set_updated_at
    BEFORE UPDATE ON merge_queue_candidates
    FOR EACH ROW EXECUTE FUNCTION fishhawk_set_updated_at();

-- merge_queue_verdicts: verdict reuse (D7). A verdict is keyed on the
-- three-part key (verify configuration, tree of C(k-1), tree of C(k)) within
-- a repository and account; the latest outcome wins. not_required is never
-- storable as a train verdict (D2: a barrier entry has no candidate verdict).
-- source_candidate_id records which candidate produced it and is cleared if
-- that row goes.
CREATE TABLE merge_queue_verdicts (
    id                   UUID        PRIMARY KEY DEFAULT gen_random_uuid(),
    account_id           UUID,
    repo                 TEXT        NOT NULL CONSTRAINT merge_queue_verdicts_repo_check CHECK (repo <> ''),
    verify_config        TEXT        NOT NULL CONSTRAINT merge_queue_verdicts_verify_config_check CHECK (verify_config <> ''),
    predecessor_tree_sha TEXT        NOT NULL CONSTRAINT merge_queue_verdicts_predecessor_tree_check CHECK (predecessor_tree_sha <> ''),
    candidate_tree_sha   TEXT        NOT NULL CONSTRAINT merge_queue_verdicts_candidate_tree_check CHECK (candidate_tree_sha <> ''),
    outcome              TEXT        NOT NULL CONSTRAINT merge_queue_verdicts_outcome_check CHECK (outcome IN ('passed', 'failed')),
    source_candidate_id  UUID        NULL REFERENCES merge_queue_candidates (id) ON DELETE SET NULL,
    recorded_at          TIMESTAMPTZ NOT NULL DEFAULT clock_timestamp()
);

CREATE UNIQUE INDEX merge_queue_verdicts_key_idx ON merge_queue_verdicts
    (repo, verify_config, predecessor_tree_sha, candidate_tree_sha,
     COALESCE(account_id, '00000000-0000-0000-0000-000000000000'::uuid));

-- merge_queue_landing_reservations: the D7 landing reservation. At most ONE
-- unresolved reservation per train (per base), the partial unique index
-- below. resolved_at / resolution are written only by the landing child; the
-- resolution vocabulary is its own.
CREATE TABLE merge_queue_landing_reservations (
    id             UUID        PRIMARY KEY DEFAULT gen_random_uuid(),
    account_id     UUID,
    train_id       UUID        NOT NULL REFERENCES merge_queue_trains (id) ON DELETE CASCADE,
    candidate_id   UUID        NOT NULL REFERENCES merge_queue_candidates (id) ON DELETE CASCADE,
    entry_id       UUID        NOT NULL REFERENCES merge_candidate_queue_entries (id) ON DELETE CASCADE,
    run_id         UUID        NOT NULL REFERENCES runs (id) ON DELETE CASCADE,
    head_sha       TEXT        NOT NULL CONSTRAINT merge_queue_landing_reservations_head_check CHECK (head_sha <> ''),
    candidate_sha  TEXT        NOT NULL CONSTRAINT merge_queue_landing_reservations_candidate_sha_check CHECK (candidate_sha <> ''),
    train_revision BIGINT      NOT NULL CONSTRAINT merge_queue_landing_reservations_train_revision_check CHECK (train_revision >= 0),
    reserved_at    TIMESTAMPTZ NOT NULL DEFAULT clock_timestamp(),
    resolved_at    TIMESTAMPTZ NULL,
    resolution     TEXT        NULL,
    -- A resolved reservation names its resolution, and only it carries one.
    CONSTRAINT merge_queue_landing_reservations_resolution_check
        CHECK ((resolved_at IS NULL) = (resolution IS NULL) AND (resolution IS NULL OR resolution <> ''))
);

-- At most one UNRESOLVED reservation per train.
CREATE UNIQUE INDEX merge_queue_landing_reservations_unresolved_idx
    ON merge_queue_landing_reservations (train_id) WHERE resolved_at IS NULL;

-- Tenant isolation, byte-identical to 0121's (and so 0089's) predicates.
ALTER TABLE merge_queue_trains ENABLE ROW LEVEL SECURITY;
ALTER TABLE merge_queue_trains FORCE ROW LEVEL SECURITY;
CREATE POLICY merge_queue_trains_tenant_isolation ON merge_queue_trains
    USING (account_id IS NULL OR account_id = NULLIF(current_setting('app.account_id', true), '')::uuid)
    WITH CHECK (account_id IS NULL OR account_id = NULLIF(current_setting('app.account_id', true), '')::uuid);

ALTER TABLE merge_queue_candidates ENABLE ROW LEVEL SECURITY;
ALTER TABLE merge_queue_candidates FORCE ROW LEVEL SECURITY;
CREATE POLICY merge_queue_candidates_tenant_isolation ON merge_queue_candidates
    USING (account_id IS NULL OR account_id = NULLIF(current_setting('app.account_id', true), '')::uuid)
    WITH CHECK (account_id IS NULL OR account_id = NULLIF(current_setting('app.account_id', true), '')::uuid);

ALTER TABLE merge_queue_verdicts ENABLE ROW LEVEL SECURITY;
ALTER TABLE merge_queue_verdicts FORCE ROW LEVEL SECURITY;
CREATE POLICY merge_queue_verdicts_tenant_isolation ON merge_queue_verdicts
    USING (account_id IS NULL OR account_id = NULLIF(current_setting('app.account_id', true), '')::uuid)
    WITH CHECK (account_id IS NULL OR account_id = NULLIF(current_setting('app.account_id', true), '')::uuid);

ALTER TABLE merge_queue_landing_reservations ENABLE ROW LEVEL SECURITY;
ALTER TABLE merge_queue_landing_reservations FORCE ROW LEVEL SECURITY;
CREATE POLICY merge_queue_landing_reservations_tenant_isolation ON merge_queue_landing_reservations
    USING (account_id IS NULL OR account_id = NULLIF(current_setting('app.account_id', true), '')::uuid)
    WITH CHECK (account_id IS NULL OR account_id = NULLIF(current_setting('app.account_id', true), '')::uuid);
