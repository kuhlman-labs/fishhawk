-- 0122: watch_seats, the ADR-151 D1/D2 officer-of-the-watch seat record
-- (#5711, E116.2). One row per attach: the sitting captain attaches a watch to
-- a repository, POST /v0/watch-seats mints an account-bound watch/<repository>
-- token, and this row records what the seat holds for its whole life. The
-- grammar, grant names and bounds mirror backend/internal/watchseat.
--
--   * ONE LIVE SEAT per (account, repository): watch_seats_live_idx is a
--     partial UNIQUE index over the rows with retired_at IS NULL. Retirement
--     ends a seat; a later attach inserts a NEW row with the next generation
--     (watch_seats_generation_idx keeps each generation unique). Both indexes
--     key on COALESCE(account_id, the nil UUID), as 0089 and 0121 state: a
--     plain UNIQUE over the nullable account_id treats NULLs as distinct, so
--     the untenanted partition would admit two live seats.
--   * THE GRANT IS FIXED AT ATTACH (ADR-151 D2): grants, spend_cap_usd and
--     delay_threshold_minutes, and every other attach fact, never change. No
--     update verb exists; watch_seats_refuse_update refuses an UPDATE of any
--     fixed column, and of any column of a retired row (so a retired seat can
--     never be un-retired). The only legal UPDATE sets the four retire columns
--     once, on a live row.
--   * grants is a subset of the five D2(a)-(e) names. maintenance_window
--     requires all_stop. spend_cap_usd is present exactly when
--     verification_jobs is granted, and delay_threshold_minutes exactly when
--     hold_dispatch is granted (15..10080 minutes). An empty grant is a
--     read-only seat.
--   * token_id is the seat's own api_tokens row. It is UNIQUE, so every
--     retirement path revokes exactly that token and never sweeps the
--     subject (api_tokens' subject lookup has no account predicate).
--   * repository carries watchseat.ValidateRepository's grammar: two or more
--     '/'-separated segments of [A-Za-z0-9._-], no '.' or '..' segment, at
--     most 255 characters.
--   * The row is a seat record, NOT a chain fact. The attach and retire facts
--     are audit rows (watch_seat_attached, watch_seat_retired), so dropping
--     the table loses no history.
--
-- Tenant isolation is byte-identical to 0089's captain_read_watermarks
-- policy: account_id IS NULL rows stay visible (the untenanted #1829 window)
-- and an unset/empty app.account_id fails CLOSED to NULL-account rows only.
-- FORCE is required because the application connects as the table owner; the
-- 0057 superuser caveat applies unchanged, so every repository method also
-- carries an explicit account WHERE (backend/internal/watchseat/store.go).

CREATE TABLE watch_seats (
    id                      UUID        PRIMARY KEY DEFAULT gen_random_uuid(),
    account_id              UUID,
    repository              TEXT        NOT NULL,
    generation              INTEGER     NOT NULL,
    grants                  TEXT[]      NOT NULL,
    spend_cap_usd           NUMERIC,
    delay_threshold_minutes INTEGER,
    token_id                UUID        NOT NULL UNIQUE,
    attached_by             TEXT        NOT NULL,
    captain_subject         TEXT        NOT NULL,
    captain_sequence        BIGINT      NOT NULL,
    unproven                BOOLEAN     NOT NULL,
    proof_basis             TEXT        NOT NULL,
    attached_at             TIMESTAMPTZ NOT NULL DEFAULT now(),
    retired_at              TIMESTAMPTZ,
    retired_reason          TEXT,
    retired_by              TEXT,
    retire_note             TEXT,
    CONSTRAINT watch_seats_repository_check CHECK (
        char_length(repository) <= 255
        AND repository ~ '^[A-Za-z0-9._-]+(/[A-Za-z0-9._-]+)+$'
        AND repository !~ '(^|/)\.\.?(/|$)'
    ),
    CONSTRAINT watch_seats_generation_check CHECK (generation >= 1),
    CONSTRAINT watch_seats_grants_check CHECK (
        grants <@ ARRAY['hold_dispatch', 'all_stop', 'promotion', 'maintenance_window', 'verification_jobs']::TEXT[]
    ),
    CONSTRAINT watch_seats_grant_dependency_check CHECK (
        NOT ('maintenance_window' = ANY (grants)) OR 'all_stop' = ANY (grants)
    ),
    CONSTRAINT watch_seats_spend_cap_check CHECK (
        (spend_cap_usd IS NOT NULL) = ('verification_jobs' = ANY (grants))
        AND (spend_cap_usd IS NULL OR spend_cap_usd >= 0)
    ),
    CONSTRAINT watch_seats_delay_threshold_check CHECK (
        (delay_threshold_minutes IS NOT NULL) = ('hold_dispatch' = ANY (grants))
        AND (delay_threshold_minutes IS NULL OR delay_threshold_minutes BETWEEN 15 AND 10080)
    ),
    CONSTRAINT watch_seats_attach_facts_check CHECK (
        attached_by <> '' AND captain_subject <> '' AND proof_basis <> ''
    ),
    CONSTRAINT watch_seats_retired_pair_check CHECK ((retired_at IS NULL) = (retired_reason IS NULL)),
    CONSTRAINT watch_seats_retired_reason_check CHECK (
        retired_reason IS NULL OR retired_reason IN (
            'captain_assigned', 'captain_claimed', 'captain_relinquished',
            'captain_changed', 'retired_by_human', 'attach_withdrawn'
        )
    )
);

CREATE UNIQUE INDEX watch_seats_live_idx ON watch_seats
    (repository, COALESCE(account_id, '00000000-0000-0000-0000-000000000000'::uuid))
    WHERE retired_at IS NULL;

CREATE UNIQUE INDEX watch_seats_generation_idx ON watch_seats
    (repository, COALESCE(account_id, '00000000-0000-0000-0000-000000000000'::uuid), generation);

CREATE FUNCTION watch_seats_refuse_update() RETURNS trigger
LANGUAGE plpgsql AS $$
BEGIN
    IF NEW.id IS DISTINCT FROM OLD.id
       OR NEW.account_id IS DISTINCT FROM OLD.account_id
       OR NEW.repository IS DISTINCT FROM OLD.repository
       OR NEW.generation IS DISTINCT FROM OLD.generation
       OR NEW.grants IS DISTINCT FROM OLD.grants
       OR NEW.spend_cap_usd IS DISTINCT FROM OLD.spend_cap_usd
       OR NEW.delay_threshold_minutes IS DISTINCT FROM OLD.delay_threshold_minutes
       OR NEW.token_id IS DISTINCT FROM OLD.token_id
       OR NEW.attached_by IS DISTINCT FROM OLD.attached_by
       OR NEW.captain_subject IS DISTINCT FROM OLD.captain_subject
       OR NEW.captain_sequence IS DISTINCT FROM OLD.captain_sequence
       OR NEW.unproven IS DISTINCT FROM OLD.unproven
       OR NEW.proof_basis IS DISTINCT FROM OLD.proof_basis
       OR NEW.attached_at IS DISTINCT FROM OLD.attached_at THEN
        RAISE EXCEPTION 'watch_seats: seat % attach facts are fixed for the seat''s life (ADR-151 D2)', OLD.id
            USING ERRCODE = 'integrity_constraint_violation';
    END IF;
    IF OLD.retired_at IS NOT NULL
       AND (NEW.retired_at IS DISTINCT FROM OLD.retired_at
            OR NEW.retired_reason IS DISTINCT FROM OLD.retired_reason
            OR NEW.retired_by IS DISTINCT FROM OLD.retired_by
            OR NEW.retire_note IS DISTINCT FROM OLD.retire_note) THEN
        RAISE EXCEPTION 'watch_seats: seat % is retired and final', OLD.id
            USING ERRCODE = 'integrity_constraint_violation';
    END IF;
    RETURN NEW;
END
$$;

CREATE TRIGGER watch_seats_immutable
    BEFORE UPDATE ON watch_seats
    FOR EACH ROW EXECUTE FUNCTION watch_seats_refuse_update();

ALTER TABLE watch_seats ENABLE ROW LEVEL SECURITY;
ALTER TABLE watch_seats FORCE ROW LEVEL SECURITY;
CREATE POLICY watch_seats_tenant_isolation ON watch_seats
    USING (account_id IS NULL OR account_id = NULLIF(current_setting('app.account_id', true), '')::uuid)
    WITH CHECK (account_id IS NULL OR account_id = NULLIF(current_setting('app.account_id', true), '')::uuid);
