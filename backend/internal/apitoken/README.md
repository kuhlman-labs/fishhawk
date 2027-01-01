# `backend/internal/apitoken`

Scoped `fhk_` bearer tokens: issue, authenticate, list, revoke. Only the
sha256 of the plaintext is stored (`api_tokens.token_hash`); the plaintext is
returned once, on the issuing call.

## Tenancy contract (#4506)

`api_tokens.account_id` (migration 0055, nullable, FK to `accounts(id)`) binds
a token to a workspace account. `Authenticate` returns it as `Token.AccountID`
and bearerAuth threads it onto `Identity.AccountID`, which the
account-ownership middleware and the list surfaces bound requests by. NULL is
untenanted: the identity resolves accountless (the operator view).

| Mint path | Repository call | `account_id` | Why |
|---|---|---|---|
| `POST /v0/tokens`, tenanted caller | `IssueForAccount` | caller's account | the minted bearer must not leave the caller's account |
| `POST /v0/tokens`, untenanted bearer | `Issue` | NULL | operator caller; unchanged. A browser session needs a workspace |
| `POST /v0/tokens/login` | `IssueIdentifiedOAuth`, `IssueOAuth` or `IssueRatificationOAuth` | NULL | every device-login path checks operator-repo permission without a bearer account |
| `fishhawkd token issue` | `Issue` | NULL, by design | operator bootstrap credential; its holder already has database access |
| first-officer seat attach | `Issue` | NULL at the row | bearerAuth binds a seat identity to its anchor's account at auth time (`resolveFirstOfficerSeat`) |

Who may use each path is in
[the server's auth topic](../server/docs/auth.md#who-may-create-a-credential-credential_rolego).

- `IssueForAccount` is a REQUIRED `Repository` method, not an optional seam, so
  no wiring gap can turn a tenanted mint into an untenanted one (the
  E44.11 / #2074 rule). It fails closed: an empty or malformed account id is
  an error from `uuid.Parse`, never a silent untenanted mint, and an id with no
  `accounts` row fails on the FK. No row is written on any failure.
- `Issue` and `IssueForAccount` share one `CreateToken` query; a nil account
  writes NULL.
- Pinned by `TestIssueForAccount_PersistsAccount` and
  `TestIssueForAccount_RefusesInvalidAccount` (`postgres_test.go`, real
  Postgres, committed rows read back by SQL); the handler side is in
  `backend/internal/server/README.md` § "`POST /v0/tokens` mint ceiling".

## Dedicated ADR credentials (#6355)

`RatificationIssuer.IssueRatificationOAuth` accepts a verified
`identity.ForgeUser` by value. The caller must first match the device owner
to the independently observed permission holder and check the required
permission. The issuer validates that observation before generating a secret.
One `CreateOAuthToken` insert stores the hash, fully qualified subject, provider,
`oauth` method, canonical forge authority (including any explicit port),
positive numeric forge user ID and exactly `["adr:ratify"]`. Static issuance
and `IssueOAuth` leave both forge columns NULL, even if a custom token
spells the reserved scope.

**Ordinary sign-ins store the account too.** `IssueIdentifiedOAuth` writes the
same two columns for an ordinary `fishhawk token login`, so that a later holder
of the same login is not taken for the user who signed in. It refuses
`adr:ratify`. A dedicated credential therefore needs both: the columns
and the sole scope `adr:ratify`. Ordinary tokens issued before this change, and sign-ins
whose provider could not verify the number, keep NULL. Signing in again stores
it. Tokens of the OAuth server (`fho_`) have no such columns.

**The `api_tokens` row is authoritative.** Appending `api_token_issued` is
best effort. Its absence cannot invalidate a committed credential, and an
event cannot establish current authority. Later authorization must re-read
that exact ID, check revocation (`GetByID` includes revoked rows), method,
sole scope and account, and match provider, subject, host and ID against the
request and a fresh independent forge observation. The binding alone grants
no approval. Manual ratification and the human plan gate remain unchanged.

### Inventory and rotation

After 0141, operators can find dedicated credentials by scope and binding
with this read-only query. A NULL `revoked_at` means the row is active.

```sql
SELECT id, subject, provider, forge_host, forge_user_id, created_at, revoked_at
  FROM api_tokens
 WHERE auth_method = 'oauth'
   AND account_id IS NULL
   AND scopes = ARRAY['adr:ratify']::text[]
   AND forge_host IS NOT NULL AND forge_user_id IS NOT NULL
 ORDER BY created_at, id;
```

Keep the ID printed at opt-in login. `fishhawk token list` reads the ordinary
credential store and omits dedicated credentials. To rotate, the owner
revokes the reviewed ID with `DELETE /v0/tokens/{token_id}` and runs
`fishhawk token login --provider <github|gitlab> --adr-ratify` with the
chosen provider. A non-owner cannot revoke through the API. Removing a
local file leaves the server token active. Preserve ordinary credentials,
other backend entries and the other provider's file.

### Rollout and rollback

Before merge, the operator records the dry-run summary from
the [token-migrate](../../../.agents/skills/token-migrate/SKILL.md) skill.
Review active unbound OAuth tokens and literal reserved scopes separately.
On 0140 every row is unbound. This read-only inventory can flag an ID in
both groups.

```sql
SELECT id, auth_method IS NOT DISTINCT FROM 'oauth' AS oauth,
       'adr:ratify' = ANY(scopes) AS reserved
  FROM api_tokens
 WHERE revoked_at IS NULL
   AND (auth_method = 'oauth' OR 'adr:ratify' = ANY(scopes))
 ORDER BY id;
```

0141 adds no defaults or backfill. Immediately after migration, before
enabling issuance, confirm this count is zero. Later it also counts ordinary
sign-ins.

```sql
SELECT count(*) AS unexpected_bindings
  FROM api_tokens
 WHERE forge_host IS NOT NULL OR forge_user_id IS NOT NULL;
```

Scope promotion only widens eligible
subsets of the operator defaults. Those defaults exclude `adr:ratify`, so
neither a dedicated credential nor a custom literal scope is promoted.
Promotion cannot create proof. Review, revoke or reissue affected custom
tokens. Only a fresh login obtains a binding. Missing inventory leaves
impact unknown. Shipping without operator migration requires `migrated=0`
and no unresolved impact.

A server version from before ordinary sign-ins stored the account takes any
stored account as proof for a repository rule, so an ordinary token could claim
a vacant captain seat there. Do not run such a version beside the new one, and
before a rollback to it revoke the ordinary tokens that store an account. Their
owners sign in again afterwards. This read-only query lists them.

```sql
SELECT id, subject, provider, created_at FROM api_tokens
 WHERE forge_user_id IS NOT NULL AND revoked_at IS NULL
   AND scopes <> ARRAY['adr:ratify']::text[]
 ORDER BY created_at, id;
```

Quiesce issuance for rollback, revoke affected IDs and verify ordinary
siblings still work. Keep 0141 for a binary rollback. If schema reversal
is necessary, rehearse on a disposable database, back up and stop new
readers and writers. From clean 0141 reverse only that migration to clean
0140, retaining the stage clock. This permanently discards bindings.
Reapply 0141 before restarting new readers and require fresh opt-in login.

## sqlc projections

Run `sqlc generate` in a disposable copy of `backend/` using the full config.
Compare only `internal/apitoken/db/queries.sql.go` and the `ApiToken` model
in `db/models.go`. Keep unrelated generated models out of this package's
change. All six row-returning queries project `account_id`, `forge_host` and
`forge_user_id`. `TestPostgres_RatificationTokenRoundTrip` checks issuance,
authentication, lookup, listing and revocation against committed rows.
`TestOperatorDefaultScopes_RatificationIsolation` in `cmd/fishhawkd` checks
the shipped defaults and both migration modes.

## Inventory: OAuth-login tokens minted before the client binding (#4627)

`POST /v0/tokens/login` now binds the presented forge token to the
deployment's own device OAuth client before it mints. Rows minted before that
change were verified by token owner only. This change revokes and rewrites
nothing; for routine review, list the active OAuth-login rows (read-only):

```sql
SELECT id, subject, provider, scopes, created_at, last_used_at
  FROM api_tokens
 WHERE auth_method = 'oauth'
   AND revoked_at IS NULL
 ORDER BY created_at;
```

- Compare `created_at` with the deploy time of the binding; rows minted after
  it went through the client check.
- Owner path: `DELETE /v0/tokens/{token_id}` as the token's subject.
- Operator path, for a reviewed ID only (superuser or BYPASSRLS with update permission, expect `UPDATE 1`):
  `UPDATE api_tokens SET revoked_at = now() WHERE id = '<reviewed-id>' AND revoked_at IS NULL;`
- For ordinary credentials the holder re-mints with `fishhawk token login`
  against the deployment's own device client. For a dedicated credential
  use the opt-in login above.

## Inventory: pre-existing untenanted tokens held by tenanted members

Before #4506, `POST /v0/tokens` minted untenanted tokens even for workspace
members. After the workspace-grant migration use this read-only inventory with full row visibility.
It still selects only **unrevoked, accountless** API tokens with a grant
candidate. A token can appear in multiple workspaces or beside both a current
and a displaced login. Count distinct token IDs, and keep grant history
separate from active grants.

```sql
SELECT t.id, t.subject, t.auth_method, t.scopes, t.created_at, t.last_used_at,
       t.provider, t.forge_host, t.forge_user_id,
       m.account_id, m.id AS grant_id, m.role, m.member_ref, m.retired_member_ref,
       CASE WHEN m.retired_member_ref IS NOT NULL THEN 'retired'
            WHEN m.revoked_at IS NOT NULL THEN 'revoked'
            ELSE 'active' END AS grant_status,
       CASE WHEN t.forge_user_id IS NOT NULL AND m.forge_user_id IS NOT NULL
            THEN 'immutable' ELSE 'login only - review' END AS match_basis
  FROM api_tokens t
  JOIN account_members m ON
       (t.provider = m.provider AND t.forge_host = m.forge_host
        AND t.forge_user_id = m.forge_user_id)
    OR ((t.forge_user_id IS NULL OR m.forge_user_id IS NULL)
        AND t.subject = m.provider || ':' || coalesce(m.member_ref, m.retired_member_ref))
 WHERE t.account_id IS NULL AND t.revoked_at IS NULL
 ORDER BY t.created_at, t.id, m.account_id, m.id;
```

- An immutable match follows provider, canonical host (including port) and
  numeric ID across renames. Two different pinned holders never match by
  login. A revoked or retired match records history only.
- If either side lacks proof, even a single qualified login match is
  ambiguous. Reuse can point to the wrong person. An old subject after a
  rename can be missed entirely, as can a numeric `member_ref` where the
  subject uses a login. Review prior subjects independently. Never infer a
  binding or revoke from this report alone.
- Operator bootstrap and device login tokens may intentionally be accountless.
  For rotation, revoke each reviewed ID as its owner and reissue ordinary
  workspace credentials through `POST /v0/tokens` from a tenanted session.
  For removal, [remove operator repository permission first](../../../docs/deploy/self-hosted.md#removing-access),
  then inventory account-bound and accountless API tokens (including dedicated
  tokens) and OAuth server grants separately.
