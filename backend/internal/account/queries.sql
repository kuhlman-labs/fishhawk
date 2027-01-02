-- Account / installation / membership queries for the tenancy identity tables
-- (ADR-057 / ADR-058, E44.1 / #1825). sqlc generates typed Go into ./db per the
-- `account` block in /backend/sqlc.yaml. Mirrors internal/campaign/queries.sql.
--
-- This child adds NO reader/writer wiring into the server — these queries stand
-- up the persistence surface later E44 children (endpoint resolution #1826,
-- authz #1829, RLS #1830) build on. sqlc is not regenerated locally
-- (established convention); the ./db/*.go files are hand-written to match sqlc's
-- output shape.

-- name: UpsertAccount :one
-- Idempotent create-or-update keyed on the forge-neutral natural key
-- (provider, account_key). The endpoint columns now live on installations
-- (Amendment A1), so accounts carries none.
--
-- Omitted-field convention (backend/internal/account/README.md): this upsert
-- is DECLARATIVE for the columns its caller owns (display_name, granularity —
-- an omitted optional input writes NULL, so a re-run makes the row match what
-- was supplied) and PRESERVES every column another writer owns by leaving it
-- out of both the insert column list and the DO UPDATE SET. home_region is
-- absent for that reason: PinAccountHomeRegion owns it first-write-wins
-- (ADR-062), and this upsert must never clear a pin on re-run.
INSERT INTO accounts (id, provider, account_key, display_name, granularity)
VALUES ($1, $2, $3, $4, $5)
ON CONFLICT (provider, account_key) DO UPDATE
   SET display_name = EXCLUDED.display_name,
       granularity  = EXCLUDED.granularity
RETURNING *;

-- name: UpsertSingleTenantAccount :one
-- The single-tenant deployment profile's boot-time bootstrap (E44.9 / #1833).
-- Distinct from UpsertAccount above because it is the ONLY writer that sets
-- auto_join_role: the implicit account a self-hosted install admits through
-- must carry a non-NULL role or ListAutoJoinAccountsByKeys cannot see it and
-- the login gate admits nobody.
--
-- home_region is deliberately absent from BOTH the insert column list and the
-- DO UPDATE SET: PinAccountHomeRegion owns that column (first-write-wins), and
-- a boot-time upsert re-running on every restart must never clear a pin. Same
-- omitted-field convention as UpsertAccount above (README.md).
--
-- The RETURNING list is EXPLICIT (not `*`) and held to the eight columns the
-- hand-written db.Account model carries — auto_join_role (migration 0056) is
-- written but not scanned back.
INSERT INTO accounts (id, provider, account_key, display_name, granularity, auto_join_role)
VALUES ($1, $2, $3, $4, $5, $6)
ON CONFLICT (provider, account_key) DO UPDATE
   SET display_name   = EXCLUDED.display_name,
       granularity    = EXCLUDED.granularity,
       auto_join_role = EXCLUDED.auto_join_role,
       updated_at     = now()
RETURNING id, provider, account_key, display_name, granularity, home_region, created_at, updated_at;

-- name: GetAccount :one
SELECT * FROM accounts WHERE id = $1;

-- name: GetAccountByKey :one
SELECT * FROM accounts WHERE provider = $1 AND account_key = $2;

-- name: ListAccountsByAccountKey :many
-- The provider-discriminator lookup for the per-repo conventions loader
-- (E45.16 / #2022): keyed by account_key ALONE — the provider is exactly what
-- the caller is resolving. UNIQUE(provider, account_key) permits the same key
-- under both providers, so this can return more than one row; the resolver
-- treats that as ambiguous (found=false), never an arbitrary first row. Stable
-- provider order keeps the multi-row result deterministic anyway.
SELECT * FROM accounts
 WHERE account_key = $1
 ORDER BY provider ASC;

-- name: ListAccounts :many
-- The operator inventory read behind `fishhawkd account list` (E45.33 / #2923):
-- every registered account in stable (provider, account_key) order. No filter —
-- the CLI filters by --provider in Go so one query serves both the unfiltered
-- and provider-scoped forms. Supports the auth-change checklist's impact
-- inventory: list what exists before tightening anything.
SELECT * FROM accounts ORDER BY provider ASC, account_key ASC;

-- name: PinAccountHomeRegion :one
-- The cell-side region pin (ADR-062 A2.3, E44.7 / #1831). First-write-wins is
-- enforced HERE, in SQL, rather than as a check-then-act read/write pair in Go:
-- the WHERE clause matches only a row that is unpinned or ALREADY pinned to the
-- same region, so two concurrent pins proposing different regions serialize on
-- the row lock and exactly one can match.
--
-- The statement is UPDATE-only ON PURPOSE — it must never create an account. A
-- handoff naming an account this cell has never heard of matches no row and is
-- refused, not silently materialized (ADR-062 A2.5).
--
-- Zero rows is therefore ambiguous by design and the Go layer disambiguates:
-- either the account does not exist here, or it is already pinned to a
-- DIFFERENT region. Both are refusals; neither is an overwrite.
UPDATE accounts
   SET home_region = $3,
       updated_at  = now()
 WHERE provider = $1
   AND account_key = $2
   AND (home_region IS NULL OR home_region = $3)
RETURNING *;

-- name: UpsertInstallation :one
-- Idempotent create-or-update keyed on (provider, installation_ref). Carries
-- the relocated forge_base_url / oauth_base_url endpoint columns (Amendment A1)
-- and, since 0078 (E45.26 / #2877), project_path — the GitLab
-- path_with_namespace the run-creation authorization gate binds EXACTLY.
-- project_path is in the DO UPDATE SET so re-registering an installation
-- REPAIRS an unbound row in place rather than duplicating it, which is the
-- documented upgrade and rollback remedy.
INSERT INTO installations (id, account_id, provider, installation_ref, forge_base_url, oauth_base_url, project_path)
VALUES ($1, $2, $3, $4, $5, $6, $7)
ON CONFLICT (provider, installation_ref) DO UPDATE
   SET account_id     = EXCLUDED.account_id,
       forge_base_url = EXCLUDED.forge_base_url,
       oauth_base_url = EXCLUDED.oauth_base_url,
       project_path   = EXCLUDED.project_path
RETURNING *;

-- name: GetInstallationByRef :one
SELECT * FROM installations WHERE provider = $1 AND installation_ref = $2;

-- name: ListGitLabInstallationsByProjectPath :many
-- The POST /v0/runs forge seam for a GitLab project (E45.46 / #3463): the
-- registered gitlab installation(s) whose project_path (0078, E45.26 / #2877)
-- EXACTLY equals the run's repo — the same exact-path binding the run-creation
-- authorization gate enforces. Case-sensitive on purpose (GitLab paths are).
-- More than one row is possible only through operator error (two refs bound to
-- one path); the resolver treats that as AMBIGUOUS (found=false), never an
-- arbitrary first row, so the stable installation_ref order matters only for
-- deterministic diagnostics.
SELECT * FROM installations
 WHERE provider = 'gitlab'
   AND project_path = $1
 ORDER BY installation_ref ASC;

-- name: ListInstallations :many
-- The operator inventory read behind `fishhawkd installation list` (E45.33 /
-- #2923): every registered installation JOINed with its owning account's
-- account_key, so the operator's real question — which project is registered
-- under which namespace — is answered in one row. EXPLICIT column list (not
-- i.*) so the joined account_key is carried and the scan order is pinned.
-- project_path (0078, E45.26 / #2877) is carried so the CLI can mark a gitlab
-- row whose exact-path binding is UNBOUND — the mechanism behind the documented
-- upgrade / rollback remedy. Supports the auth-change checklist's
-- impact-inventory habit: list what exists before tightening anything.
SELECT i.id, i.account_id, i.provider, i.installation_ref, i.forge_base_url, i.oauth_base_url, i.project_path, i.created_at, i.updated_at, a.account_key
  FROM installations i
  JOIN accounts a ON a.id = i.account_id
 ORDER BY i.provider ASC, i.installation_ref ASC;

-- name: UpsertAccountMember :one
-- Compatibility writers may only change an active, unbound slot.
INSERT INTO account_members (id, account_id, provider, member_ref, role)
VALUES ($1, $2, $3, $4, $5)
ON CONFLICT (account_id, provider, member_ref) DO UPDATE
   SET role = EXCLUDED.role,
       grant_revision = account_members.grant_revision + 1
 WHERE account_members.revoked_at IS NULL AND account_members.forge_user_id IS NULL
RETURNING id, account_id, provider, member_ref, role, created_at, updated_at;

-- name: UpsertInvitedAccountMember :one
-- Compatibility invitation. Only active unbound automatic grants can be
-- converted by this login-only writer. New callers use InsertInvitedGrant
-- or the revision-checked UpdateMemberGrant.
INSERT INTO account_members (id, account_id, provider, member_ref, role, origin)
VALUES ($1, $2, $3, $4, $5, 'invited')
ON CONFLICT (account_id, provider, member_ref) DO UPDATE
   SET role   = EXCLUDED.role,
       origin = EXCLUDED.origin,
       grant_revision = account_members.grant_revision + 1
 WHERE account_members.revoked_at IS NULL AND account_members.forge_user_id IS NULL
RETURNING id, account_id, provider, member_ref, role, origin, created_at, updated_at;

-- name: GetAccountMemberRole :one
-- Login-only callers cannot establish a bound identity.
SELECT role FROM account_members
 WHERE account_id = $1
   AND provider = $2
   AND member_ref = $3
   AND revoked_at IS NULL AND forge_user_id IS NULL;

-- name: ListAccountMembers :many
-- Insertion order (created_at ASC + id tiebreak) so a membership roster renders
-- stably.
SELECT id, account_id, provider, member_ref, role, created_at, updated_at FROM account_members
 WHERE account_id = $1 AND revoked_at IS NULL
 ORDER BY created_at ASC, id ASC;

-- name: ListAccountMembersWithAccountKey :many
-- Compatibility roster of active grants with non-NULL current refs.
SELECT m.id, m.account_id, m.provider, m.member_ref, m.role, m.origin, m.created_at, a.account_key
  FROM account_members m
  JOIN accounts a ON a.id = m.account_id
 WHERE m.revoked_at IS NULL
 ORDER BY a.provider ASC, a.account_key ASC, m.created_at ASC, m.id ASC;

-- name: ListMemberGrantsByRef :many
-- Legacy admission by login alone sees only active unbound grants.
SELECT m.account_id, m.origin, a.account_key, a.granularity, a.auto_join_role
  FROM account_members m
  JOIN accounts a ON a.id = m.account_id
 WHERE m.provider = $1
   AND m.member_ref = $2
   AND m.revoked_at IS NULL AND m.forge_user_id IS NULL
 ORDER BY m.created_at ASC, m.id ASC;

-- name: ListAutoJoinAccountsByKeys :many
-- Auto-join bootstrap intersection (E44.3, generalized in E44.8): the
-- organization / enterprise / group-granularity accounts whose auto_join_role
-- policy is set and whose (account_key, granularity) PAIR appears in the
-- membership set the resolver derived for this login.
--
-- The two arrays are POSITIONALLY PAIRED — never two independent ANY()
-- predicates. Their cartesian product would admit across granularities
-- (a live GitHub org key "acme" admitting an ENTERPRISE account keyed "acme",
-- or a derived enterprise short code admitting an organization account of the
-- same key), which is unauthorized admission. Each key stays bound to the
-- granularity it was derived from. The pairing is expressed as two
-- unnest(...) WITH ORDINALITY sources joined on their ordinal (g.ord = k.ord)
-- rather than the two-argument unnest(a, b) form: sqlc's catalog has no
-- two-argument unnest and aborts the FULL-config generate on it (#2880).
-- For equal-length arrays (the only shape the caller passes) the two forms
-- are equivalent; for unequal lengths unnest(a, b) NULL-pads the shorter
-- array, which never matches a NOT NULL granularity, while the ordinality
-- join yields no row for the unmatched ordinal — observably identical.
--
-- Stable (account_key, granularity) order keeps the callback's
-- deterministic-first pick reproducible.
SELECT a.id, a.account_key, a.granularity, a.auto_join_role
  FROM accounts a
  JOIN unnest(sqlc.arg(account_keys)::text[]) WITH ORDINALITY
       AS k(account_key, ord)
    ON a.account_key = k.account_key
  JOIN unnest(sqlc.arg(granularities)::text[]) WITH ORDINALITY
       AS g(granularity, ord)
    ON g.ord = k.ord
   AND a.granularity = g.granularity
 WHERE a.provider = $1
   AND a.auto_join_role IS NOT NULL
 ORDER BY a.account_key ASC, a.granularity ASC;

-- name: UpsertAccountMemberWithOrigin :exec
-- Legacy no-result writer. A protected conflict leaves the row unchanged.
INSERT INTO account_members (id, account_id, provider, member_ref, role, origin)
VALUES ($1, $2, $3, $4, $5, $6)
ON CONFLICT (account_id, provider, member_ref) DO UPDATE
   SET role   = EXCLUDED.role,
       origin = EXCLUDED.origin,
       grant_revision = account_members.grant_revision + 1
 WHERE account_members.revoked_at IS NULL AND account_members.forge_user_id IS NULL;

-- name: ListGrantInventory :many
-- Includes revoked slots and displaced holders. A retired ref is history,
-- never a current slot.
SELECT m.id, m.account_id, m.provider, m.member_ref, m.role, m.origin,
       m.forge_host, m.forge_user_id, m.revoked_at, m.retired_member_ref,
       m.grant_revision, m.created_at, m.updated_at,
       a.account_key, a.granularity, a.auto_join_role
  FROM account_members m JOIN accounts a ON a.id = m.account_id
 ORDER BY m.provider, a.account_key, m.created_at, m.id;

-- name: ListGrantConflicts :many
-- All states across workspaces for one provider. A NULL host widens the
-- reservation search to any host for that ID (exclusion only).
SELECT m.id, m.account_id, m.provider, m.member_ref, m.role, m.origin,
       m.forge_host, m.forge_user_id, m.revoked_at, m.retired_member_ref,
       m.grant_revision, m.created_at, m.updated_at,
       a.account_key, a.granularity, a.auto_join_role
  FROM account_members m JOIN accounts a ON a.id = m.account_id
 WHERE m.provider = $1
   AND (m.member_ref = $2 OR
        (m.forge_user_id = $3 AND ($4::text IS NULL OR m.forge_host = $4)))
 ORDER BY m.account_id, m.id;

-- name: LockGrantAccount :one
-- Take this lock before selecting or locking grants in the workspace.
SELECT id, provider, account_key, granularity, auto_join_role
  FROM accounts WHERE id = $1 FOR NO KEY UPDATE;

-- name: ShareGrantAccount :one
-- The same lock's shared half, for a reader that writes a credential in this
-- transaction: it waits for grant changes, and they wait for it.
SELECT id FROM accounts WHERE id = $1 FOR SHARE;

-- name: ShareGrantRevision :one
-- Take the account lock first. The row lock also covers the older upserts
-- above, which raise the revision without locking the account.
SELECT m.id, m.account_id, m.provider, m.member_ref, m.role, m.origin,
       m.forge_host, m.forge_user_id, m.revoked_at, m.retired_member_ref,
       m.grant_revision, m.created_at, m.updated_at,
       a.account_key, a.granularity, a.auto_join_role
  FROM account_members m JOIN accounts a ON a.id = m.account_id
 WHERE m.account_id = $1 AND m.id = $2 AND m.grant_revision = $3
   FOR SHARE OF m;

-- name: LockMemberGrant :one
SELECT id, account_id, provider, member_ref, role, origin,
       forge_host, forge_user_id, revoked_at, retired_member_ref,
       grant_revision, created_at, updated_at
  FROM account_members WHERE account_id = $1 AND id = $2 FOR UPDATE;

-- name: InsertInvitedGrant :one
INSERT INTO account_members (id, account_id, provider, member_ref, role, origin, forge_host, forge_user_id)
VALUES ($1, $2, $3, $4, $5, 'invited', $6, $7)
ON CONFLICT DO NOTHING
RETURNING id, account_id, provider, member_ref, role, origin,
          forge_host, forge_user_id, revoked_at, retired_member_ref,
          grant_revision, created_at, updated_at;

-- name: InsertAutoJoinGrant :one
INSERT INTO account_members (id, account_id, provider, member_ref, role, origin, forge_host, forge_user_id)
SELECT $1, a.id, a.provider, $4, a.auto_join_role, 'auto_join', $5, $6
  FROM accounts a
 WHERE a.id = $2 AND a.provider = $3 AND a.account_key = $7
   AND a.granularity = $8 AND a.auto_join_role = $9
ON CONFLICT DO NOTHING
RETURNING id, account_id, provider, member_ref, role, origin,
          forge_host, forge_user_id, revoked_at, retired_member_ref,
          grant_revision, created_at, updated_at;

-- name: UpdateMemberGrant :one
-- Compare the locked current row, including nullable prior state. Call only
-- on material changes. Retirement moves the current ref into history.
UPDATE account_members
   SET member_ref = $11, role = $12, origin = $13,
       forge_host = $14, forge_user_id = $15,
       revoked_at = CASE WHEN $16::boolean THEN COALESCE(revoked_at, now()) END,
       retired_member_ref = CASE WHEN $11::text IS NULL THEN member_ref END,
       grant_revision = grant_revision + 1
 WHERE id = $1 AND account_id = $2 AND provider = $3
   AND member_ref IS NOT DISTINCT FROM $4 AND grant_revision = $5
   AND retired_member_ref IS NOT DISTINCT FROM $17
   AND role IS NOT DISTINCT FROM $6 AND origin = $7
   AND forge_host IS NOT DISTINCT FROM $8
   AND forge_user_id IS NOT DISTINCT FROM $9
   AND revoked_at IS NOT DISTINCT FROM $10
RETURNING id, account_id, provider, member_ref, role, origin,
          forge_host, forge_user_id, revoked_at, retired_member_ref,
          grant_revision, created_at, updated_at;

-- name: DeleteLoginOnlyGrant :one
DELETE FROM account_members
 WHERE id = $1 AND account_id = $2 AND member_ref = $3 AND grant_revision = $4
   AND revoked_at IS NOT NULL AND forge_user_id IS NULL
RETURNING id;

-- name: CurrentGrantTenant :one
SELECT current_setting('app.account_id', true)::text;

-- name: LinkSessionGrant :execrows
UPDATE sessions SET admitted_grant_id = $4
 WHERE id = $1 AND user_id = $2 AND account_id = $3 AND admitted_grant_id IS NULL;

-- name: GetSessionAdmission :one
-- Compare the issued token hash in the database, never return it.
SELECT id, user_id, account_id, admitted_grant_id, issued_at, token_hash = $3 AS token_matches,
       forge_subject, forge_host, forge_user_id
  FROM sessions WHERE id = $1 AND account_id = $2;

-- name: GetSessionGrantRole :one
-- The caller verifies the returned observation and binding against the
-- authenticated cookie. A login alone must never select a different grant.
SELECT m.id,
       CASE WHEN m.forge_host IS NULL AND s.forge_user_id IS NOT NULL AND EXISTS (
           SELECT FROM account_members prior
            WHERE prior.account_id = m.account_id AND prior.provider = m.provider
              AND prior.retired_member_ref = m.member_ref AND prior.forge_user_id IS NOT NULL
       ) THEN 'member' ELSE m.role END AS role,
       m.grant_revision, m.origin, m.forge_host, m.forge_user_id,
       s.forge_subject, s.forge_host AS session_host, s.forge_user_id AS session_forge_user_id,
       a.account_key, a.granularity, a.auto_join_role
  FROM sessions s
  JOIN users u ON u.id = s.user_id
  JOIN account_members m ON m.id = s.admitted_grant_id AND m.account_id = s.account_id
  JOIN accounts a ON a.id = m.account_id
 WHERE s.id = $1 AND s.user_id = $2 AND s.account_id = $3
   AND u.provider = $4 AND m.provider = u.provider
   AND m.member_ref = u.github_login AND u.provider || ':' || u.github_login = $5
   AND s.revoked_at IS NULL AND s.sliding_expires_at > now() AND s.absolute_expires_at > now()
   AND m.revoked_at IS NULL AND s.issued_at >= m.updated_at
   AND (m.origin = 'invited' OR a.auto_join_role = m.role);

-- name: LatestGrantSessionIssue :one
SELECT max(issued_at)::timestamptz FROM sessions
 WHERE account_id = $1 AND admitted_grant_id = $2 AND revoked_at IS NULL
   AND sliding_expires_at > now() AND absolute_expires_at > now();

-- name: LockGrantSessions :many
-- Enrollment ($7) closes only conflicting linked sessions. Removal closes
-- every exact link plus matching unlinked cookies, including idle ones.
-- Migration 0142 guarantees all three observation fields or none.
SELECT s.id
  FROM sessions s JOIN users u ON u.id = s.user_id
 WHERE s.account_id = $1 AND s.revoked_at IS NULL
   AND (
       (s.admitted_grant_id = $2 AND (
           NOT $7::boolean OR u.provider <> $3 OR
           CASE WHEN s.forge_subject IS NULL THEN u.github_user_id <> $6
                ELSE NOT starts_with(s.forge_subject, $3 || ':')
                     OR s.forge_host <> $5 OR s.forge_user_id <> $6 END
       ))
       OR (NOT $7 AND s.admitted_grant_id IS NULL AND u.provider = $3 AND
           CASE WHEN $6::bigint IS NULL THEN
                    CASE WHEN s.forge_subject IS NULL THEN u.github_login = $4
                         ELSE s.forge_subject = $3 || ':' || $4 END
                WHEN s.forge_subject IS NULL THEN u.github_user_id = $6
                ELSE starts_with(s.forge_subject, $3 || ':')
                     AND s.forge_host = $5 AND s.forge_user_id = $6 END
       )
   )
 ORDER BY s.id FOR UPDATE OF s;

-- name: RevokeGrantSessions :many
UPDATE sessions SET revoked_at = now()
 WHERE account_id = $1 AND id = ANY($2::uuid[]) AND revoked_at IS NULL
RETURNING id;

-- name: ReadGrantSessions :many
SELECT id, revoked_at FROM sessions
 WHERE account_id = $1 AND id = ANY($2::uuid[])
 ORDER BY id;
