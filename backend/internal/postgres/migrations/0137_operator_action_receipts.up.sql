-- ADR-164 D1/D2 and ADR-175. Inert storage only. No route writes receipts.
-- The five refusal codes below are exhaustive here and incomplete for live
-- routes. Before #6466/#6233 can remove the barrier, inventory every branch
-- and caller of server/{recover,retry,host_dispatch}.go in D1 order, including
-- recovery_unsupported, resume_unsupported_decomposed, invalid_state_transition,
-- agent_token_forbidden, delegation_not_configured, operator-only retry,
-- amendment_path_owned_by_sibling_slice, dependency_not_satisfied,
-- wave_not_integrated and acceptance_integration_incomplete. Classify by
-- decision point and reason, never by HTTP status or token alone. Test a
-- lossless mapping of each post-lookup state or authority refusal to a safe
-- code or first review and extend the constraint and replay contract.
-- Authentication, initial authorization, missing or malformed input, pre-lookup
-- failures, replays, key conflicts, parked admission, capacity, rate limits,
-- availability and pre-decision server errors create no new receipt. A queue
-- lease is distinct from an admission refusal. The mandatory audit link on a
-- refusal is for decision provenance only. Require a same-transaction audit
-- for every receipted refusal or first review and migrate this shape.
SET LOCAL search_path = pg_catalog, pg_temp;
SELECT pg_catalog.set_config('lock_timeout',
    LEAST(2000, NULLIF(setting::integer, 0))::text, true)
FROM pg_catalog.pg_settings WHERE name = 'lock_timeout';

CREATE TABLE public.operator_action_receipts (
    id uuid CONSTRAINT operator_action_receipts_pkey PRIMARY KEY,
    decided_at timestamptz NOT NULL,
    -- Only an authenticated caller without an account uses the NULL partition.
    caller_account_id uuid REFERENCES public.accounts(id) ON DELETE RESTRICT,
    idempotency_key text,
    -- Resolve repo and repository_id by this run alone, even if accountless.
    target_run_id uuid NOT NULL REFERENCES public.runs(id) ON DELETE CASCADE,
    verb text NOT NULL,
    actor_kind text NOT NULL,
    actor_subject text NOT NULL,
    head_at_decision text,
    fingerprint_version integer NOT NULL,
    payload_fingerprint bytea NOT NULL,
    audit_entry_id uuid NOT NULL REFERENCES public.audit_entries(id) ON DELETE RESTRICT,
    audit_sequence bigint NOT NULL,
    -- Historical snapshots survive stage or result deletion.
    target_stage_id uuid,
    result_run_id uuid,
    disposition text NOT NULL,
    result_state text,
    refusal_code text,
    dispatch_attempt_id uuid,
    outcome text NOT NULL,
    unknown_effect text,
    unknown_since timestamptz,

    CONSTRAINT operator_action_receipts_inert CHECK (false),
    CONSTRAINT operator_action_receipts_id CHECK (id <> '00000000-0000-0000-0000-000000000000'),
    CONSTRAINT operator_action_receipts_decided CHECK (isfinite(decided_at)),
    CONSTRAINT operator_action_receipts_caller CHECK (caller_account_id <> '00000000-0000-0000-0000-000000000000'),
    -- Store the caller's TrimSpace result verbatim, with 0011 equality.
    CONSTRAINT operator_action_receipts_key CHECK (
        idempotency_key <> '' AND idempotency_key =
        btrim(idempotency_key, E' \t\n\u000B\f\r\u0085\u00A0\u1680\u2000\u2001\u2002\u2003\u2004\u2005\u2006\u2007\u2008\u2009\u200A\u2028\u2029\u202F\u205F\u3000')
    ),
    CONSTRAINT operator_action_receipts_target CHECK (target_run_id <> '00000000-0000-0000-0000-000000000000'),
    CONSTRAINT operator_action_receipts_verb CHECK (verb IN ('recover', 'retry', 'dispatch')),
    CONSTRAINT operator_action_receipts_actor_kind CHECK (actor_kind IN ('user', 'agent', 'system')),
    CONSTRAINT operator_action_receipts_actor_subject CHECK (
        btrim(actor_subject, E' \t\n\u000B\f\r\u0085\u00A0\u1680\u2000\u2001\u2002\u2003\u2004\u2005\u2006\u2007\u2008\u2009\u200A\u2028\u2029\u202F\u205F\u3000') <> ''
    ),
    CONSTRAINT operator_action_receipts_head CHECK (head_at_decision COLLATE "C" ~ '^([0-9a-f]{40}|[0-9a-f]{64})$'),
    CONSTRAINT operator_action_receipts_version CHECK (fingerprint_version = 1),
    CONSTRAINT operator_action_receipts_fingerprint CHECK (octet_length(payload_fingerprint) = 32),
    CONSTRAINT operator_action_receipts_audit CHECK (audit_entry_id <> '00000000-0000-0000-0000-000000000000'),
    CONSTRAINT operator_action_receipts_sequence CHECK (audit_sequence > 0),
    CONSTRAINT operator_action_receipts_stage_id CHECK (target_stage_id <> '00000000-0000-0000-0000-000000000000'),
    CONSTRAINT operator_action_receipts_result_id CHECK (result_run_id <> '00000000-0000-0000-0000-000000000000'),
    CONSTRAINT operator_action_receipts_attempt_id CHECK (dispatch_attempt_id <> '00000000-0000-0000-0000-000000000000'),

    CONSTRAINT operator_action_receipts_disposition CHECK (disposition IN ('accepted', 'queued', 'refused')),
    CONSTRAINT operator_action_receipts_queue CHECK (disposition <> 'queued' OR verb = 'dispatch'),
    CONSTRAINT operator_action_receipts_stage CHECK ((verb = 'recover') = (target_stage_id IS NULL)),
    CONSTRAINT operator_action_receipts_state CHECK ((disposition = 'refused') = (result_state IS NULL)),
    CONSTRAINT operator_action_receipts_result CHECK (
        (verb = 'recover' AND disposition = 'accepted') = (result_run_id IS NOT NULL)
    ),
    -- The preceding checks establish presence. Compare values separately.
    CONSTRAINT operator_action_receipts_transition CHECK (
        CASE
            WHEN disposition = 'refused' THEN true
            WHEN disposition = 'queued' THEN result_state = 'queued'
            WHEN verb = 'recover' THEN
                (result_state = 'pending' AND result_run_id <> target_run_id) OR
                (result_state = 'running' AND result_run_id = target_run_id)
            WHEN verb = 'retry' THEN result_state IN ('pending', 'awaiting_approval', 'awaiting_children')
            ELSE result_state = 'dispatched'
        END
    ),
    CONSTRAINT operator_action_receipts_refusal CHECK (
        CASE WHEN disposition = 'refused' THEN
            refusal_code IS NOT NULL AND CASE verb
                WHEN 'recover' THEN refusal_code = 'recovery_not_eligible'
                WHEN 'retry' THEN refusal_code IN ('retry_not_applicable', 'delegation_condition_unmet')
                WHEN 'dispatch' THEN refusal_code IN ('dispatch_not_admissible', 'slot_waiter_expired')
                ELSE true
            END
        ELSE refusal_code IS NULL END
    ),
    -- A terminal slot decision retains its queued attempt. This is separate
    -- from ADR-173 protected dispatch identity.
    CONSTRAINT operator_action_receipts_attempt CHECK (
        CASE WHEN verb = 'dispatch' AND (disposition IN ('accepted', 'queued') OR refusal_code = 'slot_waiter_expired')
            THEN dispatch_attempt_id IS NOT NULL
            ELSE dispatch_attempt_id IS NULL
        END
    ),
    CONSTRAINT operator_action_receipts_outcome CHECK (
        CASE WHEN verb = 'dispatch' AND disposition = 'accepted' THEN
            outcome = 'unknown' AND (unknown_effect = 'runner_spawn') IS TRUE
            AND unknown_since IS NOT NULL AND isfinite(unknown_since) AND unknown_since >= decided_at
        ELSE outcome = 'none' AND unknown_effect IS NULL AND unknown_since IS NULL END
    )
) USING heap;

CREATE UNIQUE INDEX operator_action_receipts_caller_key_idx
    ON public.operator_action_receipts (caller_account_id, idempotency_key) NULLS NOT DISTINCT
    WHERE idempotency_key IS NOT NULL;
CREATE INDEX operator_action_receipts_key_target_idx
    ON public.operator_action_receipts (idempotency_key, target_run_id)
    WHERE idempotency_key IS NOT NULL;
CREATE INDEX operator_action_receipts_target_id_idx
    ON public.operator_action_receipts (target_run_id, id);
CREATE INDEX operator_action_receipts_expiry_idx
    ON public.operator_action_receipts (id)
    WHERE idempotency_key IS NULL OR disposition = 'refused';
CREATE UNIQUE INDEX operator_action_receipts_attempt_idx
    ON public.operator_action_receipts (dispatch_attempt_id)
    WHERE dispatch_attempt_id IS NOT NULL;

ALTER TABLE public.operator_action_receipts ENABLE ROW LEVEL SECURITY;
ALTER TABLE public.operator_action_receipts FORCE ROW LEVEL SECURITY;

DO $$
BEGIN
    IF EXISTS (
        SELECT FROM pg_catalog.pg_class
        WHERE oid = 'public.operator_action_receipts'::regclass
          AND COALESCE(relacl, pg_catalog.acldefault('r', relowner))
              IS DISTINCT FROM pg_catalog.acldefault('r', relowner)
    ) THEN
        RAISE EXCEPTION '0137 up: operator_action_receipts requires the default owner-only ACL'
            USING DETAIL = 'Stop and check the actual schema and migration journal separately.';
    END IF;
END
$$;
