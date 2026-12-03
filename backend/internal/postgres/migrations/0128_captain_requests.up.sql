-- 0128: captain_requests, a DERIVED, rebuildable projection of the
-- captain_request_* entries on the account's global audit chain (ADR-159 D1
-- Storage, #5933; backend/internal/captainrequest/docs/store.md).
--
-- The audit chain stays the SOLE authority: every raise and every terminal
-- transition is a chain entry FIRST, and every row here is reconstructable from
-- those entries through the package's shared fold. The table therefore carries
-- NO trigger: it MUST be truncatable and rebuildable. It is an index, not
-- evidence. No consumer may refuse or admit an operation from it: the Desk's
-- controls read the chain under its advisory locks.
--
--   * raised_sequence IS the primary key: the chain sequence of the request's
--     captain_request_raised entry. audit_entries.sequence is a table-wide
--     BIGSERIAL, unique across accounts and both chains, so "one row per
--     request" and "a rebuild yields an identical row" are STRUCTURAL.
--   * raised_entry_hash cites that entry's entry_hash.
--   * (account_id, kind, number) is the request ID. captain_requests_id_key is
--     UNIQUE NULLS NOT DISTINCT so two untenanted (NULL-account) rows cannot
--     share an ID either; the rebuild refuses a duplicate ID before this
--     constraint would fire.
--   * No request prose is copied (question, step, options, command, detail,
--     reasons, notes): the text stays on the chain, as crew_messages keeps
--     reason prose off its row (ADR-082 rule 1's discipline).
--   * state is open -> answered | done | declined | withdrawn | dismissed |
--     retired. terminal_sequence is the FIRST terminal entry in chain order.
--   * last_applied_sequence is the newest chain entry folded into the row
--     (raised_sequence while open, terminal_sequence once closed). Every write
--     is a MONOTONIC guarded upsert on it, so a stale projection never regresses
--     a terminal row back to open.
--   * There is deliberately NO operational-metadata column (indexed_at,
--     updated_at): it would break full-row rebuild equality.
--
-- Tenant isolation mirrors 0057's audit_entries policy byte-for-byte (as 0090
-- does): account_id IS NULL rows stay visible (the untenanted #1829 window) and
-- an unset or empty app.account_id fails CLOSED to NULL-account rows only.
-- FORCE is required because the application connects as the table owner.
--
-- UNIQUE NULLS NOT DISTINCT needs PostgreSQL 15 or later; the pinned image is
-- postgres 16.

CREATE TABLE captain_requests (
    raised_sequence       BIGINT      PRIMARY KEY,
    raised_entry_hash     TEXT        NOT NULL,
    account_id            UUID,
    kind                  TEXT        NOT NULL CHECK (kind IN ('decision', 'action')),
    number                BIGINT      NOT NULL CHECK (number > 0),
    repository            TEXT        NOT NULL CHECK (repository <> ''),
    raised_by_subject     TEXT        NOT NULL,
    raised_by_actor_kind  TEXT        NOT NULL DEFAULT '',
    topic                 TEXT        NOT NULL DEFAULT '',
    supersedes            TEXT        NOT NULL DEFAULT '',
    state                 TEXT        NOT NULL CHECK (state IN ('open', 'answered', 'done', 'declined', 'withdrawn', 'dismissed', 'retired')),
    terminal_sequence     BIGINT,
    retire_predicate      TEXT        NOT NULL DEFAULT '',
    superseded_by         TEXT        NOT NULL DEFAULT '',
    raised_at             TIMESTAMPTZ NOT NULL,
    closed_at             TIMESTAMPTZ,
    last_applied_sequence BIGINT      NOT NULL,
    CONSTRAINT captain_requests_id_key UNIQUE NULLS NOT DISTINCT (account_id, kind, number)
);

CREATE INDEX captain_requests_repository_state_idx ON captain_requests (account_id, repository, state);
CREATE INDEX captain_requests_subject_state_idx    ON captain_requests (account_id, repository, raised_by_subject, state);

ALTER TABLE captain_requests ENABLE ROW LEVEL SECURITY;
ALTER TABLE captain_requests FORCE ROW LEVEL SECURITY;
CREATE POLICY captain_requests_tenant_isolation ON captain_requests
    USING (account_id IS NULL OR account_id = NULLIF(current_setting('app.account_id', true), '')::uuid)
    WITH CHECK (account_id IS NULL OR account_id = NULLIF(current_setting('app.account_id', true), '')::uuid);
