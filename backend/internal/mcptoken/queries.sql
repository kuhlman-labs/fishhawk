-- MCP token queries (E19.8 / #348). sqlc generates typed Go into
-- ./db per backend/sqlc.yaml.

-- name: CreateMCPToken :one
INSERT INTO mcp_tokens (id, run_id, token_hash, expires_at, scopes, stage_id, stage_attempt, base_sha)
VALUES ($1, $2, $3, $4, $5, $6, $7, $8)
RETURNING id, run_id, token_hash, issued_at, expires_at, last_used_at, revoked_at, scopes,
          stage_id, stage_attempt, base_sha;

-- name: GetMCPTokenByHash :one
-- Active-only: revoked tokens never authenticate. Expiry is
-- enforced row-level by the caller (the auth path needs to
-- differentiate ErrExpired from ErrNotFound for observability).
SELECT id, run_id, token_hash, issued_at, expires_at, last_used_at, revoked_at, scopes,
       stage_id, stage_attempt, base_sha
  FROM mcp_tokens
 WHERE token_hash = $1
   AND revoked_at IS NULL;

-- name: GetMCPTokenByID :one
-- Returns the row regardless of revocation / expiry state so
-- handlers can return idempotent 204s on revoke.
SELECT id, run_id, token_hash, issued_at, expires_at, last_used_at, revoked_at, scopes,
       stage_id, stage_attempt, base_sha
  FROM mcp_tokens
 WHERE id = $1;

-- name: TouchMCPTokenLastUsed :exec
-- Stamp last_used_at on successful auth. Best-effort; the auth
-- decision doesn't depend on this succeeding.
UPDATE mcp_tokens
   SET last_used_at = $2
 WHERE id = $1;

-- name: RevokeMCPToken :one
-- Idempotent: if revoked_at is already set, return the existing
-- row unchanged.
UPDATE mcp_tokens
   SET revoked_at = COALESCE(revoked_at, $2)
 WHERE id = $1
RETURNING id, run_id, token_hash, issued_at, expires_at, last_used_at, revoked_at, scopes,
          stage_id, stage_attempt, base_sha;

-- name: RevokeMCPTokensForRun :execrows
-- Revoke every active token for the run. Returns the count of
-- newly-revoked rows (already-revoked rows aren't double-counted
-- because of the partial-index-friendly WHERE clause).
UPDATE mcp_tokens
   SET revoked_at = $2
 WHERE run_id = $1
   AND revoked_at IS NULL;

-- Credential-bound plan defect reporting (ADR-165 D1). Issuance and
-- append share the stage locks. The run store uses this generated leaf
-- on its own transaction, including for projection maintenance.

-- name: SetPlanDefectLockTimeout :exec
SELECT set_config('lock_timeout', '2s', true);

-- name: LockPlanDefectStages :many
-- Include all possible predecessors. NO KEY UPDATE permits FK key shares.
SELECT id, run_id, sequence, stage_type, state, dispatched_at
  FROM stages
 WHERE run_id = $1
 ORDER BY sequence
 FOR NO KEY UPDATE;

-- name: LockPlanDefectToken :one
-- Include revoked and expired rows for the locked authority check.
SELECT id, run_id, issued_at, expires_at, last_used_at, revoked_at, scopes,
       stage_id, stage_attempt, base_sha
  FROM mcp_tokens
 WHERE id = $1
 FOR SHARE;

-- name: LockPlanDefectArtifact :one
SELECT id, stage_id, kind, schema_version, content, content_hash, created_at
  FROM artifacts
 WHERE stage_id = $1 AND id = $2
 FOR SHARE;

-- name: PlanDefectExistsForStage :one
-- Preflight is advisory. Repeat after the run lock in a fresh statement.
-- Until D2, any report occupies the stage across attempts and index loss.
SELECT EXISTS (
    SELECT 1
      FROM audit_entries
     WHERE run_id = sqlc.arg(run_id)::uuid
       AND stage_id = sqlc.arg(stage_id)::uuid
       AND account_id IS NOT DISTINCT FROM sqlc.narg(account_id)::uuid
       AND category = 'plan_defect'
) AS occupied;

-- name: ListPlanDefectSources :many
SELECT id, sequence, run_id, stage_id, ts, category, actor_kind, actor_subject,
       payload, prev_hash, entry_hash, account_id
  FROM audit_entries
 WHERE run_id = sqlc.arg(run_id)::uuid
   AND account_id IS NOT DISTINCT FROM sqlc.narg(account_id)::uuid
   AND category = 'plan_defect'
 ORDER BY sequence;

-- name: DeletePlanDefectsForRun :execrows
DELETE FROM plan_defects
 WHERE run_id = sqlc.arg(run_id)::uuid
   AND account_id IS NOT DISTINCT FROM sqlc.narg(account_id)::uuid;

-- name: InsertPlanDefect :exec
INSERT INTO plan_defects (source_sequence, source_entry_hash, account_id, run_id,
                          stage_id, stage_attempt, plan_artifact_id, base_sha)
VALUES ($1, $2, $3, $4, $5, $6, $7, $8);
