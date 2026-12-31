-- Artifact queries consumed by the postgres adapter for the
-- artifact.Repository interface (E2.1 / #22).

-- name: CreateArtifact :one
INSERT INTO artifacts (id, stage_id, kind, schema_version, content, content_hash, execution)
VALUES ($1, $2, $3, $4, $5, $6, $7)
RETURNING *;

-- name: GetArtifact :one
SELECT * FROM artifacts WHERE id = $1;

-- name: ListArtifactsForStage :many
SELECT * FROM artifacts
WHERE stage_id = $1
ORDER BY created_at ASC, id ASC;

-- name: GetArtifactByHash :one
-- Look up an existing artifact by content hash within a stage. Used
-- when re-uploading the same plan during retry — the dedup avoids
-- a second copy of identical bytes in the audit log.
SELECT * FROM artifacts
WHERE stage_id = $1 AND content_hash = $2;

-- name: GetPlanOfExecution :one
-- The plan with this content that one attempt of the stage stored. A plan from
-- an earlier attempt does not match, even when its bytes are the same.
SELECT * FROM artifacts
WHERE stage_id = $1 AND kind = 'plan' AND content_hash = $2 AND execution = $3
ORDER BY created_at ASC, id ASC
LIMIT 1;
