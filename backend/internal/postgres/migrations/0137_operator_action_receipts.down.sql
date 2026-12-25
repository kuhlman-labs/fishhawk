SET LOCAL search_path = pg_catalog, pg_temp;
SELECT pg_catalog.set_config('lock_timeout',
    LEAST(2000, NULLIF(setting::integer, 0))::text, true)
FROM pg_catalog.pg_settings WHERE name = 'lock_timeout';
SET LOCAL row_security = off;

-- Disposable databases only. Steps(-1) has committed the dirty destination.
DO $$
DECLARE
    advice CONSTANT text := 'Stop and check the actual schema and migration journal separately.';
    receipt oid;
BEGIN
    IF (SELECT count(*) <> 1 OR count(*) FILTER (WHERE version = 136 AND dirty IS TRUE) <> 1
        FROM public.schema_migrations) THEN
        RAISE EXCEPTION '0137 down: expected exactly one dirty 136 migration marker' USING DETAIL = advice;
    END IF;

    LOCK TABLE ONLY public.operator_action_receipts IN ACCESS EXCLUSIVE MODE;
    receipt := 'public.operator_action_receipts'::regclass;
    IF NOT EXISTS (
        SELECT FROM pg_catalog.pg_class c
        WHERE c.oid = receipt AND c.relkind = 'r' AND c.relpersistence = 'p'
          AND c.relam = (SELECT oid FROM pg_catalog.pg_am WHERE amname = 'heap')
          AND NOT EXISTS (SELECT FROM pg_catalog.pg_inherits WHERE inhparent = receipt OR inhrelid = receipt)
    ) OR NOT EXISTS (
        SELECT FROM pg_catalog.pg_attribute
        WHERE attrelid = receipt AND attnum > 0 AND NOT attisdropped
        HAVING array_agg(attname || ':' || format_type(atttypid, atttypmod) || ':' || attnotnull ORDER BY attnum)
            = ARRAY[
                'id:uuid:true', 'decided_at:timestamp with time zone:true',
                'caller_account_id:uuid:false', 'idempotency_key:text:false', 'target_run_id:uuid:true',
                'verb:text:true', 'actor_kind:text:true', 'actor_subject:text:true', 'head_at_decision:text:false',
                'fingerprint_version:integer:true', 'payload_fingerprint:bytea:true',
                'audit_entry_id:uuid:true', 'audit_sequence:bigint:true', 'target_stage_id:uuid:false',
                'result_run_id:uuid:false', 'disposition:text:true', 'result_state:text:false',
                'refusal_code:text:false', 'dispatch_attempt_id:uuid:false', 'outcome:text:true',
                'unknown_effect:text:false', 'unknown_since:timestamp with time zone:false'
            ]
    ) THEN
        RAISE EXCEPTION '0137 down: unexpected operator_action_receipts relation or column shape' USING DETAIL = advice;
    END IF;

    -- A filtered owner must get the server's visibility error even on an
    -- empty table. Report actual rows before diagnosing a damaged barrier.
    IF EXISTS (SELECT FROM public.operator_action_receipts) THEN
        RAISE EXCEPTION '0137 down: operator_action_receipts is not empty' USING DETAIL = advice;
    END IF;
    IF NOT EXISTS (
        SELECT FROM pg_catalog.pg_constraint
        WHERE conrelid = receipt AND conname = 'operator_action_receipts_inert'
          AND contype = 'c' AND conislocal AND convalidated AND pg_get_expr(conbin, conrelid) = 'false'
    ) THEN
        RAISE EXCEPTION '0137 down: missing or invalid operator_action_receipts_inert barrier' USING DETAIL = advice;
    END IF;
    IF NOT EXISTS (
        SELECT FROM pg_catalog.pg_class
        WHERE oid = receipt AND relrowsecurity AND relforcerowsecurity
    ) OR EXISTS (SELECT FROM pg_catalog.pg_policy WHERE polrelid = receipt) THEN
        RAISE EXCEPTION '0137 down: operator_action_receipts requires forced RLS without policies' USING DETAIL = advice;
    END IF;
    IF EXISTS (
        SELECT FROM pg_catalog.pg_class
        WHERE oid = receipt AND COALESCE(relacl, pg_catalog.acldefault('r', relowner))
              IS DISTINCT FROM pg_catalog.acldefault('r', relowner)
    ) OR EXISTS (SELECT FROM pg_catalog.pg_attribute WHERE attrelid = receipt AND attacl IS NOT NULL) THEN
        RAISE EXCEPTION '0137 down: operator_action_receipts requires owner-only table and column ACLs' USING DETAIL = advice;
    END IF;

    -- RESTRICT silently removes automatic and internal dependents, including
    -- OWNED BY and identity sequences on individual columns. Match the actual
    -- attached objects. Attribute numbers below follow the ordered shape above.
    IF EXISTS (
        SELECT FROM pg_catalog.pg_depend d
        WHERE d.refclassid = 'pg_catalog.pg_class'::regclass
          AND d.refobjid = receipt AND d.deptype IN ('a', 'i')
          AND NOT EXISTS (
              SELECT FROM pg_catalog.pg_type t JOIN pg_catalog.pg_class r ON r.reltype = t.oid
              WHERE d.deptype = 'i' AND d.refobjsubid = 0 AND d.classid = 'pg_catalog.pg_type'::regclass
                AND t.oid = d.objid AND t.typrelid = receipt AND r.oid = receipt
              UNION ALL
              SELECT FROM pg_catalog.pg_class t JOIN pg_catalog.pg_class r ON r.reltoastrelid = t.oid
              WHERE d.deptype = 'i' AND d.refobjsubid = 0 AND d.classid = 'pg_catalog.pg_class'::regclass
                AND t.oid = d.objid AND t.relkind = 't' AND r.oid = receipt
              UNION ALL
              SELECT FROM pg_catalog.pg_constraint c
              WHERE d.deptype = 'a' AND d.classid = 'pg_catalog.pg_constraint'::regclass
                AND c.oid = d.objid AND c.conrelid = receipt
                AND (c.contype, c.conname, coalesce(c.conkey::text, '{}')) IN (
                    ('p', 'operator_action_receipts_pkey', '{1}'),
                    ('f', 'operator_action_receipts_caller_account_id_fkey', '{3}'),
                    ('f', 'operator_action_receipts_target_run_id_fkey', '{5}'),
                    ('f', 'operator_action_receipts_audit_entry_id_fkey', '{12}'),
                    ('c', 'operator_action_receipts_inert', '{}'),
                    ('c', 'operator_action_receipts_id', '{1}'),
                    ('c', 'operator_action_receipts_decided', '{2}'),
                    ('c', 'operator_action_receipts_caller', '{3}'),
                    ('c', 'operator_action_receipts_key', '{4}'),
                    ('c', 'operator_action_receipts_target', '{5}'),
                    ('c', 'operator_action_receipts_verb', '{6}'),
                    ('c', 'operator_action_receipts_actor_kind', '{7}'),
                    ('c', 'operator_action_receipts_actor_subject', '{8}'),
                    ('c', 'operator_action_receipts_head', '{9}'),
                    ('c', 'operator_action_receipts_version', '{10}'),
                    ('c', 'operator_action_receipts_fingerprint', '{11}'),
                    ('c', 'operator_action_receipts_audit', '{12}'),
                    ('c', 'operator_action_receipts_sequence', '{13}'),
                    ('c', 'operator_action_receipts_stage_id', '{14}'),
                    ('c', 'operator_action_receipts_result_id', '{15}'),
                    ('c', 'operator_action_receipts_attempt_id', '{19}'),
                    ('c', 'operator_action_receipts_disposition', '{16}'),
                    ('c', 'operator_action_receipts_queue', '{16,6}'),
                    ('c', 'operator_action_receipts_stage', '{6,14}'),
                    ('c', 'operator_action_receipts_state', '{16,17}'),
                    ('c', 'operator_action_receipts_result', '{6,16,15}'),
                    ('c', 'operator_action_receipts_transition', '{16,17,6,15,5}'),
                    ('c', 'operator_action_receipts_refusal', '{16,18,6}'),
                    ('c', 'operator_action_receipts_attempt', '{6,16,18,19}'),
                    ('c', 'operator_action_receipts_outcome', '{6,16,20,21,22,2}'))
                AND (c.contype <> 'f' OR EXISTS (
                    SELECT FROM pg_catalog.pg_attribute p
                    WHERE p.attrelid = c.confrelid AND p.attname = 'id' AND c.confkey = ARRAY[p.attnum]
                      AND (c.conname, c.confrelid, c.confdeltype) IN (
                          ('operator_action_receipts_caller_account_id_fkey', 'public.accounts'::regclass, 'r'),
                          ('operator_action_receipts_target_run_id_fkey', 'public.runs'::regclass, 'c'),
                          ('operator_action_receipts_audit_entry_id_fkey', 'public.audit_entries'::regclass, 'r'))))
              UNION ALL
              SELECT FROM pg_catalog.pg_class r JOIN pg_catalog.pg_index i ON i.indexrelid = r.oid
              WHERE d.deptype = 'a' AND d.classid = 'pg_catalog.pg_class'::regclass
                AND r.oid = d.objid AND r.relkind = 'i' AND i.indrelid = receipt
                AND r.relam = (SELECT oid FROM pg_catalog.pg_am WHERE amname = 'btree')
                AND (r.relname, i.indkey::text, i.indnkeyatts, i.indisunique, i.indnullsnotdistinct,
                     coalesce(pg_get_expr(i.indpred, i.indrelid), '')) IN (
                    ('operator_action_receipts_caller_key_idx', '3 4', 2, true, true, '(idempotency_key IS NOT NULL)'),
                    ('operator_action_receipts_key_target_idx', '4 5', 2, false, false, '(idempotency_key IS NOT NULL)'),
                    ('operator_action_receipts_target_id_idx', '5 1', 2, false, false, ''),
                    ('operator_action_receipts_expiry_idx', '1', 1, false, false,
                        '((idempotency_key IS NULL) OR (disposition = ''refused''::text))'),
                    ('operator_action_receipts_attempt_idx', '19', 1, true, false, '(dispatch_attempt_id IS NOT NULL)'))
          )
    ) THEN
        RAISE EXCEPTION '0137 down: unexpected dependency on operator_action_receipts' USING DETAIL = advice;
    END IF;

    DROP TABLE public.operator_action_receipts RESTRICT;
END
$$;
