-- ADR-165 D1. A legacy token has no binding. PostgreSQL's row IS NULL and
-- IS NOT NULL require every field to be null or every field to be present,
-- respectively. A mixed row satisfies neither, even with CHECK's NULL rules.
ALTER TABLE mcp_tokens
    ADD COLUMN stage_id UUID,
    ADD COLUMN stage_attempt TEXT,
    ADD COLUMN base_sha TEXT,
    ADD CONSTRAINT mcp_tokens_plan_defect_binding CHECK (
        ROW(stage_id, stage_attempt, base_sha) IS NULL OR (
            ROW(stage_id, stage_attempt, base_sha) IS NOT NULL
            AND stage_id <> '00000000-0000-0000-0000-000000000000'
            -- Go strings.TrimSpace's whitespace set, independent of LC_CTYPE.
            AND btrim(stage_attempt, E' \t\n\u000B\f\r\u0085\u00A0\u1680\u2000\u2001\u2002\u2003\u2004\u2005\u2006\u2007\u2008\u2009\u200A\u2028\u2029\u202F\u205F\u3000') <> ''
            AND base_sha COLLATE "C" ~ '^[0-9a-f]{40}$'
        )
    ),
    ADD CONSTRAINT mcp_tokens_plan_defect_grant CHECK (
        (scopes @> ARRAY['write:plan-defects']) = (stage_id IS NOT NULL)
    );

-- Rebuildable from audit_entries. Only the chain stores the report.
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

-- Match the audit_entries tenant policy, including untenanted rows.
ALTER TABLE plan_defects ENABLE ROW LEVEL SECURITY;
ALTER TABLE plan_defects FORCE ROW LEVEL SECURITY;
CREATE POLICY plan_defects_tenant_isolation ON plan_defects
    USING (account_id IS NULL OR account_id = NULLIF(current_setting('app.account_id', true), '')::uuid)
    WITH CHECK (account_id IS NULL OR account_id = NULLIF(current_setting('app.account_id', true), '')::uuid);
