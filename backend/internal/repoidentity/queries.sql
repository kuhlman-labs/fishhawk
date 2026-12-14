-- name: OfflineRole :one
SELECT (rolsuper OR rolbypassrls)::boolean AS authorized
FROM pg_catalog.pg_roles WHERE rolname = current_user;

-- name: BoundLockWait :exec
SET LOCAL lock_timeout = '5s';

-- Acquire both fences before the first snapshot-taking statement.
-- name: LockRegistrations :exec
LOCK TABLE accounts, installations IN SHARE MODE;

-- name: LockHistory :exec
LOCK TABLE repositories, repository_names IN SHARE ROW EXCLUSIVE MODE;

-- Include even accounts without installations. xmin catches replacement
-- and ABA when timestamps and every other business value are identical.
-- name: Accounts :many
SELECT id, provider, account_key, granularity, created_at, updated_at, xmin::text AS version
FROM accounts ORDER BY id;

-- name: Installations :many
SELECT id, provider, installation_ref, account_id, forge_base_url, oauth_base_url,
       project_path, created_at, updated_at, xmin::text AS version
FROM installations ORDER BY id;

-- name: Identities :many
SELECT *, xmin::text AS version FROM repositories ORDER BY id;

-- name: Claims :many
SELECT *, xmin::text AS version FROM repository_names
ORDER BY repository_id, name_folded COLLATE "C", first_seen, verified_at,
         superseded_at, display_name COLLATE "C", xmin::text;

-- name: UpsertRepository :one
INSERT INTO repositories (provider, forge_host, forge_repo_id, account_id, display_name)
VALUES ($1, $2, $3, $4, $5)
ON CONFLICT (provider, forge_host, forge_repo_id) DO UPDATE
SET account_id = EXCLUDED.account_id, display_name = EXCLUDED.display_name
WHERE repositories.account_id IS NOT DISTINCT FROM EXCLUDED.account_id
   OR (sqlc.arg(enrich)::boolean AND repositories.account_id IS NULL)
RETURNING *;

-- name: SupersedeName :exec
UPDATE repository_names SET superseded_at = now()
WHERE repository_id = $1 AND superseded_at IS NULL AND name_folded <> $2;

-- name: UpsertLiveName :one
INSERT INTO repository_names (provider, forge_host, name_folded, display_name, repository_id, first_seen, verified_at)
VALUES ($1, $2, $3, $4, $5, now(), now())
ON CONFLICT (provider, forge_host, name_folded) WHERE superseded_at IS NULL
DO UPDATE SET display_name = EXCLUDED.display_name, verified_at = EXCLUDED.verified_at
WHERE repository_names.repository_id = EXCLUDED.repository_id
RETURNING *;

-- A verified redirect is an observation, never a backdated interval.
-- name: RecordAlias :one
WITH prior AS (
    SELECT n.repository_id FROM repository_names n
    WHERE n.provider = $1 AND n.forge_host = $2 AND n.name_folded = $3
), added AS (
    INSERT INTO repository_names (provider, forge_host, name_folded, display_name, repository_id,
                                  first_seen, verified_at, superseded_at)
    SELECT $1, $2, $3, $4, sqlc.arg(repository_id), now(), now(), now()
    WHERE NOT EXISTS (SELECT 1 FROM prior)
    RETURNING repository_id
)
SELECT coalesce(bool_and(repository_id = sqlc.arg(repository_id)::uuid), false)::boolean AS recorded
FROM (SELECT * FROM added UNION ALL SELECT * FROM prior) AS observed;
