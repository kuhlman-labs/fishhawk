-- ADR-174. Keep comparison data outside the audit chain. An upload records
-- observations only. A signed checkpoint or push may adopt that observation,
-- and a later dispatch may inherit it only through the served checkpoint.
CREATE TABLE child_pr_evidence (
    id              UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    entry_id        UUID NOT NULL REFERENCES audit_entries (id),
    entry_hash      TEXT NOT NULL,
    run_id          UUID NOT NULL,
    stage_id        UUID NOT NULL,
    account_id      UUID,
    role            TEXT NOT NULL,
    attempt         TEXT NOT NULL,
    parent_id       UUID REFERENCES child_pr_evidence (id),
    upload_entry_id UUID REFERENCES audit_entries (id),
    upload_attempt  TEXT,
    bundle_sha256   BYTEA,
    body_sha256     BYTEA,

    -- Use the same locale-independent whitespace set as 0134.
    CONSTRAINT child_pr_attempt CHECK (btrim(attempt, E' \t\n\u000B\f\r\u0085\u00A0\u1680\u2000\u2001\u2002\u2003\u2004\u2005\u2006\u2007\u2008\u2009\u200A\u2028\u2029\u202F\u205F\u3000') <> ''),
    CONSTRAINT child_pr_upload_attempt CHECK (btrim(upload_attempt, E' \t\n\u000B\f\r\u0085\u00A0\u1680\u2000\u2001\u2002\u2003\u2004\u2005\u2006\u2007\u2008\u2009\u200A\u2028\u2029\u202F\u205F\u3000') <> ''),
    CONSTRAINT child_pr_bundle_size CHECK (octet_length(bundle_sha256) = 32),
    CONSTRAINT child_pr_body_size CHECK (octet_length(body_sha256) = 32),
    CONSTRAINT child_pr_hash_pair CHECK ((bundle_sha256 IS NULL) = (body_sha256 IS NULL)),
    CONSTRAINT child_pr_origin CHECK ((upload_entry_id IS NULL) = (upload_attempt IS NULL)),
    CONSTRAINT child_pr_role CHECK (
        CASE role
            WHEN 'upload' THEN parent_id IS NULL AND upload_entry_id IS NULL AND bundle_sha256 IS NOT NULL
            WHEN 'served' THEN parent_id IS NOT NULL
            ELSE role IN ('checkpoint', 'pushed') AND (parent_id IS NULL) = (upload_entry_id IS NULL)
        END
    ),
    CONSTRAINT child_pr_comparison CHECK (
        role = 'upload' OR (upload_entry_id IS NULL) = (bundle_sha256 IS NULL)
    )
);

-- A checkpoint can be served on more than one dispatch. One dispatch can
-- never select two checkpoints, even if they have identical push coordinates.
CREATE UNIQUE INDEX child_pr_entry ON child_pr_evidence (entry_id) WHERE role <> 'served';
CREATE UNIQUE INDEX child_pr_dispatch ON child_pr_evidence (run_id, stage_id, attempt) WHERE role = 'served';

CREATE FUNCTION fishhawk_child_pr_immutable() RETURNS trigger AS $$
BEGIN
    RAISE EXCEPTION 'child_pr_evidence is append-only';
END;
$$ LANGUAGE plpgsql;
CREATE TRIGGER child_pr_immutable BEFORE UPDATE OR DELETE ON child_pr_evidence
    FOR EACH ROW EXECUTE FUNCTION fishhawk_child_pr_immutable();

ALTER TABLE child_pr_evidence ENABLE ROW LEVEL SECURITY;
ALTER TABLE child_pr_evidence FORCE ROW LEVEL SECURITY;
CREATE POLICY child_pr_tenant_isolation ON child_pr_evidence
    USING (account_id IS NULL OR account_id = NULLIF(current_setting('app.account_id', true), '')::uuid)
    WITH CHECK (account_id IS NULL OR account_id = NULLIF(current_setting('app.account_id', true), '')::uuid);

-- The same source eligibility applies on write and read. Use the invoker's
-- visibility on all three relations, including when the view owner bypasses RLS.
CREATE VIEW child_pr_sources WITH (security_invoker = true) AS
SELECT a.id, a.entry_hash, r.id AS run_id, s.id AS stage_id, r.account_id,
       CASE a.category
           WHEN 'trace_uploaded' THEN 'upload'
           WHEN 'push_resume_checkpoint' THEN 'checkpoint'
           WHEN 'child_pushed' THEN 'pushed'
       END::text AS role,
       (a.payload->>'content_hash')::text AS content_hash
FROM audit_entries a
JOIN runs r ON r.id = a.run_id AND r.account_id IS NOT DISTINCT FROM a.account_id
JOIN stages s ON s.id = a.stage_id AND s.run_id = r.id
WHERE r.decomposed_from IS NOT NULL AND s.stage_type = 'implement'
  AND (a.category <> 'trace_uploaded' OR a.payload->>'variant' = 'redacted');

-- Recheck the complete anchor for both private reads and every subsequent
-- use as a parent. A served row shares its carrier's category.
CREATE VIEW child_pr_bindings WITH (security_invoker = true) AS
SELECT e.* FROM child_pr_evidence e
JOIN child_pr_sources a ON a.id = e.entry_id AND a.entry_hash = e.entry_hash
    AND a.run_id = e.run_id AND a.stage_id = e.stage_id
    AND a.account_id IS NOT DISTINCT FROM e.account_id
    AND a.role = CASE WHEN e.role = 'served' THEN 'checkpoint' ELSE e.role END;
