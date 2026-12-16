-- ADR-165 D1. Legacy tokens remain unbound. Explicit non-NULL tests keep
-- a partial binding from satisfying a CHECK through SQL's UNKNOWN result.
ALTER TABLE mcp_tokens
    ADD COLUMN stage_id UUID,
    ADD COLUMN stage_attempt TEXT,
    ADD COLUMN base_sha TEXT,
    ADD CONSTRAINT mcp_tokens_plan_defect_binding CHECK (
        (stage_id IS NULL AND stage_attempt IS NULL AND base_sha IS NULL)
        OR (stage_id IS NOT NULL AND stage_attempt IS NOT NULL AND base_sha IS NOT NULL
            -- Match Go's Unicode whitespace set independently of the DB locale.
            AND btrim(stage_attempt, E' \t\n\u000B\f\r\u0085\u00A0\u1680\u2000\u2001\u2002\u2003\u2004\u2005\u2006\u2007\u2008\u2009\u200A\u2028\u2029\u202F\u205F\u3000') <> ''
            AND base_sha ~ '^[0-9a-f]{40}$')
    ),
    ADD CONSTRAINT mcp_tokens_plan_defect_grant CHECK (
        (array_position(scopes, 'write:plan-defects') IS NOT NULL) = (stage_id IS NOT NULL)
    );

-- Disposable index, like 0090. Only audit_entries carries the evidence.
CREATE TABLE plan_defects (
    source_sequence   BIGINT PRIMARY KEY,
    source_entry_hash TEXT NOT NULL,
    account_id        UUID,
    run_id            UUID NOT NULL REFERENCES runs (id) ON DELETE CASCADE,
    stage_id          UUID NOT NULL,
    stage_attempt     TEXT NOT NULL,
    plan_artifact_id  UUID NOT NULL,
    base_sha          TEXT NOT NULL
);

CREATE INDEX plan_defects_run_stage_idx ON plan_defects (run_id, stage_id, source_sequence);

ALTER TABLE plan_defects ENABLE ROW LEVEL SECURITY;
ALTER TABLE plan_defects FORCE ROW LEVEL SECURITY;
CREATE POLICY plan_defects_tenant_isolation ON plan_defects
    USING (account_id IS NULL OR account_id = NULLIF(current_setting('app.account_id', true), '')::uuid)
    WITH CHECK (account_id IS NULL OR account_id = NULLIF(current_setting('app.account_id', true), '')::uuid);
