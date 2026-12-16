ALTER TABLE mcp_tokens
    DROP CONSTRAINT mcp_tokens_plan_defect_grant,
    DROP CONSTRAINT mcp_tokens_plan_defect_binding;

UPDATE mcp_tokens
   SET scopes = array_remove(scopes, 'write:plan-defects')
 WHERE array_position(scopes, 'write:plan-defects') IS NOT NULL;

ALTER TABLE mcp_tokens
    DROP COLUMN stage_id,
    DROP COLUMN stage_attempt,
    DROP COLUMN base_sha;

-- Historical reports remain on the chain. Retain compatible readers.
DROP TABLE plan_defects;
