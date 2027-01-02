# internal/account — tenancy identity persistence (E44.1)

The persistence surface for the ADR-057 / ADR-058 tenancy identity tables:
`accounts`, `installations`, and `account_members`. Stood up by migration
`0055` (#1825) on top of `0052`'s (#1854) `accounts` + `installations`
foundation.

The package owns account registration, grant changes, admission rechecks and
browser role reads. Keep SQL, projections and scans in the hand-maintained
`accountdb` mirror of `queries.sql`. **Keep the hand-written
`(*Queries).DBTX()` accessor in `db/queries.sql.go`** when comparing against a
disposable full-config `sqlc generate` run. It exposes the wrapped handle so
`grants.go` can require a pool and construct transaction-local queries.
Transaction, tenant and authorization decisions belong outside `db`.

## The three identity tables

- **`accounts`** — one row per tenant forge account. Forge-neutral natural key
  `UNIQUE (provider, account_key)`; `UNIQUE (id, provider)` anchors the
  composite FKs below. `provider TEXT NOT NULL DEFAULT 'github'` with a CHECK
  admitting `('github','gitlab')`.
- **`installations`** — one row per credential scope. `installation_ref TEXT`
  is the forge-neutral credential-scope key. A composite
  `FOREIGN KEY (account_id, provider) REFERENCES accounts (id, provider)
  ON DELETE CASCADE` pins an installation's provider to its account's. Carries
  the relocated `forge_base_url` / `oauth_base_url` endpoint columns (see
  Amendment A1 below).
- **`account_members`** — forge-neutral membership grants, the login-gate source
  for invitations and auto-join. `member_ref` holds the current forge login.
  Only a retired row has NULL here. `role TEXT` remains nullable.
  `UNIQUE (account_id, provider, member_ref)`, the same composite FK as
  installations with `ON DELETE CASCADE` (a grant has no meaning without its
  account), and a `BEFORE UPDATE` trigger reusing the shared
  `fishhawk_set_updated_at()` function from `0001`.

## The auto-join intersection query is PAIR-WISE (E44.3, generalized in E44.8 / #1832)

`ListAutoJoinAccountsByKeys` takes TWO string arrays — `account_keys` and
`granularities` — that are **positionally paired** and joined against
`accounts`, so index *i*'s key only ever matches index *i*'s granularity. The
pairing is expressed as two `unnest(...) WITH ORDINALITY` sources joined on
their ordinal (`g.ord = k.ord`) — the same guarantee as the two-argument
`unnest(keys, granularities)` it replaced (#2880), in a form sqlc's catalog
parses; for the equal-length arrays the caller always passes the two forms are
equivalent. It is deliberately NOT
`account_key = ANY(keys) AND granularity = ANY(granularities)`: those are
independent predicates whose cartesian product would admit a user who is merely
an org member of "acme" into an `enterprise`-granularity account keyed "acme"
(and a derived enterprise short code into an `organization` account of the same
key) — unauthorized admission in the login gate. The caller
(`auth.AdmissionResolver`) derives each key already bound to the granularity it
came from (`organization` / `enterprise` / `group` / `user`); see
`backend/internal/auth/README.md`. The `user` tier (E44.35 / #2925) is the
personal-namespace pair `{login, "user"}` — bound to the login itself, so an
`organization` account keyed by that same login is NOT admitted by it, and a
`user` account is NOT admitted by an org key of the same name.

## account_id threading

Migration `0055` threads a **nullable** `account_id UUID` column through the
eight root entities — `runs`, `campaigns`, the four `refinement_*` tables,
`api_tokens`, `audit_entries` — each with a per-table
`<t>_account_id_fkey FOREIGN KEY (account_id) REFERENCES accounts (id)
ON DELETE SET NULL` and an index. `ON DELETE SET NULL` (not CASCADE): deleting
an account nulls the reference rather than erasing runs or audit history.

`account_id` is **nullable throughout** — isolation is not enforced here. RLS
predicates (#1830) and handler authz (#1829) land in later E44 children; a later
child tightens `account_id` to `NOT NULL` once every row is populated. The
`0055` backfill sets `runs.account_id` from the `installations` mapping
(`installation_id::text = installation_ref`) — a no-op today because no writer
populates `installations` yet, so nil-`installation_id` CLI/local runs stay
NULL, bound to the single implicit Mode-1 account by a later child.

## Amendment A1 — per-forge endpoints live on installations

ADR-057 Amendment A1: the per-forge endpoint columns `forge_base_url` /
`oauth_base_url` (NULL = provider default endpoints, api.github.com /
github.com today) were relocated by `0055` **from `accounts` to
`installations`**. A forge-agnostic workspace spanning both a github.com install
and a gitlab.com group cannot share one per-account base URL, so the endpoints
belong per-installation. `0055` owns only column **location**; endpoint
**resolution** lands in E44.2 (#1826, `endpoints.go`).

## EndpointResolver — the per-installation endpoint reader (E44.2 / #1826)

`endpoints.go` is the first production reader of the Amendment A1 columns.
`EndpointResolver.ResolveInstallationEndpoints(ctx, provider, installationRef)`
looks up the installation via `GetInstallationByRef` and returns its recorded
`(forge_base_url, oauth_base_url)`:

- **both columns SET** → `(forgeBaseURL, oauthBaseURL, nil)` — the data-resident
  override the caller routes its per-installation client to. NULL columns are
  honored independently (a set forge with a NULL oauth returns `("...", "")`).
- **NULL column / not-found row (`pgx.ErrNoRows`)** → the empty string with a
  `nil` error: the intentional absence of an override, so the caller keeps its
  deployment default. A `nil` resolver / `nil` getter reports the same
  no-override default without a query (the no-database posture).
- **a REAL DB error** → propagated (`("", "", err)`) so the caller **FAILS
  CLOSED**. An endpoint-resolution fault must never silently fall back to the
  default host for a data-resident install — only an intentional absence
  (NULL/not-found) falls back.

The GitHub App token-mint consumer lives in `serve.go`: it late-binds
`githubapp.Client.ResolveBaseURL` (after the DB pool exists) to a closure that
calls this resolver with `provider="github"` and the `installationRef` the
githubapp client hands it — the stringified numeric GitHub App installation id,
which is exactly `installations.installation_ref`. The int64 stays inside the
GitHub-specific githubapp package (which owns the id → ref stringification); the
serve.go closure is a thin forge-neutral passthrough. Per-installation
REST-client routing and per-installation GitLab-client construction (both
needing a per-installation client factory) build on this resolver as follow-ups.

## GitLabProjectResolver — the exact-path installation reader (E45.46 / #3463)

`gitlabproject.go` is the `POST /v0/runs` forge seam: it lets the MCP / CLI
surfaces create a GitLab run (stamped with a registered `installation_ref`)
instead of the webhook receiver being the only entry point. It reads the same
`installations` table `EndpointResolver` does, through one hand-written sqlc
query, `ListGitLabInstallationsByProjectPath` (`provider = 'gitlab' AND
project_path = $1`, exact and case-sensitive — the binding the run-creation
authorization gate enforces; sqlc is not regenerated locally, and
`TestResolveGitLabProject_Postgres` drives the query against the real column
set so scan-order drift is caught).

- `ResolveGitLabProject(ctx, projectPath)` → `(GitLabInstallation, found, err)`.
  Trims the path; empty → not-found without a query. **Exactly one row
  resolves.** Zero rows → not-found. MORE than one row (two refs bound to one
  path, an operator error the schema does not forbid) is **AMBIGUOUS → not-found**,
  never an arbitrary first row — the same posture `Resolver.ResolveProvider`
  takes on a doubly-registered `account_key` — so the caller refuses with the
  registration remedy instead of stamping a credential handle that may belong
  to a different binding. A query error is **propagated** so the caller fails
  closed on a transient fault rather than minting an unattributed run.
- `ResolveGitLabInstallationByRef(ctx, ref)` is the reverse read (`provider =
  'gitlab'`) the single-run `GET /v0/runs/{id}` uses to surface a gitlab run's
  `forge_base_url`; `pgx.ErrNoRows` → not-found, any other error propagated.
- `GitLabInstallation{InstallationRef, ProjectPath, ForgeBaseURL}` projects the
  row; `ForgeBaseURL` collapses a NULL or whitespace-only column to `""` so the
  consumer's deployment-default fallback (`FISHHAWKD_GITLAB_BASE_URL`) fires
  for both states.
- A `nil` resolver / `nil` query surface reports not-found without a query
  (the no-database posture, mirroring `NewResolver`); `serve.go` wires it under
  the same `pool != nil` gate as `RepoProviders`, and the server refuses a
  gitlab run 503 `gitlab_unconfigured` when it is absent.

## RegionPinner — the cell-side region pin (E44.7 / #1831, ADR-062)

`region.go` records which region owns an account, from a signed handoff the
regional directory issued. The directory plane owns `(provider, account_key) ->
region`; this type is the cell's local record of that assignment, so the cell's
own reads can answer "is this account mine?" without a directory round-trip.

`Pin(ctx, provider, accountKey, region)` refuses in this order, each with a
typed error the HTTP layer maps onto a status:

- **`ErrRegionDisabled`** — the cell has no configured home region (or no query
  surface). The pin surface is then disabled ENTIRELY (ADR-062 A2.4): a cell
  that does not know which region it is cannot honor a residency claim, so it
  refuses rather than stamping an unverifiable value. A **nil** `*RegionPinner`
  reports the same thing rather than panicking, which is why the fail-closed
  decision lives here and not in every caller.
- **`ErrInvalidPin`** — empty provider, account key, or region.
- **`ErrRegionMismatch`** — the handoff names a region OTHER than this cell's
  own. The residency self-check: a valid signature is not authority to record
  another region's account here.
- **`ErrUnknownAccount`** / **`ErrAlreadyPinned`** — the conditional UPDATE
  matched no row, disambiguated by a follow-up read.

**First-write-wins lives in SQL, not in Go.** `PinAccountHomeRegion` is

```sql
UPDATE accounts SET home_region = $3, updated_at = now()
 WHERE provider = $1 AND account_key = $2
   AND (home_region IS NULL OR home_region = $3)
RETURNING *;
```

The guard clause matches only a row that is unpinned or already pinned to the
SAME region, so two concurrent pins proposing different regions serialize on the
row lock and exactly one can match — there is no check-then-act window to race
(ADR-062 A2.3). `region_test.go` pins this with a four-goroutine concurrent test
under `-race` against real Postgres: exactly one winner, and the stored value
never moves afterwards.

The statement is **UPDATE-only on purpose**: it must never create an account. A
handoff naming an account this cell has never heard of matches no row and is
refused (`ErrUnknownAccount`), not silently materialized — otherwise a signed
handoff would be an account-creation primitive (ADR-062 A2.5).

Re-pinning an account to the region it already holds MATCHES the row and is a
no-op. That idempotence is what makes replay safe: the handoff's nonce and
expiry bind one issuance but are not consumed against a store, so replaying an
unexpired handoff verbatim changes nothing. See
`backend/internal/server/regionpin.go` for the HTTP middleware that verifies the
handoff before calling this, and `docs/deploy/regional-cells.md` for the
two-plane topology.

## Single-tenant deployment profile (ADR-057 Mode 1, E44.9 / #1833)

`singletenant.go` bootstraps the implicit account for a self-hosted install.
The admission resolver needs an existing account. Without this profile the
operator can use `fishhawkd account create` and `fishhawkd member invite`
to admit the first user.

`EnsureSingleTenantAccount(ctx, q, cfg, logger)` upserts a single row through
`UpsertSingleTenantAccount`, the only query that writes `auto_join_role`. The
write is `ON CONFLICT (provider, account_key) DO UPDATE`, so every restart
converges the row on the configured profile without minting a second account,
and `home_region` is absent from BOTH the insert list and the update set —
`PinAccountHomeRegion` owns that column first-write-wins, and a boot-time upsert
re-running on every restart must never clear a pin
(`TestEnsureSingleTenantAccount_LeavesHomeRegionAlone`).

### Enablement is the account key, and only the account key

Every `FISHHAWKD_SINGLE_TENANT_*` flag defaults to EMPTY; the
`github` / `enterprise` / `member` defaults are applied INTERNALLY by
`resolveDefaults`, only after enablement. Making them flag defaults would force
a choice between enabling the profile on every hosted boot and making the
missing-key guard unreachable. The three states:

| Configuration | Behavior |
|---|---|
| Nothing set | `(uuid.Nil, false, nil)` — bootstrap skipped, no write, hosted behavior unchanged |
| Account key set | bootstrap runs; omitted fields filled from the internal defaults |
| Any other field set, key EMPTY | `ErrSingleTenantMissingAccountKey`, which the caller turns into a startup abort |

The third row is the load-bearing one. Reading a half-configured profile as
"hosted" boots a deployment with **no admitting account** — nobody can sign in,
and nothing says why. That is the failure this profile exists to prevent, so it
fails closed instead.

`SingleTenantConfig.Resolved()` is the exported, read-only **diagnostic** view
of the profile: it delegates verbatim to the internal `resolveDefaults`, so a
caller OUTSIDE this package (the server's no-admitting-account denial log,
#2468) can report the EFFECTIVE configuration — every field trimmed, the
`github` / `enterprise` / `member` defaults filled — rather than the raw, still
empty flag values. It is a view, not a predicate: `Enabled()` remains the SINGLE
enablement signal, and a caller must gate on `Enabled()` before reporting a
`Resolved()` view. Because both the diagnostic and `EnsureSingleTenantAccount`
resolve through the same `resolveDefaults`, they can never describe different
effective profiles.

### Fail-closed branches

| Branch | Result |
|---|---|
| Partial configuration (above) | `ErrSingleTenantMissingAccountKey` |
| Granularity outside `enterprise` / `organization` / `group` / `user` | error naming the flag + accepted set (mirrors `accounts_granularity_check`, so the operator sees a message instead of SQLSTATE 23514) |
| Provider outside `github` / `gitlab` | error naming the flag (mirrors `accounts_provider_check`) |
| Empty `AutoJoinRole` on a directly-constructed config | error — `ListAutoJoinAccountsByKeys` selects only `auto_join_role IS NOT NULL`, so a NULL role disables auto-join. Unreachable through the flag path, where `resolveDefaults` fills `member`; `Validate` is the guard for direct construction |
| Configured profile, nil query surface (no `FISHHAWKD_DATABASE_URL`) | error — never a silent skip |
| Upsert fails | wrapped error; no id, no partial success |

Validation runs BEFORE the write, so an invalid profile never leaves a row
behind. `serve.go` aborts startup on any of these.

`singletenant_test.go` covers each branch, and the create / idempotence /
in-place-update / home-region cases run against real Postgres through the
production `accountdb.Queries`. The cross-layer proof that the bootstrapped
account actually admits a member — real bootstrap, then the real
`MembershipResolver` — lives in
`backend/internal/auth/membership_test.go`
(`TestMembershipResolver_AdmitsViaSingleTenantBootstrap`, plus a
non-matching-granularity negative twin). Operator guide:
`docs/deploy/self-hosted.md`.

## Omitted-field convention for account upserts (E45.36 / #2975)

**An account upsert is declarative for the columns its caller owns — an
omitted optional input writes NULL, so a re-run makes the row match what was
supplied — and preserves, by omitting them from both the insert column list
and the DO UPDATE SET, every column another writer owns.**

| Column | Convention |
|---|---|
| `display_name` | declarative in both `UpsertAccount` and `UpsertSingleTenantAccount` |
| `granularity` | declarative in both `UpsertAccount` and `UpsertSingleTenantAccount` |
| `home_region` | owned by `PinAccountHomeRegion` (first-write-wins, ADR-062); absent from BOTH upserts |
| `auto_join_role` | owned by `UpsertSingleTenantAccount`, declarative there; absent from `UpsertAccount` |

The stakes differ by column: `home_region` and `auto_join_role` are pins other
logic depends on (region routing, the login gate's auto-join admission), so
silently clearing one on an unrelated re-run is a real defect — a cosmetic
field like `display_name` is not. Deciding which upsert owns a column, not
whether omission is declarative or additive, is the actual choice; a caller
that genuinely wants additive semantics for a caller-owned field needs a
distinct verb, not a COALESCE inside this upsert.

For the next column added to `accounts`: decide who owns it. If it is not
this upsert's caller, leave it out of both the insert column list and the DO
UPDATE SET — do not write it and do not COALESCE it.

Tests pinning each branch: `TestCreateAccount_PreservesHomeRegionPinAndClearsDisplayName`
(`registry_test.go`, domain layer) and `TestRunAccountCreate_WritesRowAndIsIdempotent`
(`backend/cmd/fishhawkd/account_test.go`, CLI layer) both assert a re-run
clears `display_name` and preserves a pinned `home_region` in the same pass.
`TestEnsureSingleTenantAccount_LeavesHomeRegionAlone` is the `UpsertSingleTenantAccount`
precedent this generalizes.

## Operator registry surface (`registry.go`, E45.33 / #2923)

`registry.go` is the multi-tenant analog of the single-tenant bootstrap: the
supported write path for the `accounts` / `installations` rows that GitLab run
creation is authorization-gated on. `gitLabProjectRegistry.AuthorizedGitLabProject`
(`backend/cmd/fishhawkd/serve.go`) admits a GitLab trigger only when an
`installations` row (provider `gitlab`, `installation_ref` `gitlab:<project-id>`)
resolves to an `accounts` row whose `account_key` equals the project path's
namespace segment — yet `UpsertInstallation` / `UpsertAccount` had no production
caller, so operators were reduced to hand-written SQL. `CreateAccount` /
`RegisterInstallation` back the `fishhawkd account create|list` /
`installation register|list` subcommands (`backend/cmd/fishhawkd/`), which stay
thin flag-parsing shells over this domain surface so the logic is unit-testable
against the `RegistryQueries` fake.

Since E45.26 / #2877 that gate binds the payload's project PATH exactly rather
than at namespace level, so `RegisterInstallation` additionally REQUIRES a
`ProjectPath` for a gitlab registration — see below.

Both validation vocabularies are reused from `singletenant.go`: `accountProviders`
/ `accountGranularities` (the `accounts_provider_check` /
`accounts_granularity_check` mirrors) are now package-scoped and shared, so the
constraint literals live in exactly one place.

### `CreateAccount` deliberately does NOT write `auto_join_role`

`auto_join_role` is the single-tenant profile's concept — `UpsertSingleTenantAccount`
is its only writer. A multi-tenant account admits members via invited grants, not
an auto-join policy, so `CreateAccount` calls `UpsertAccount` (which never touches
that column) with a `nil` `DisplayName` for the empty case. It likewise never
touches `home_region` — see "Omitted-field convention for account upserts" above.
Granularity defaults per provider: `organization` for github, `group` for gitlab
(a GitLab namespace is a group), exported as `DefaultGranularityGitHub` /
`DefaultGranularityGitLab`.

### The account-existence check is a DISTINCT control, not FK reliance

`RegisterInstallation` resolves the owning account by `(provider, account_key)` and,
on `pgx.ErrNoRows`, refuses with an error wrapping `ErrAccountNotFound` that names
the `fishhawkd account create` remedy — it NEVER materializes the account. This is
the load-bearing gate: a GitLab payload is authenticated by a shared token with no
signature over the body, so the project it names is untrusted and authorization
must be an operator decision recorded server-side; a path that conjured the account
would hollow that out.

This check is **not redundant** with the composite
`FOREIGN KEY (account_id, provider) REFERENCES accounts (id, provider)` (migration
`0052`). Both reject the write, but the FK surfaces only an opaque SQLSTATE 23503 an
operator cannot act on and a typo'd namespace would read as an infrastructure fault.
This is why the counterfactual test (`TestRegisterInstallation_UnknownAccountRefuses`
and its CLI twin) asserts error IDENTITY (the message naming the key and the remedy)
**plus** a zero-row state read — deleting the Go check leaves the command still
exiting non-zero, so a bare non-zero-exit assertion would read as a false GREEN.

### Fail-closed branches

| Branch | Result |
|---|---|
| Empty account key / provider not in `accountProviders` / granularity not in `accountGranularities` | error wrapping `ErrValidation`, naming the offending value |
| `installation_ref` not matching the per-provider shape (`gitlab:<+int>` / bare `+int`) | error wrapping `ErrValidation` (`ValidateInstallationRef`) |
| Non-`https` / malformed `--forge-base-url` / `--oauth-base-url` | error wrapping `ErrValidation` (via `ValidateResolvedBaseURL`) |
| Named account does not exist | error wrapping `ErrAccountNotFound`, naming the `account create` remedy; installation write never reached |
| Any other DB fault from `GetAccountByKey` | propagated verbatim (neither validation nor not-found), so the CLI maps it to a failure exit |

`ErrValidation` and `ErrAccountNotFound` are exported so the CLI switches on error
KIND (`errors.Is`) for its usage-vs-failure exit-code split rather than matching a
message that could be reworded. `registry_test.go` pins one case per branch; the
committed-state, idempotence, and cross-boundary tests
(`TestInstallationRegister_AdmitsGitLabProjectThroughTheGate`, driving the CLI
through to the shipped `gitLabProjectRegistry`) live in
`backend/cmd/fishhawkd/{account,installation}_test.go`. Operator guide:
`docs/deploy/gitlab.md`.

## Workspace grants and browser roles (#6656)

The workspace-grant migration keeps every old grant active and unbound at revision 1. It never
infers a holder from users or sessions. A populated `(forge_host, forge_user_id)`
reserves the canonical authority (including an explicit port) and positive
numeric ID within the workspace and provider, across **all** states. Revocation
keeps the login occupied. Only replacement moves it to `retired_member_ref`,
retaining the revoked row and its identity reservation.

`MemberInventory` lists all states. `ChangeMember` in `member_lifecycle.go`
takes a `MemberChange` with provider, account key and exact login. Existing
rows require the listed UUID and positive revision. Invalid input wraps
`ErrValidation`, a missing account wraps `ErrAccountNotFound` with the
`account create` remedy, and a stale selection returns a grant conflict.
The legacy upserts are compatibility queries. Neither sign-in nor the operator
commands use them.

- An invitation without a grant UUID and revision only creates. A selected active re-invite
  sets the role and converts automatic membership to `invited`. Require an
  explicit role for an existing admin. Preserve the binding except when
  converting enterprise auto-join with proof. That conversion enrolls the
  holder and ends conflicting sessions. Invitations skip the live list.
- Enrollment records independently verified proof, including on a revoked
  row. Rename requires the same host and ID and a free login. Both preserve
  UUID, origin, role and revocation. Only explicit renewal reactivates a
  revoked current grant. Automatic grants still require their policy.
  Enterprise auto-join stays unbound, even during removal.
- Revoke retains the first revocation time and can repeat the session sweep.
  Replacement sweeps again and retires the revoked bound predecessor.
  A new host or ID gets a fresh invitation. Unsupported authorities allow
  explicit unbound replacement. With proof matching a retired host and ID
  at this login in this workspace, replacement restores that UUID at a new
  revision. Only on this return may the revoked predecessor be unbound,
  in which case the transaction deletes it after the sweep. Both paths
  start as an invited member without inheriting admin.

### Transactions and sessions

`WithGrantTransaction` uses READ COMMITTED, sets and verifies the nonzero
`app.account_id` even with RLS bypass, then locks the account `FOR NO KEY UPDATE`
before the grant. Foreign-key inserts can still reference the account.
Keep explicit tenant predicates. Recheck the selected state, reservations
and applicable policy after waits. Forge calls stay outside locks.
`AutoJoinGrant` conditionally inserts under the enabled policy. A concurrent
winner must match the automatic grant and evidence. Sign-in never overwrites
or renews a grant. Issuance rechecks the snapshot before writing the user,
session and exact `sessions.admitted_grant_id` together.

Material changes increment the revision. A no-op preserves `updated_at`.
An update leaving an active admin must be strictly newer than every live
linked session's `issued_at`. On timestamp collision roll back and retry once
in a fresh transaction with the original selection, then report conflict.
Revocation and retirement can still proceed.

Enrollment ends conflicting sessions linked to this grant. Revoke and
replacement end **all** its linked sessions, including conflicting holders,
and matching unlinked sessions in this workspace, even idle ones. For unlinked
sessions use provider, host and ID across renames, or provider and numeric
user ID when all observation fields are NULL. Without a known holder use the
exact qualified observed subject, falling back to provider and current login
only without an observation. These fallbacks apply only to termination.
Never follow another grant's link. Lock the target IDs, compare the returned
and re-read sets and revocation state, and report the count only after commit.
A partial sweep or failed grant write rolls back the whole operation.

### Browser admin

`Store.MemberRole` serves write authorization and repository visibility.
Authenticated cookie evidence belongs only to the original valid user,
session and workspace. The tenant-scoped read requires the exact live session,
both expiries, matching provider and current qualified login, active linked
grant, `issued_at >= updated_at`, local automatic policy where applicable and
explicit `admin`. A binding must match both the stored observation and verified
cookie identity. An unbound grant still requires the exact admission and can
transfer with a recycled login. If a retired bound grant occupied this login,
a session with a verified ID gets only member access on the unbound successor.
Enroll the new holder and sign in again to use its admin role.
No live forge lookup runs here. A missing, orphaned or stale link gives no
admin privileges, even with a 0142 observation. NULL and unknown roles also confer only member access.
Database and tenant errors propagate as 503.

`credentials.go` answers the same question for credentials that are created
for later use. `ApproveAsAdmin` lets the session's admin write an OAuth
approval that records the entry and its revision, and `StillAdmin` accepts
exactly that revision when tokens are written. Both check in the writing
transaction. So every statement that changes an entry must raise
`grant_revision` (`TestEntryWritersRaiseRevision`). `LoginMayCreateToken` covers the accountless device-login
token: every entry of the person, in all workspaces, must be an active admin
entry. In doubt it refuses. The matching and HTTP rules are in
[the server's auth topic](../server/docs/auth.md#who-may-create-a-credential-credential_rolego).

See the [operator guide](../../../docs/deploy/self-hosted.md#managing-workspace-grants)
and the transaction, lifecycle and role cases in `grants_test.go`,
`members_test.go` and `roles_test.go`.

## `RegisterInstallation` requires a `ProjectPath` for gitlab (E45.26 / #2877)

The GitLab authorization gate now admits a trigger only when the payload's
`path_with_namespace` equals the installation's recorded `project_path`
EXACTLY (migration `0078`), so a gitlab installations row carrying none is
UNBOUND and refuses every trigger. `RegisterInstallation` therefore refuses to
create one: `ValidateGitLabProjectPath` requires a non-empty trimmed path of the
form `<namespace>/<project>` with EVERY component non-empty after trimming
whitespace (`acme//widgets`, `acme/platform//widgets`, `acme/widgets/`,
`acme/ /widgets` and `acme/platform/ ` are refused, because GitLab never
canonicalises a path carrying an empty or whitespace-only component) whose namespace segment
equals the resolved `account_key`, each failure wrapping `ErrValidation` and
naming the offending values. The shape half of that rule is exported as
`ProjectPathWellFormed(path) bool` (E45.43 / #3348) so the onboarding-readiness
endpoint, which has no account key to bind against, validates a nested GitLab
path with the same predicate instead of restating it (`TestProjectPathWellFormed`
pins the accept/reject table). That keeps the fail-closed refusal a purely historical artifact — the
shape a pre-0078 row has — rather than something the supported write path can
newly produce.

The split is on the **FIRST** separator only. GitLab groups nest
(`acme/platform/widgets`), and the authorizer derives the namespace with the
same `strings.Cut`, so splitting any other way here would validate a shape the
gate then rejects.

The rule is **gitlab-only**. A github installation's identity arrives inside an
HMAC-signed payload and resolves through the installation id, so it records no
project path; any supplied one is ignored rather than persisted, and requiring
the flag there would be a gratuitous CLI contract break.

The path is stored **trimmed** and compared **case-sensitively**: GitLab
canonicalises project path case, so a case difference names a different project.
A stray flag-quoting space would otherwise produce a row that never admits
anything.
