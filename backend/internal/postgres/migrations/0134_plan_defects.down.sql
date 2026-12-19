ALTER TABLE mcp_tokens
    DROP CONSTRAINT mcp_tokens_plan_defect_grant,
    DROP CONSTRAINT mcp_tokens_plan_defect_binding;

UPDATE mcp_tokens
SET scopes = array_remove(scopes, 'write:plan-defects')
WHERE stage_id IS NOT NULL;

ALTER TABLE mcp_tokens
    DROP COLUMN stage_id,
    DROP COLUMN stage_attempt,
    DROP COLUMN base_sha;

-- Keep protected readers in place for reports that remain on the chain.
DROP TABLE plan_defects;
