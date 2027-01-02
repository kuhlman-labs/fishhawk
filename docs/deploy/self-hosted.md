# Self-hosted (Mode 1): the single-tenant profile

ADR-057 defines two deployment modes. This is **Mode 1** — one customer runs
`fishhawkd` inside their own perimeter against their own forge (GitHub
Enterprise Server, an EMU / data-resident `<slug>.ghe.com` tenant, or a
self-managed GitLab). For **Mode 2**, the multi-region hosted service, see
[hosted-regional.md](hosted-regional.md).

Mode 1 is not a separate build or a separate code path. It is the same
multi-tenant core (E44.1–E44.8) with tenancy **short-circuited to one implicit
tenant**: a single `accounts` row, created at startup from deployment config,
carrying an `auto_join_role`. The usual login gate checks grants and auto-join
policy for that account. For an upgrade, follow the
[workspace-grant migration rollout](#rolling-out-workspace-grants) before opening sign-in.

## Why the profile exists

Browser sign-in requires an existing workspace. The profile creates it on
startup. To create it manually or invite a specific person, see
[Bootstrapping without the auto-join profile](#bootstrapping-without-the-auto-join-profile).

## Enablement: the account key, and only the account key

Every `FISHHAWKD_SINGLE_TENANT_*` variable defaults to empty.
`FISHHAWKD_SINGLE_TENANT_ACCOUNT_KEY` alone decides the mode:

| Configuration | Startup behavior |
|---|---|
| Nothing set | Bootstrap skipped. Hosted multi-tenant behavior, unchanged. |
| Account key set | Bootstrap runs. Any omitted field is filled from the internal defaults (`github` / `enterprise` / `member`). |
| Another `SINGLE_TENANT_*` field set, key EMPTY | **Startup ERROR** naming the missing `--single-tenant-account-key`. |

The third row is the load-bearing one. Silently reading a half-configured
profile as "hosted" boots a deployment with no admitting account, in which
nobody can sign in and nothing says why — the exact failure this profile
exists to prevent.

The bootstrap is idempotent (`ON CONFLICT (provider, account_key) DO UPDATE`),
so every restart converges the row on the configured profile without minting a
second account, and it never writes `home_region` — the regional pin
(`PinAccountHomeRegion`) owns that column.

### Fail-closed postures

| Configuration | Behavior |
|---|---|
| Any `SINGLE_TENANT_*` field set with an empty account key | startup error naming `--single-tenant-account-key` |
| Granularity outside `enterprise` / `organization` / `group` / `user` | startup error naming `--single-tenant-granularity` and the accepted set (rather than a raw SQLSTATE 23514 from `accounts_granularity_check`) |
| `user`-granularity account key whose casing differs from the authenticated login | **sign-in denied** at the login gate — the `login == account_key` comparison is byte-exact, with NO case normalization. Set the account key to the login EXACTLY, including case (see the personal-namespace section below) |
| Provider outside `github` / `gitlab` | startup error naming `--single-tenant-provider` |
| Empty auto-join role (direct construction only; the flag path defaults to `member`) | startup error — `ListAutoJoinAccountsByKeys` selects only accounts whose `auto_join_role IS NOT NULL`, so a NULL role disables auto-join |
| Account key set, `FISHHAWKD_DATABASE_URL` unset | startup error — a configured profile with no database is never a silent skip |
| Bootstrap write fails | startup error carrying the DB error |

## Profile env matrix

| Env var | Flag | Empty means |
|---|---|---|
| `FISHHAWKD_SINGLE_TENANT_ACCOUNT_KEY` | `--single-tenant-account-key` | hosted multi-tenant (no bootstrap) |
| `FISHHAWKD_SINGLE_TENANT_GRANULARITY` | `--single-tenant-granularity` | `enterprise`, once the key is set. Accepted: `enterprise` / `organization` / `group` / `user` |
| `FISHHAWKD_SINGLE_TENANT_AUTO_JOIN_ROLE` | `--single-tenant-auto-join-role` | `member`, once the key is set |
| `FISHHAWKD_SINGLE_TENANT_DISPLAY_NAME` | `--single-tenant-display-name` | NULL |
| `FISHHAWKD_SINGLE_TENANT_PROVIDER` | `--single-tenant-provider` | `github`, once the key is set |

The account key is the forge-neutral natural key, matching the granularity: a
GitHub enterprise slug (`enterprise`), a GitHub org login (`organization`), a
GitLab group full path (`group`), or — for the `user` tier — the **owner's
forge login** itself. For `user` granularity the key must equal the
authenticated login EXACTLY, including case: the login-gate comparison is
byte-exact and performs no normalization, so a casing mismatch denies the very
first sign-in of a fresh install (see [Personal-namespace install](#personal-namespace-install)).

## GHES / EMU endpoints

A self-hosted install almost always overrides the GitHub endpoints too (E44.2 /
#1826). All empty is the `github.com` / `api.github.com` posture; set them
together.

| Env var | Flag | Empty means |
|---|---|---|
| `FISHHAWKD_GITHUB_API_URL` | `--github-api-url` | `https://api.github.com` |
| `FISHHAWKD_GITHUB_UPLOAD_URL` | `--github-upload-url` | `https://uploads.github.com` |
| `FISHHAWKD_OAUTH_AUTHORIZE_URL` | `--oauth-authorize-url` | `https://github.com/login/oauth/authorize` |
| `FISHHAWKD_OAUTH_TOKEN_URL` | `--oauth-token-url` | `https://github.com/login/oauth/access_token` |
| `FISHHAWKD_OAUTH_USER_URL` | `--oauth-user-url` | `https://api.github.com/user` |
| `FISHHAWKD_OAUTH_ORGS_URL` | `--oauth-orgs-url` | `https://api.github.com/user/orgs` |

A GitLab-backed install sets `FISHHAWKD_GITLAB_BASE_URL` instead; note the two
GitLab surfaces are configured asymmetrically — the login-gate group lister
needs only the base URL (it authenticates as the signing-in user), while the
forge / work-item provider additionally needs `FISHHAWKD_GITLAB_TOKEN`. See
[gitlab.md](gitlab.md).

Also required, as in any deployment: `FISHHAWKD_DATABASE_URL`, the GitHub App
credentials (`FISHHAWKD_GITHUB_APP_ID` +
`FISHHAWKD_GITHUB_APP_PRIVATE_KEY_FILE`), and the OAuth trio
(`FISHHAWKD_OAUTH_CLIENT_ID` / `_SECRET` / `_CALLBACK_URL`) — all three of the
last must be set together or startup fails. `FISHHAWKD_OAUTH_CLIENT_SECRET` also
authenticates the token-login client check (#4627): `POST /v0/tokens/login`
mints only for a forge token issued to this deployment's own device OAuth
client, so `fishhawk token login --client-id` must name that client (or be
omitted, letting the CLI discover it).

## Install

The image and chart are the ones the hosted service runs; only the values
differ.

```sh
helm upgrade --install fishhawk deploy/helm/fishhawk \
  -f deploy/helm/fishhawk/values-prod.yaml \
  --set singleTenant.accountKey=acme-corp \
  --set singleTenant.granularity=enterprise \
  --set config.githubApiUrl=https://ghes.acme.example/api/v3 \
  --set config.oauthAuthorizeUrl=https://ghes.acme.example/login/oauth/authorize \
  --set config.oauthTokenUrl=https://ghes.acme.example/login/oauth/access_token \
  --set config.oauthUserUrl=https://ghes.acme.example/api/v3/user \
  --set config.oauthOrgsUrl=https://ghes.acme.example/api/v3/user/orgs
```

`values-single-tenant.yaml` ships the same posture as a COMPLETE profile rather
than a commented example, so the install reduces to substituting the hostname and
account key:

```sh
helm upgrade --install fishhawk deploy/helm/fishhawk \
  -f deploy/helm/fishhawk/values-single-tenant.yaml \
  --set ingress.host=fishhawk.acme.example \
  --set singleTenant.accountKey=acme-corp
```

### The fail-closed posture survives templating

fishhawkd REFUSES to start when any `FISHHAWKD_SINGLE_TENANT_*` key is set while
the ACCOUNT KEY is empty — a deployment with no admitting account is one nobody
can sign in to. That refusal is only reachable if the chart hands the
half-configured profile to the pod UNCHANGED, so the chart does exactly that: it
renders each key it is given verbatim, and it does NOT default an empty account
key to anything. A chart-side default would boot fishhawkd into an account the
operator never chose and make the documented startup error unreachable.
`scripts/test-helm-render` case r8 renders a half-configured profile
(`granularity`/`autoJoinRole`/`displayName`/`provider` set, `accountKey` empty)
and asserts the four keys are emitted unchanged while the account key is neither
emitted nor defaulted.

`values-prod.yaml` carries the same block commented out as a worked example.
The chart's ConfigMap omits every empty key, so an unset profile renders no
`FISHHAWKD_SINGLE_TENANT_*` entry at all. Chart reference:
[deploy/helm/fishhawk/README.md](../../deploy/helm/fishhawk/README.md);
cluster walkthrough: [kubernetes.md](kubernetes.md).

Verify after the rollout: the startup log line
`single-tenant profile bootstrapped` names the resolved account id, key,
granularity, and auto-join role. After a first successful auto-join,
`fishhawkd member list` shows the new `origin=auto_join` row.

## How admission ends up scoped to the customer

1. The browser signs in through the deployment's OAuth app. A bound grant
   requires the current login and the same provider, canonical host (including
   an explicit port) and numeric user ID observed on that sign-in. A rename
   needs operator action. A revoked grant stays revoked even under matching
   auto-join policy. Occupied logins and reserved identities, including retired
   holders, block conflicting admission in that workspace.
2. An eligible active invitation admits without a live organization or group
   list. This covers contractors and other people outside those groups.
3. Otherwise the gate checks the exact personal login, then combines it with
   eligible live organization or group memberships and EMU short codes. Keys
   only match their own granularity. Enterprise auto-join requires an EMU
   login with the matching short code. Use `organization` for a GitHub org.
4. Auto-join requires an enabled policy and rechecks membership on later
   sign-ins. Losing membership prevents automatic admission and leaves the
   grant on file. Sign-in never repairs, enrolls or renews an existing row.

**When a binding is possible.** A new supported automatic grant uses the
direct OAuth exchange and profile observation. For a list-derived grant the
list must also come directly from the paired authority. The public GitHub
API maps to `github.com`. Enterprise auto-join always stays unbound, even
when proof is possible. Enterprise invitations follow ordinary invitation rules.

**Unsupported authority.** A complete configuration that can never supply
proof, such as a self-managed forge without HTTPS or OAuth issuer and profile
endpoints on different hosts, still supports ordinary invitations
(`--unbound`) and auto-join. Both stay unbound. This also applies to a
coherent GitHub data-residency issuer and API pair. An unreadable or
incomplete configuration is refused for creating grants.

Public GitHub uses `https://github.com` for OAuth and `https://api.github.com`
for the profile and organization list. A misplaced public endpoint disables
new auto-join. Startup and the member command name the setting to correct.
An invalid list URL or a list origin different from the profile origin also
blocks new personal grants. Existing holders can still sign in with valid
profile evidence. Existing unbound grants still follow their admission rules.

**Uncertain sign-in.** A redirect during an individual exchange or profile
read supplies no proof. It creates or renews nothing. An otherwise eligible
existing unbound invitation or automatic grant can still admit without an
upgrade. A redirected list cannot support a new list-derived grant.
Unbound grants are ineligible for ratification and **a recycled login can
transfer access**, including admin. Restrict auto-join if that risk is
unacceptable. Browser admission and repository permissions do not establish
approval eligibility or change manual ratification or the human gate.

## Personal-namespace install

A self-host whose owner has **no** enterprise, organization, or group to
auto-join through — a single-developer or personal-account deployment — sets the
`user` granularity instead (E44.35 / #2925):

```sh
helm upgrade --install fishhawk deploy/helm/fishhawk \
  -f deploy/helm/fishhawk/values-single-tenant.yaml \
  --set ingress.host=fishhawk.example \
  --set singleTenant.granularity=user \
  --set singleTenant.accountKey=octocat   # your forge login, EXACT case
```

The `user` tier's membership predicate is `authenticated login == account_key`.
It needs no live organization or group list. An otherwise eligible owner
can still sign in when that list is unavailable or empty.

Two consequences to plan for:

- **The account key must match the login EXACTLY, including case.** The
  comparison is byte-exact with no normalization. GitHub returns the canonically
  cased login from its profile API, so set `singleTenant.accountKey` to that
  exact string. A casing mismatch denies the owner on the very first sign-in of
  a fresh install — check it first by comparing the `configured_account_key` and
  `login` fields the denial log now prints side by side (see [If sign-in shows
  "Access denied"](#if-sign-in-shows-access-denied)). Set the profile from the
  `FISHHAWKD_SINGLE_TENANT_*` variables in [`.env.example`](../../.env.example).
- A healthy list can also admit the owner to other eligible workspaces.
  The browser selects the first admitting account in UUID order.

## Bootstrapping without the auto-join profile

Use the database operator's CLI for a first user or an outside collaborator.
Set `FISHHAWKD_DATABASE_URL` and mirror the effective `serve` endpoints as
[described above](#ghes--emu-endpoints), including any command-line overrides.
The offline command uses those GitHub API, upload and four OAuth variables or
`FISHHAWKD_GITLAB_BASE_URL`. It cannot discover the running server's flags,
fetch credentials or ask the forge who owns a login.

Independently confirm the exact login, canonical host and positive decimal
numeric ID with a trusted forge administrator and the intended person.
A lookup of today's login alone cannot establish continuity. Use the login
as `--member-ref` and the host without scheme or path as `--forge-host`,
including any explicit port. Substitute verified values throughout. This
example assumes public GitHub and a new account. Skip creation for an
existing workspace.

```sh
fishhawkd account create --db "$FISHHAWKD_DATABASE_URL" \
  --provider github --account-key acme-corp
fishhawkd member invite --db "$FISHHAWKD_DATABASE_URL" \
  --provider github --account-key acme-corp --member-ref outside-collaborator \
  --role member --forge-host github.com --forge-user-id 42
fishhawkd member list --db "$FISHHAWKD_DATABASE_URL"
```

**For the first user of a new server, use `--role admin`.** Only an admin can
[create credentials](#who-can-create-credentials). Confirm the role you chose, for
example `role=member origin=invited status=active forge_host=github.com forge_user_id=42`
before sign-in. A missing account requires `account create`. Only on a
recognized unsupported authority replace both proof flags with `--unbound`.
Review the transfer risk before doing so.

## Managing workspace grants

Use `fishhawkd member bind --help` for shared syntax. All examples below
use `FISHHAWKD_DATABASE_URL`. Run `member list` before **each** operation and
again afterwards. Copy `id` and `revision` from the same current row into
`GRANT_ID` and `REVISION`. Check the provider, account key, login, role,
origin, status and binding. Stop on conflicting or uncertain identity.
A stale selection fails. Refresh the roster and review it again. See the
[command contract](../../backend/cmd/fishhawkd/README.md) for exit codes.
Member commands write no audit entry yet (#6724).

```sh
fishhawkd member list --provider github --account-key acme-corp
fishhawkd member list --provider github --account-key acme-corp --member-ref alice \
  --grant-id "$GRANT_ID" --revision "$REVISION"
```

An unfiltered list includes all workspaces. Either filter works alone.
Exact lookup requires all five flags. A revoked row still occupies its
login. A retired row shows `retired_member_ref` as history and retains the
old identity reservation. Use the current row for changes.

Choose **one** operation below. Each example assumes a separate reviewed
selection and independently verified proof. Sign in again after enrollment,
rename, renewal or a role change to use the updated grant.

- **Enroll** an unbound grant of either origin on a supported authority.
  Preserve its UUID, role, origin and revocation. Enterprise automatic
  grants cannot be bound, including during removal.

  ```sh
  fishhawkd member bind --provider github --account-key acme-corp --member-ref alice \
    --grant-id "$GRANT_ID" --revision "$REVISION" --forge-host github.com --forge-user-id 42
  ```

- **Rename** a bound holder to a free login on the same host and ID. Verify
  the new login. A rename preserves the grant and any revocation.

  ```sh
  fishhawkd member bind --provider github --account-key acme-corp --member-ref alice \
    --grant-id "$GRANT_ID" --revision "$REVISION" --new-member-ref alice-new \
    --forge-host github.com --forge-user-id 42
  ```

- **Renew** a revoked current grant for the same verified holder. This is
  the only way to reactivate it. A supported unbound row requires proof too.
  For an unbound row on an unsupported authority or enterprise auto-join,
  use `--renew --unbound` without proof. Automatic policy still applies.

  ```sh
  fishhawkd member bind --provider github --account-key acme-corp --member-ref alice \
    --grant-id "$GRANT_ID" --revision "$REVISION" --renew \
    --forge-host github.com --forge-user-id 42
  ```

- **Re-invite** an active holder to set `--role member` or `--role admin`.
  Specify the role for an existing admin. Otherwise it defaults to `member`.
  This converts an automatic grant into an invitation that skips membership
  listing. The binding stays the same except for enterprise auto-join on a
  supported authority. There, proof binds the invitation and ends conflicting
  sessions. A demotion applies immediately to open sessions.
  Without UUID and revision, invite only creates a new row.

  ```sh
  fishhawkd member invite --provider github --account-key acme-corp --member-ref alice \
    --grant-id "$GRANT_ID" --revision "$REVISION" --role member \
    --forge-host github.com --forge-user-id 42
  ```

### After changing the forge host or port

Mirror the new web OAuth settings in the CLI environment. Independently
verify the login, new host (including port) and numeric ID. For example,
to move an admin to `forge.example:8443`, run these commands one at a time.
**After each list, refresh `GRANT_ID` and `REVISION` from the current row**
before running the next command. Skip the final invitation for a member.

```sh
fishhawkd member list --provider github --account-key acme-corp
fishhawkd member revoke --provider github --account-key acme-corp --member-ref alice \
  --grant-id "$GRANT_ID" --revision "$REVISION"
fishhawkd member list --provider github --account-key acme-corp
fishhawkd member bind --provider github --account-key acme-corp --member-ref alice \
  --grant-id "$GRANT_ID" --revision "$REVISION" --replace \
  --forge-host forge.example:8443 --forge-user-id 42
fishhawkd member list --provider github --account-key acme-corp
fishhawkd member invite --provider github --account-key acme-corp --member-ref alice \
  --grant-id "$GRANT_ID" --revision "$REVISION" --role admin \
  --forge-host forge.example:8443 --forge-user-id 42
fishhawkd member list --provider github --account-key acme-corp
```

Confirm the active role and have the holder sign in again. On an unsupported
authority, use `--replace --unbound` and substitute `--unbound` for both
proof flags on the invitation. An active unbound invitation admits the same
numeric ID despite a retired reservation at this login in this workspace.
Only a direct sign-in on an unsupported authority gets this exception.
It never authorizes auto-join or overrides a reservation at another login.

To move back, revoke the current grant (use `--acknowledge-login-only` if
unbound), then repeat `bind --replace` with verified proof matching the
retired host and ID at the same login in this workspace. Expect
`returned member` with the original UUID, a new revision and role `member`,
plus `removed the login-only entry` if the current grant was unbound.
Ended sessions stay ended, so repeat the admin invitation if appropriate
and sign in again.

## Who can create credentials

A token carries permissions of its own and stays valid until it is revoked or
expires. So only an admin creates one from the browser.

| Way | Needs |
|---|---|
| Create an API token in the browser session | the `admin` role in that workspace |
| Connect an MCP client in the browser | the `admin` role in that workspace |
| Attach a first-officer seat in the browser | to be the sitting captain, or the `admin` role if there is none |
| `fishhawk token login` | the minimum permission on the operator repository, and every entry you have on this server is an active `admin` entry |
| `fishhawkd token issue` on the server | database access |

- **Before upgrading to a version with these rules,** make sure that the
  workspace has an admin. Auto-join gives `member` by default. MCP clients that
  non-admins connected stop at their next refresh.
- **Before upgrading to schema 0146,** stop every instance of the older
  version. From 0146 on, a connection records the entry that approved it, and
  an older version doesn't compare that entry. After the upgrade, everyone
  connects their browser-connected MCP clients once more.
- **A new server without an admin.** On the host, follow
  [Bootstrapping without the auto-join profile](#bootstrapping-without-the-auto-join-profile)
  with `--role admin` instead of `--role member`, then sign in. `fishhawkd token issue` works without any entry.
- **After any change to an entry** (role, binding, renewal, revocation) that
  person signs in again and connects their browser-connected MCP clients
  again. Access tokens already issued end after 15 minutes by default.
- **Limit write access to the operator repository.** `fishhawk token login`
  checks workspace entries only for people who have one. Give the minimum
  permission only to people who may operate every workspace, or raise
  `FISHHAWKD_OPERATOR_MIN_PERMISSION` (default `write`) to `admin`.
- **If `fishhawk token login` is refused,** look at that person's entries with
  `fishhawkd member list`. Besides a revoked, retired or member entry, these
  cases refuse:
  - The entry isn't bound, and the same login has an older, retired entry that
    was. A login name can change hands, an account number can't. Bind the entry
    to the verified number.
  - An entry is bound to another forge host. Follow
    [After changing the forge host or port](#after-changing-the-forge-host-or-port).
    Numbers on two forges can coincide. If the entry belongs to somebody else,
    use `fishhawkd token issue`. That command can't create an `adr:ratify`
    credential. For one, the person first needs an active admin entry, bound on
    the current host, in the workspace with the old entry.
  - The login in an unbound entry is spelled differently from the one at the
    forge, for example in letter case. Bind the entry to the verified number
    and rename it with `--new-member-ref` to the exact login.
  - The forge doesn't confirm account numbers, and some entry for that provider
    is bound to one. Use `fishhawkd token issue` there.
- Changing a role doesn't revoke existing API tokens. See step 4 below.

## Removing access

**First remove the person's permission on the operator repository to prevent fresh login tokens.**
Review login reuse and identify all current and former subjects before acting.

1. **Revoke the workspace grant.** Use the stored binding even if forge
   configuration is unavailable. For an unbound grant, supply both verified
   proof flags to enroll and revoke together. If proof is unavailable, use
   `--acknowledge-login-only` instead, even with unusable configuration.
   Never combine acknowledgement and proof. Repeat against the current
   revoked selection to sweep again without changing the first revocation time.

   ```sh
   fishhawkd member revoke --provider github --account-key acme-corp --member-ref alice \
     --grant-id "$GRANT_ID" --revision "$REVISION"
   ```

2. **Replace a revoked bound grant.** For a login-only
   revocation independently verify and bind the old holder first, except
   when [returning to a proven retired grant](#after-changing-the-forge-host-or-port).
   If neither is possible, stop. Select the revoked bound row again. Verify the new
   holder on the configured host. Either the canonical host (including any
   explicit port) or the numeric ID must change. Only on an unsupported
   authority can you substitute `--replace --unbound` for replacement with
   proof. Replacement sweeps again, retains the old host and ID reservation
   and creates a new invited UUID with role `member` unless returning to
   a retired grant. Re-invite explicitly to promote it. If the replacement is unbound, sessions with a verified ID
   get only member access until you enroll the new holder and they sign in again.

   ```sh
   fishhawkd member bind --provider github --account-key acme-corp --member-ref alice \
     --grant-id "$GRANT_ID" --revision "$REVISION" --replace \
     --forge-host github.com --forge-user-id 43
   ```

3. **Check the workspace and committed `ended_sessions` count**, including
   zero. Enrollment ends sessions admitted through this grant with conflicting
   identities. Revoke and replacement end every session linked to this grant
   and matching unlinked sessions in this workspace in the same transaction.
   Other grants' sessions stay untouched. Login-only revocation cannot
   identify a renamed holder's unlinked sessions or reserve an unknown ID.
   A login-only revocation can't be matched to an account ID, so automatic
   joining may admit the person again. Also remove them from the forge
   organization or group, or turn off auto-join.
   A browser session that loses admin access can remain valid until expiry
   (24-hour idle and seven-day absolute limits). Requests made with that browser session have member-level access.

4. **Inventory and revoke API tokens separately.** Membership changes neither
   API tokens nor OAuth access tokens already issued. OAuth refresh stops. For all reviewed current and previous subjects check
   account-bound, accountless and separate dedicated tokens. A reused subject
   can include another person's credentials. Use a separate valid owner
   credential for each subject. Set `BASE` to the backend origin and
   `TOKEN_ID` to each reviewed ID. Expect HTTP 204 for DELETE.

   ```sh
   curl -fsS -H "Authorization: Bearer $OWNER_TOKEN" "$BASE/v0/tokens"
   curl -fsS -X DELETE -H "Authorization: Bearer $OWNER_TOKEN" "$BASE/v0/tokens/$TOKEN_ID"
   ```

   For each reviewed subject, run this read-only inventory with full
   visibility. Substitute the qualified subject for `github:alice`.
   Include every workspace and accountless tokens.

   ```sql
   BEGIN READ ONLY;
   SET LOCAL row_security = off;
   SELECT id, subject, account_id, auth_method, scopes, created_at, last_used_at
     FROM public.api_tokens
    WHERE subject = 'github:alice' AND revoked_at IS NULL
    ORDER BY created_at, id;
   COMMIT;
   ```

   If the owner is unavailable, the manual update requires a superuser
   or a role with BYPASSRLS and update permission. Run it once per reviewed
   API token ID and expect `UPDATE 1`. Investigate any other result.

   ```sql
   UPDATE api_tokens SET revoked_at = now() WHERE id = '<reviewed-id>' AND revoked_at IS NULL;
   ```

5. **Review OAuth grants separately.** Inventory `oauth_access_tokens` and
   `oauth_refresh_tokens` by qualified subject and client with authorized
   database access. Revocation is subject-wide across all clients and covers
   refresh and access tokens. Omit the client filter and substitute each
   reviewed qualified subject for `github:alice`. Set `FISHHAWKD_DATABASE_URL`
   to the same database you used for removal.

   ```sh
   fishhawkd oauth token revoke --subject 'github:alice'
   ```

   Re-inventory after outstanding exchanges and remove the cleanup credential last.

## Rolling out workspace grants

Ship one verified release. Review the operator's read-only
`fishhawkd token migrate --db "$FISHHAWKD_DATABASE_URL"` summary without
`--apply`. If `migrated` is nonzero, review the affected credentials and
agree on migration or reissue and timing before declaring readiness.
No bearer scopes change.

1. Rehearse on a disposable restore. Drain older sign-in and member writers,
   keep sign-in closed and take a fresh tested backup on the deployment.
   Apply `fishhawkd migrate up --db "$FISHHAWKD_DATABASE_URL"` once from the
   verified release. Deploy matching server and operator binaries together.
2. **Before reopening sign-in or changing grants**, run the following exact
   check with full visibility (superuser or BYPASSRLS) in
   `psql -X -v ON_ERROR_STOP=1 "$FISHHAWKD_DATABASE_URL"`. Require one clean
   journal row (`version=145`, `dirty=false`) and four zero counts. Stop
   on errors, unexpected data or a missing row. Old grants start active and
   unbound. Old sessions have no admission link, even with a forge observation.

   ```sql
   BEGIN READ ONLY;
   SET LOCAL row_security = off;
   SELECT version, dirty FROM public.schema_migrations;
   SELECT count(*) FILTER (WHERE forge_user_id IS NOT NULL) AS bindings,
          count(*) FILTER (WHERE revoked_at IS NOT NULL) AS revocations,
          count(*) FILTER (WHERE retired_member_ref IS NOT NULL) AS retirements,
          (SELECT count(*) FROM public.sessions
            WHERE admitted_grant_id IS NOT NULL) AS admission_links
     FROM public.account_members;
   COMMIT;
   ```

3. Inventory existing grants, independently verify each intended holder,
   [bind eligible grants](#managing-workspace-grants) and list again. Stop
   on uncertain enrollment. For grants that must remain unbound, review the
   risk of login reuse before continuing. Reopen sign-in with matching binaries only.
   **The first new sign-in stores a grant link, after which reversal is
   refused**, even for an unbound admission. Any binding, revocation or
   retirement also blocks reversal.
4. **Everyone must sign in again to use admin. Captains and admins must do
   so immediately after deployment.** A pre-deploy browser session remains
   valid until expiry or revocation. Requests made with that browser session have member-level access.
   Admin writes and the repository visibility bypass require a fresh session
   linked to the exact active admin grant. Without the bypass, repository
   filtering can hide runs, campaigns, audit, Captain and all-stop reads.
   Authority to release a stop is independent.
5. **Deployment is incomplete until at least one Captain or admin has signed
   in again and successfully read `GET /v0/all-stop?repo=owner/name`** with
   that browser session for the actual repository. Record the HTTP 200 and
   stop status without engaging or releasing a stop. Stop rollout on a failed
   read or failed admin access.

**Production recovery** follows [ADR-006](../adr/006-db-migration-tool.md).
Keep sign-in and old writers stopped. Fix forward with compatible writers or
restore the backup before reopening sign-in. Reconcile later revocations,
session endings and token removals before reopening. Never run a login-only
binary over protected data. Repeat the fresh sign-in and all-stop read after
recovery.

**Disposable copies only.** With 0145 at the tip, writers stopped, full
visibility and the clean check above, rehearse `fishhawkd migrate down` once.
Verify clean 0144, preserved grants, roles and observations, then reapply and
check 0145. Even expired, revoked or orphaned admission links block reversal.
On refusal or uncertain commit, stop, record the file and direction, inspect
the actual schema, evidence and dirty journal independently, and keep access
restricted. Never force the version, erase evidence or retry down.

## If sign-in shows "Access denied"

The membership gate refuses a sign-in on two named branches. Since E44.31 /
[#2467](https://github.com/kuhlman-labs/fishhawk/issues/2467) the deny redirect
carries a `reason` code and the landing page names which one fired, so you no
longer have to correlate against the log to learn WHY. The redirect carries
nothing else.

| `reason` | What happened | Remedy |
|---|---|---|
| `no_membership_resolver` | The login gate has no membership resolver wired at all — most often no database configured — so **every** sign-in is denied. A deployment-configuration fault, not a per-user one. | Configure `FISHHAWKD_DATABASE_URL`, then the single-tenant profile (`FISHHAWKD_SINGLE_TENANT_ACCOUNT_KEY`, above). |
| `no_admitting_account` | No eligible grant or automatic policy admits this sign-in. A revoked row, reserved ID, changed login or missing proof can block an otherwise matching policy. | Compare the denial log with the profile and have the database operator inspect [the roster](#managing-workspace-grants) and verify the holder before changing access. |

**Neither page names the login, in any topology.** In the split-origin layout
(the SPA served on its own origin — Vite dev, or a self-host that does not
proxy the SPA), and when fishhawkd serves the SPA itself (`--web-dir`), the deny redirect is relative and resolves against
**fishhawkd**, so fishhawkd's own `GET /access-denied` renders it. Behind a
same-origin reverse proxy that routes non-`/v0` paths to the SPA, the React
page renders instead. Both show the same branch-specific explanation, and
neither states who signed in: `/access-denied` is a separate, unauthenticated
request in both topologies, so a login on its URL is an unverifiable parameter
— claiming an identity from one would let a crafted URL show a misleading login
on your own denial page.

To learn WHO was denied, read the fishhawkd log: on the `no_admitting_account`
branch the callback logs `oauth sign-in denied: no admitting account` with the
authenticated `login` **and the configured single-tenant profile beside it** —
`configured_provider`, `configured_account_key`, and `configured_granularity`
(the RESOLVED values, so an unset granularity shows `enterprise`, the value
admission actually uses), or a single `single_tenant_profile=unconfigured`
marker when no profile is set (#2468). That one line makes both first-boot
foot-guns readable without correlating anything: compare `configured_account_key`
against `login` byte-for-byte to catch a **casing mismatch**, and check
`configured_granularity` to catch a personal-namespace install left on
`enterprise` (it should be `user` — see [Personal-namespace
install](#personal-namespace-install)). The profile fields come from the
`FISHHAWKD_SINGLE_TENANT_*` variables documented in
[`.env.example`](../../.env.example); the log is server-side only, so the
browser-facing denial page is unchanged and still names no login.

If the page shows the generic body instead of a branch, the deployment recorded
the reason but did not carry it — check the same log line.

## Runner gate isolation (ADR-063)

> **Runners must be on the backend's own machine.** The backend issues signing keys only to direct requests from its own machine, and the runner sends no OIDC token yet. A runner on another host, in CI or behind the ingress gets no key, with or without OIDC verification, and its stages stop at `issue_key`.
>
> **Block `POST /v0/runs/{run_id}/signing-key` at every proxy or port forward on the backend's machine.** One that adds no forwarding header makes a remote caller look local, whether it rewrites `Host` or passes the client's through.

The runner executes spec-supplied gate commands (the committed-tree verify gates, the `diff_coverage` measurement, the auto-format absorb) on its own host, and the checkout they run over is agent-authored. ADR-063 ([#2127](https://github.com/kuhlman-labs/fishhawk/issues/2127)) contains that execution; this section is the operator posture for a Mode 1 runner host. It states what to install, what never to do, and what each fallback leaves open. The contract lives in [`runner/internal/gateiso/README.md`](../../runner/internal/gateiso/README.md); the runner-side summary and cleanup commands in [`runner/README.md`](../../runner/README.md) § "Gate isolation".

### Runtime requirement

- The `container` path needs BOTH a SAFE local container runtime AND a gate image. Image sources: `FISHHAWK_GATE_IMAGE`, or a workflow-v2 `gate_container` in the spec (a registry `image`, or an in-repo `dockerfile` + `context` build).
- SAFE means: docker whose `DOCKER_HOST` (when set) AND active-context host are both local, dialable unix sockets; or rootless podman with its socket service running (`systemctl --user enable --now podman.socket`). Docker Desktop on macOS classifies SAFE. Every other runtime is UNSAFE with a named reason on the recorded selection: tcp/ssh/npipe endpoints, a podman machine, rootful podman, a missing socket.
- Without both, the runner does not fail: under `local` / `self-hosted` it takes the fallback at reduced isolation (table below), and the gate evidence names what the container path lacked (`container_unavailable`).

Owner: `runner/internal/gateiso/README.md` § "Safe-runtime detection over the EFFECTIVE endpoint".

### Safe launch: never the host Docker socket

- Never mount `/var/run/docker.sock` (or any path that reaches the daemon) into a runner container or a gate container to make the container path work. ADR-063's hard requirement: a gate container that can reach the host daemon is a container-escape path and is worse than the unisolated status quo.
- Docker-outside-of-docker, a runner running inside a container against the host's daemon, classifies UNSAFE by design: the gate container would be a sibling on the host daemon, not isolated from it. So do tcp, ssh and npipe endpoints. A runner that is itself inside a container is classified UNSAFE whatever runtime it reaches, and takes the fallback: run the runner on the host to get the container path.
- The mount guard is the backstop, not the plan. It refuses any bind-mount source that resolves under `/run` or `/var/run`, is a unix socket, contains the detected daemon socket, or has a socket within eight directory levels. The gate then does not run: it is category C, never handed to the fix agent. The depth bound is a stated, test-pinned limit.

Owner: `runner/internal/gateiso/README.md` § "The container path" (the resolved-path socket-mount guard).

### What each path closes

| Path | Hosts | `.git` metadata | Egress | Host filesystem read |
|---|---|---|---|---|
| `container` | any host with a SAFE runtime and an image: Linux docker or rootless podman, macOS Docker Desktop | closed: independent clone mounted at `/work`, primary `.git` unreachable | closed: `--network=none` | closed: only the checkout, caches, a read-only `/etc/passwd` and (with a service) a read-only socket volume are mounted |
| `clone-sandbox` | Linux only, when the `unshare -rn` probe passes | closed: independent clone | closed at the IP layer only: network namespace (it hides host loopback too), but unix sockets in the filesystem the runner's user can read, the runtime's daemon socket included, stay reachable | OPEN: the gate reads whatever the runner's OS user reads |
| `clone` | every host; the only host path on macOS | closed: independent clone | OPEN: full host network | OPEN: same OS user as the runner |
| `refused` | any | the gate never runs: category C, not a fallback run, not the fix agent | | |

- `.git` metadata is closed on every path that executes: the gate's checkout is an independent `--no-hardlinks` clone with `remote.origin.url` unset, never a linked worktree of the primary.
- **macOS egress gap.** macOS has no unprivileged no-network sandbox, so `clone-sandbox` is unavailable there and `auto` without an image selects `clone`: full host network and host-filesystem read. Network isolation on macOS comes from the container path (Docker Desktop plus an image) or not at all.
- The coverage gates' waived residuals (profile forgery, same-user snapshot tamper) close once the gate command can no longer reach those paths (ADR-063 § Consequences). Only `container` withholds the host paths.
- The selection is visible: the first gate exec logs `gate_isolation_selected`, and the gate evidence carries `gate_isolation` with the precise `path` and its class (`container` | `fallback` | `refused`). An isolated run and a fallback run are distinguishable after the fact.

Owner: `runner/internal/gateiso/README.md` § "Selection (`select.go`)", § "The throwaway clone (`clone.go`)", § "The Linux no-network sandbox (`sandbox.go`)", § "Evidence (#2135)".

### The profile is declared, not detected

- Set `FISHHAWK_DEPLOYMENT_PROFILE=self-hosted` in the environment of every `fishhawk-runner` (`local` | `self-hosted` | `hosted`). Unset means `local` (`ParseProfile`); an unknown value is a startup config error.
- `self-hosted` behaves exactly like `local`: the image policy treats them identically and only `hosted` forbids the fallback paths. Setting it changes no behaviour; it records which posture the deployment claims on the selection and the gate evidence.
- `FISHHAWKD_SINGLE_TENANT_*` does NOT set it. Those are `fishhawkd` flags; the runner is a separate process that reads its own environment.

Owner: `runner/internal/gateiso/README.md` § "Environment variables (read by the runner at startup)".

### Hosted refuses, never falls back

Under profile `hosted` every non-container path is refused, so a runner without a safe runtime and an image cannot serve a hosted cell at all. A Mode 1 deployment does not run `hosted`; the policy and what it enforces are in [hosted-regional.md](hosted-regional.md#runner-gate-isolation-under-hosted).

### Per-project gate image (#2136)

- A workflow-v2 `gate_container` (`{image}` or `{dockerfile, context}`, workflow level with a per-stage override) names the image every gate kind runs in. Precedence: stage > workflow > `FISHHAWK_GATE_IMAGE` > the fallback. Spec: [`docs/spec/workflow-v2.md`](../spec/workflow-v2.md) § "Gate container".
- Declared images are pulled by the runner under the docker config it pins (credential-free by default; `FISHHAWK_GATE_DOCKER_CONFIG` for a private image, see "Docker Desktop: a locked screen and the credential helper" below; Fishhawk passes no credential and the spec cannot carry one) and run by `name@<registry digest>`. Under `self-hosted` a tag-only reference is allowed with a recorded warning and re-pulled on every gate; pin `name@sha256:<digest>`.
- A declared image the selected path cannot honour runs the host fallback under `self-hosted` (log `gate_container_unhonored`, evidence `declared_unhonored`). `hosted` refuses.
- Builds are allowed by default under `self-hosted`: the context is the COMMITTED tree at the gate's head SHA, behind a deny-by-default static Dockerfile guard, built with `--network=none`. `FISHHAWK_GATE_BUILD=deny` turns them off. Build tags accumulate under label `fishhawk.gate-build=1`; pruning is documented, not automated.
- **Limit: build bases are pulled with whatever credentials the pinned docker config holds.** Without `FISHHAWK_GATE_IMAGE_ALLOWLIST`, a declared build's `FROM`, `COPY --from=` and `RUN --mount from=` references are unconstrained and the daemon pulls them through the runtime CLI's bound environment. The agent-writable Dockerfile gains a daemon-mediated egress channel to any registry host under every posture (an anonymous pull still reaches the registry), and, under `FISHHAWK_GATE_DOCKER_CONFIG` only, read access to any private image that config holds credentials for. Since #4046 the default config carries no credential, so the host's interactive `docker login` store no longer grants that read access. Set `FISHHAWK_GATE_IMAGE_ALLOWLIST` or `FISHHAWK_GATE_BUILD=deny` on any host, and always alongside a `FISHHAWK_GATE_DOCKER_CONFIG` that holds registry credentials.
- **Limit: `RUN --mount=type=cache` persists on the daemon** across builds and projects under `self-hosted`, so one build can read a cache another wrote. Accepted for a single-tenant host.
- **Limit: guard residual [#4034](https://github.com/kuhlman-labs/fishhawk/issues/4034), open.** The guard classes any digits-only `COPY --from=` value as a stage index, but BuildKit treats a value too long for `strconv.Atoi` (20 digits, operator-verified on the issue) as an image, so it escapes the allowlist. Exploitation needs a single-component image under `docker.io/library` plus podman short-name search registries or a registry mirror.
- Other stated residuals (RUN steps as root in the build sandbox, `ONBUILD` triggers invisible to the scan, the scan being best-effort): ADR-063's #2136 addendum.

Owner: `runner/internal/gateiso/README.md` § "Declared gate image (`gate_container`, …)"; `deploy/gate-image/README.md` for this repository's own image.

### Daemon-dependent gates (#2137)

- The `--network=none` gate container has no daemon, no daemon socket and no network, so a gate that needs Docker (testcontainers) cannot run in it.
- `FISHHAWK_GATE_SERVICES=postgres` is the only provisioned daemon: the runner starts one network-less Postgres per container exec and shares only its unix socket, read-only, into the gate as `FISHHAWK_TEST_PG_URL`. Container path only; elsewhere the runner logs `gate_services_ignored`. An unknown member is a startup config error.
- Pin `FISHHAWK_GATE_POSTGRES_IMAGE` by digest (default `postgres:16.16-alpine`); it runs beside every container gate.
- Any other daemon dependency is unsupported on the container path. A repository whose gates need Postgres must not get a gate image without `FISHHAWK_GATE_SERVICES=postgres`: the pgtest-backed suite then fails closed with no database.
- On `clone`, the host's daemon is reachable as before. On `clone-sandbox` only its loopback TCP is hidden (the network namespace hides host loopback); a pathname unix socket such as `docker.sock` or a rootless `podman.socket` is a filesystem object, and the sandbox adds no mount namespace (`sandbox.go` wraps `unshare -rn` only), so a socket the runner's user can read stays reachable and a gate command could use it to start a networked container. Egress there is closed at the IP layer only; where that matters, use the container path.
- **Residual: RAM-backed PGDATA.** The service's data directory is a `tmpfs` with no size option. By default the service has no memory limit, so the databases a gate creates live in host memory, and a large or hostile suite can pressure the runner host's memory (host availability only; the service has no egress). With `FISHHAWK_GATE_MEMORY` set (below) the tmpfs is charged to the service's own `--memory` bound instead. A service OOM kill the runtime attests is no verdict (category C, below). A tmpfs `ENOSPC` that kills nothing, or a service child OOM the runtime does not report, surfaces as failing tests. Neither is a provisioning failure.
- **Residual: crash-orphaned services.** A runner killed with SIGKILL mid-exec runs no teardown. The service container and volume stay behind, both labelled `org.fishhawk.gate-service`; the label-filtered cleanup is in `runner/README.md`.

Owner: `runner/internal/gateiso/README.md` § "Gate services (`service.go`, `passwd.go`; ADR-063 #2137 addendum, …)".

### Gate container bounds (#5663)

- **What.** `FISHHAWK_GATE_MEMORY` (e.g. `6g`: a whole number with an optional `b`/`k`/`m`/`g` suffix, at least `6m`) and `FISHHAWK_GATE_CPUS` (e.g. `4` or `1.5`: at least `0.01`, at most two decimals, at most the runner host's CPU count) bound the container path. Both are optional. Unset or empty, every argv and the container env are unchanged. A bad value fails startup with `runner_failed reason=config` naming the variable. Off the container path the runner logs `gate_bounds_ignored` once and runs unbounded.
- **Per container.** The bound is passed as `--memory` / `--cpus` to EACH gate container (its work-tree preflight included) and EACH Postgres gate service, independently, so one exec's worst case is the sum of the two. The cgroup flags are the control. A CPU bound also sets the gate's `GOMAXPROCS` to ceil(C) and `FISHHAWK_TEST_P` (`go test -p`) to min(4, max(1, floor(C/2))). These are defaults code inside the gate can override, not enforcement, and they never raise a lower value the gate already carries.
- **Doctor estimate.** In operator stdio with a non-run-bound credential and `read:audit`, `fishhawk_doctor` reports `host_capacity.gate_container_bound`. With a server verify limit of 1 and an implement ceiling of 2, 12 GiB and 8 CPUs divide across three slots. Rounding down gives `--memory 4294967296` and `--cpus 2.66` per container. These correspond to `FISHHAWK_GATE_MEMORY` and `FISHHAWK_GATE_CPUS` set where the runner runs. The estimate changes nothing and reserves no headroom. Each Postgres gate service adds another full independent bound. The probe tries Docker then Podman using this MCP process's configured context, possibly remote. Runner safety checks may select a different runtime or no container path. Missing server evidence, no host ceiling, an unreadable allotment or a share below either minimum leaves the suggestion unavailable.
- **Sizing.** The 2026-10-08 canary's container verify peaked at about 4.2 GiB and about 12 cores at `-p 4`: about 1 GiB and 3 cores per concurrent test binary. That is the default sequential loop. With the module lanes on (the operator's `FISHHAWK_TEST_OVERLAP=1` opt-in, below) `scripts/test` runs backend at `-p FISHHAWK_TEST_P` beside one `-p 1` lane of the other modules, so the peak is TEST_P + 1 binaries. The first overlapped gate on the development host measured a whole-container `cgroup-memory-peak` of about 10.3 GiB (10788512 KiB) at TEST_P + 1, page cache possibly included: about double the per-binary estimate, so size an opted-in gate's `FISHHAWK_GATE_MEMORY` to that measurement. At `FISHHAWK_GATE_CPUS` 4 or 5 (TEST_P 2) the extra binary is +50% over the per-binary CPU sizing, at 6 or 7 +33%, at 8 or more +25%: expect CFS throttling and possible timing flakes. The gate prints `scripts/test: cgroup-memory-peak <KiB>` (the whole gate container's peak) so you can measure it. The same `FISHHAWK_GATE_MEMORY` bounds the Postgres service and its RAM-backed PGDATA `tmpfs`, so it must also hold every database the suite creates. A service OOM kill the runtime attests is no verdict (below). One it does not report surfaces as failing tests. Neither is a provisioning failure.
- **Deadline risk (unmeasured).** A CPU bound slows the gate. `scripts/test` gives each test binary a 20m `-timeout` (the gate always uses that default), and the implement stage's `verify.timeout` is 55m. The slowdown has not been measured: time one bounded full verify before relying on a bound. Low CPU values may push the runner package past 20m.
- **OOM kill: only a runtime-attested one is no verdict (ADR-102 A2, #5807).** With `FISHHAWK_GATE_MEMORY` set, each gate container is kept after it exits (no `--rm`, labelled `org.fishhawk.gate-container=1`) and the runner removes it itself. Before removal, a launched, non-timed-out, non-zero exit is checked against the runtime's own `State.OOMKilled` for the gate container and its Postgres service. A `true` makes the gate no verdict: category C (`not_executed` / `verify_gate_oom_killed` on the merge-candidate pass), never the fix agent, with a reason naming `FISHHAWK_GATE_MEMORY=<value>`. To recover, raise or unset `FISHHAWK_GATE_MEMORY` and retry the stage in place. Everything else is classified as before and reaches the fix agent as a red tree: no attestation, a `false`, failed or unparsable read, exit 137 or `signal: killed` text alone, or a runtime that does not report a child or service OOM. Exit 0 is never checked. An unbounded runner keeps `--rm` and makes no extra runtime call. `--memory-swap` is unset, so a host with swap lets a container swap up to its `--memory`.
- **Residual: a leaked gate container.** A runner killed between the gate's exit and its removal leaves one stopped container labelled `org.fishhawk.gate-container=1` (bounded runners only). While no runner is mid-exec, remove EXITED ones only: `docker ps -aq --filter label=org.fishhawk.gate-container=1 --filter status=exited | while read -r id; do docker rm "$id"; done`. Plain `docker rm` (no `-f`) refuses a running container. Podman takes the same flags.
- **Residual: Docker Desktop's VM CPUs.** The startup check compares against the runner host's CPUs, NOT the container VM's. A `FISHHAWK_GATE_CPUS` above the VM's CPUs is refused by the runtime at `run`: the committed-tree verify then fails at its work-tree preflight (`gateUnavailable`, category C), an exec with a gate service fails provisioning the service (also category C), and only an unmarked exec with no gate service sees the runtime's exit-125 output as its result. Keep the value at or below the VM's CPUs.
- **Residual: unbounded helpers.** The passwd read, the cache-volume helpers, the service `exec`s and an in-repo `gate_container` image BUILD (its `RUN` steps) are not bounded by these flags.
- **`FISHHAWK_TEST_OVERLAP` (#5819).** `0` or `1`; unset or empty means `0`. Verify gates run the sequential loop by default: the runner pins `0`, every go.work module one after another. `1` is the operator's opt-in to the module lanes above: set `FISHHAWK_TEST_OVERLAP=1` in `.env` and reload the stack. Standalone `scripts/test` (a direct developer run, no runner pin) overlaps by default. The default is an operator decision: the first overlapped gate hit a wall-clock flake and measured the 10.3 GiB peak above, so every gate on a host turning overlapped at once needs a watched burn-in first. The runner validates the value at startup (any other value fails it with `runner_failed reason=config` naming the variable) and pins it into every gate on every path, not only the container path, so an ambient or caller-supplied value never decides it. The host dispatcher carries it from `.env`, so a change takes effect at the next stack reload. A gain needs `FISHHAWK_GATE_CPUS` of 4 or more on a bounded gate (below that the loop is sequential by design). In overlapped mode flake absorption is off for every module except backend: a failed narrow-lane module is attested `unclassified`. **Rollback:** remove the line or set `FISHHAWK_TEST_OVERLAP=0` in `.env` and reload the stack.

Owner: `runner/internal/gateiso/README.md` § "Resource bounds (#5663)"; the module lanes are in `scripts/README.md` § "Module lanes (#5819)".

### Cache volume (#3967)

- `FISHHAWK_GATE_CACHE=process` (default) | `off`. It acts only on the container path: `process` keeps `GOCACHE` and the golangci-lint cache in ONE named volume per runner process, so later gate execs of a stage start warm. `off` restores a cold per-exec cache. The module cache stays per-exec either way.
- **Poisoning boundary: one runner process serves one stage of one run.** A fresh runner is spawned per stage dispatch, so no gate reads a cache another run's gate wrote. Within one stage the execs share it: an intermediate fix iteration's test can plant a cached result that a later verify of the same stage reads.
- A failed cache step (volume create, prepare, write check) degrades that exec to the per-exec caches and logs `gate_cache_volume_unavailable`. It never refuses the gate and never changes a verdict.
- The volume is removed when the runner process exits. A SIGKILLed runner leaves it behind, labelled `org.fishhawk.gate-cache`; remove it by label with no runner live (command in `runner/README.md`).
- The container path itself stays opt-in: nothing here changes what a runner without an image does.

Owner: `runner/internal/gateiso/README.md` § "Persistent cache volume (`cachevolume.go`, …)".

### Docker Desktop: a locked screen and the credential helper

Cause and fix: E51.26 / [#4046](https://github.com/kuhlman-labs/fishhawk/issues/4046).

- **Cause.** Docker Desktop's default `~/.docker/config.json` carries `"credsStore": "desktop"`, and the docker CLI consults it for EVERY registry it talks to, an anonymous pull of a public image included. `docker-credential-desktop get` → `docker-credential-osxkeychain` blocks in `SecItemCopyMatching` for as long as the macOS SCREEN is LOCKED; it is not waiting on a prompt you could answer. Operator spike 2026-10-06 (unified log): the helper blocked minutes after the lock and answered in 0.1s after the unlock, and a `credsStore`-free pull succeeded while the screen was still locked. Symptom: a `docker pull` makes no progress and prints no error, with a `docker-credential-desktop get` child under the pulling `docker`.
- **The runner is credential-free by default.** Every runtime CLI call it makes after selection (pull, inspect, build, passwd read, cache volume steps, service lifecycle, gate run, kill, cleanup) runs with `DOCKER_CONFIG` pinned to a runner-owned temp dir holding only `{"auths":{"fishhawk.invalid":{}}}` plus your `cliPluginsExtraDirs` (so `docker buildx` still resolves). No `credsStore`, no `credHelpers`, and one credential-free placeholder auths entry: with an EMPTY auths map the docker CLI auto-detects the platform default helper (`docker-credential-osxkeychain` on macOS) when it is on `PATH` and consults it even for a public pull, so the placeholder is what keeps it out. No helper and no keychain is touched, so an unattended laptop with a locked screen still pulls public images. The dir is removed at runner exit. Your interactive config is never used for credentials; the runner reads it only for its `cliPluginsExtraDirs` key. The gate container never sees either config. Recorded as `credentials: anonymous` on `gate_isolation_configured`, `gate_isolation_selected` and the `gate_isolation` evidence.
- **Private images: `FISHHAWK_GATE_DOCKER_CONFIG=<dir>`.** An absolute path to a docker config dir you prepare for the runner, e.g. `credHelpers` scoped to one registry, or a token that needs no keychain. It is validated at startup (a defect is `runner_failed reason=config` naming the variable) and never removed. Recorded as `credentials: operator_config`. Before pulling, the runner probes each credential helper that config would invoke for an image the exec pulls (the gate image, the Postgres service image under `FISHHAWK_GATE_SERVICES=postgres`, and a declared build's bases before the build), with a 20s bound. A helper that does not answer fails the exec as category C with `container_credentials_blocked: credential helper docker-credential-<name> did not answer within <bound> for <server> (a locked keychain/screen, or a slow network-backed helper)`, instead of a silent 10-minute pull timeout. A probe cut short by the stage's own cancellation is reported as cancelled, not blocked. Do not point it at a config whose `credsStore` is `desktop` or `osxkeychain`: that reintroduces the lock dependency, now as a fast category-C failure.
- **A declared-image pull that fails under the default** appends the `FISHHAWK_GATE_DOCKER_CONFIG` remedy to its reason, since a private registry is a likely cause.
- **Residuals.** Runtime detection (`docker context show` / `inspect`, `docker version`) runs before selection with your inherited environment; it invokes no credential helper. On podman the pin is `REGISTRY_AUTH_FILE`, and podman can still call a helper configured in `registries.conf` `credential-helpers`, a system setting outside it; the default is credential-free for docker and only `REGISTRY_AUTH_FILE`-scoped for podman. A screen lock that begins mid-pull under an opt-in helper still hangs until the runner's per-step bound (`runner/README.md`).
- **Pulls outside the runner keep the hazard.** A hand-run pull and `scripts/test lint|verify --in-gate-image` run under YOUR docker config. The runner's docker-gated test fixtures do not: since #4337 they pull under a freshly minted credential-free config bound to the validated socket, with a deadline that kills the whole process group. For anonymous public pulls there, unlock the screen, or use a fresh credential-free config instead of copying your own:

  ```sh
  mkdir -p "$HOME/.docker-anon" && printf '{"auths":{"fishhawk.invalid":{}}}\n' > "$HOME/.docker-anon/config.json"
  export DOCKER_CONFIG="$HOME/.docker-anon"
  export DOCKER_HOST="unix://$HOME/.docker/run/docker.sock"
  ```

  Set `DOCKER_HOST` explicitly. A fresh config carries no `currentContext` or `contexts/`, so the CLI falls back to the `default` context, whose endpoint is `DOCKER_HOST` or else `/var/run/docker.sock`; pinning the socket keeps the effective endpoint from changing silently. Keep the one empty `fishhawk.invalid` auths entry: a bare `{"auths":{}}` lets the CLI auto-detect `docker-credential-osxkeychain` and call it for the public pull anyway (operator-reproduced 2026-10-07 on Docker 29.5.3: a logging fake osxkeychain on `PATH` was called under `{"auths":{}}` and not under the placeholder). A config without credentials cannot pull a private image.

Owner: `runner/internal/gateiso/README.md` § "Runtime CLI credentials"; `runner/README.md` § "Gate isolation" (Runtime CLI credentials); `deploy/gate-image/README.md` for the default gate image.

## Officer-of-the-watch all-stop expiry bound

`FISHHAWKD_WATCH_ALL_STOP_MAX_EXPIRY` (flag `--watch-all-stop-max-expiry`,
default `24h`) bounds how far ahead an officer-of-the-watch seat may set a
repository all stop's `expires_at` (ADR-151 D5). A watch engage beyond it is
refused `400 watch_all_stop_expiry_too_far`, never clamped; one without an
`expires_at` is refused `400 watch_all_stop_expiry_required`. Human stops are
not bounded by it. A non-positive or unparseable value refuses startup; an
empty value is treated as unset. An expired stop **still blocks admission**
until explicitly released. The watch can act only on its exact repository.
Status needs `read:runs`, engagement and release need `write:runs`.

### Roll out to every replica

1. Before the upgrade, the captain retires every seat with an `all_stop`
   grant using `POST /v0/watch-seats/retire`. Attach those seats again only
   after every replica is verified. During a mixed-version rollout the
   upgraded replicas accept the grant while old readers lack page-history
   protections.
2. Upgrade and verify **every API replica**. Check the
   expiry setting, startup warnings, page and run-notice workers and audit
   visibility on each. Never serve page history through an unprotected
   replica. Do not deploy individual slices.
3. The captain can now reattach the seats. Never widen an old token
   in place. A replacement generation cannot release its predecessor's
   stop. Arrange captain-tier human release for older stops.

At startup a nil `Config.CharterLeases` produces one warning. Watch release
proceeds **without a charter-lease check** until a reader is wired. Before
ADR-101 lease storage ships, retire incompatible replicas and require an
authoritative reader on all replicas, failing closed if absent. Activation
and reactivation must acquire `allstop.LockRecord` for the lease partition
before publication. On the exact repository an account stop checks its own
account and NULL. An untenanted stop checks every partition. A configured
reader checks only after both locks, using a fresh
statement with a complete READ COMMITTED view on the deciding transaction.
For `403 watch_all_stop_release_charter_lease` ask an authorized captain-tier
human. For `503 charter_lease_unverifiable` check lease status and the
transaction's isolation and visibility before retrying.

### Waits and lost answers

When required, take the captain store advisory transaction lock for the
account and repository first. Watch release skips it. Next take any watch
seat gate and row (shared and `FOR SHARE` to act, exclusive and `FOR UPDATE`
to retire), then the repository ordering key if needed, the exclusive
record key of the target partition and the global audit chain partition
lock. Hold through outer commit or rollback.

- Only watch release and future lease activation or reactivation take the
  ordering key for this exact repository. They take it shared for an
  account and exclusive for NULL. Human acts, watch engage and pages skip
  it. No tenanted act takes the NULL record key.
- Watch acts, page writes and future lease writers retry the record without
  queuing. A human can wait for the current holder and earlier human acts
  of the same partition. A waiting NULL human does not delay another
  account's watch release or retirement of that seat.

The **new 15 s limit** covers record-lock acquisition for both human and
watch acts, including both keys together. Prechecks, pool checkout, work
after acquisition and rollback are outside it. Human acts retain the
existing `503 repository_all_stop_unavailable`. If the wait for the lock
ends after 15 s, nothing was written and the act has to be repeated. For
every other human 503 the outcome is unconfirmed (#6631). The response
code alone cannot distinguish those cases.

A watch POST has **23 s** from handler entry through commit, including
prechecks and seat waits. Watch acts, pages and future lease writers hold
the record for at most **12 s**, including outer commit or rollback and
cleanup. The 15 s lock wait and 10 s audience scan end sooner if needed.
Earlier caller deadlines apply. Both savepoint rollbacks share at most
5 s beyond the act deadline within the hold. A refusal append gets 1 s.
After commit, queue resume and status read each get 1 s. A failed status
read returns 503. These budgets fit the tool HTTP client's 30 s timeout.
These are interim limits, with no guarantee on total response time.

A timeout during commit or a lost connection can hide a committed act.
Read `GET /v0/all-stop?repo=…` first, then decide whether to repeat. Retry
a failed status read. Look for the engager and reason or the still-engaged
`stop_id`. Engaging again is safe, but if the first act succeeded it adds a
second stop. Each needs its own release. Repeating a release for one
`stop_id` never releases another stop. The one-minute periodic pump resumes
merge-queue admission after a lost release answer if no other stop binds.
Verify the next admission. Re-dispatch slot waiters and `drive_run` manually.

### Check captain delivery

A watch engagement owes a captain escalation even with zero run recipients.
At expiry the stop must still be engaged for the first expiry claim. A release
before that claim cancels the expiry report only. Engagement and a committed
expiry claim remain owed after release, including failed sends and missing
outcomes. A late report describes history. Check current status before acting.
Account-bound callers and watch seats cannot read an untenanted escalation
via crew list, captain list without repository or sequence (#6635).

`sent` in `repository_all_stop_watch_page` means the crew escalation is
durable, even if projection failed. Push is separate. Join its returned
`crew_sequence` to `source_sequence` on `crew_escalation_page`. Inspect
`paged` (enqueued, receipt unconfirmed), `vacant`, `unavailable`,
`no_channel`, `claim_failed` and `queue_full`. Look for missing outcomes
in logs by source sequence. Follow each sink's `push_notification_sent`
claim and `push_notification_failed` evidence separately.

At boot and every 60 s the page sweep reads full history from zero in
batches of 500. All discovery reads share a 30 s limit. An incomplete
read or timeout ends the pass without sending and logs one WARN with
elapsed time and rows scanned. The next tick starts at zero. Check for a
missing page store, sequence reader or mailbox. Discovery is outside the
45 s execution budget. The third consecutive discovery taking at least
15 s produces one WARN for the streak with elapsed time and rows scanned.
Review replay cost then, when ticks slip or when memory or database pressure
impairs service. A high-water cursor alone would lose late commits.

### Recovery under each database role

With the usual unrestricted runtime role, verify discovery and delivery
across partitions, including NULL. Reconcile the full history below even
when the sweeps run. Under enforced RLS (`NOSUPERUSER NOBYPASSRLS`, H2
#6191), system reads fail closed. **No partition gets engagement or expiry
pages.** Tenanted run notices stay owed. Tenanted refusal auditing can
leave only logs. A NULL watch engage fails `503 watch_notice_audience_unverifiable`.
On the shipped single pool a NULL release fails earlier at admission with
`503 repository_all_stop_unavailable`. With a separate unrestricted
admission pool it reaches the audience refusal. `ReadVisible` starts with
an all-partition read, so an unavailable GET or empty feed proves nothing.

Before rollback, daily during recovery and at **each expiry**, have authorized
operators inspect `audit_entries` in read-only transactions with normal RLS.
Use `app.account_id` for each authorized account and a separate NULL pass
with the setting unset or empty. Explicitly filter `account_id` to that
account (even if policy permits NULL too) or `account_id IS NULL` on the
NULL pass. Arrange separate authorized access for missing partitions.
Do not widen privileges or make the server iterate accounts.

1. In sequence order read `run_id IS NULL` rows for
   `repository_all_stop_engaged`, `repository_all_stop_released` and
   `repository_all_stop_watch_page`. Match releases, including human ones,
   by account, exact repository and `stop_id`. Fold all page rows per
   engagement sequence and kind (`engage` or `expiry`). Record
   `all-stop:<engage sequence>:<kind>` and next deadline. Schedule future
   expiry only while engaged. Include overdue engaged stops and unsettled
   committed expiry claims.
2. For each watch act and `notice_runs` member, inspect the recipient's
   own run chain in sequence order. Fold its entire `watch_act_notice`
   history for the act sequence. Keep the key
   `watch_act_notice:<act sequence>:<recipient run UUID>`. A tenanted
   recipient of a NULL stop sees ID, expiry and guidance but cannot follow
   the reason reference. Preserve that boundary during manual delivery.
3. Treat `sent` as settled crew delivery and `message_invalid` refusal as
   an incident. Missing, parked, recoverable exhausted, failed and
   outcome-less attempts remain owed. Record due times and check again
   then. Backoff doubles from 30 s to 30 min, measured from the claim
   stamp. For missing outcomes wait for both backoff and the two-minute
   lease. Reconcile push separately as above.

### Roll back without exposing history

Return the three watch routes and `fishhawk_all_stop` to pending together
with their pins and tables. Keep workers until obligations settle if
possible. Preserve #6184, #6185, all history and the entire first commit
`fix(audit): protect watch all-stop page history`. Revert later changes in
reverse dependency order as needed. After a squash restore that policy
patch from the first SHA recorded in PR Notes, including the watch data
filter and the `GET /v0/audit` contract. Regenerate the site reference.
Before serving, verify the same page remains visible to an authorized
unpartitioned reader and hidden from anonymous, unscoped, run-bound and
watch callers. Verify own-account access and exclusion of peer and NULL
pages for tenants.

Keep ordered locks for lease writers and watch release while any writer
exists, the lease check for live watch release and ordinary acts and page
writes on their own partition. If workers must stop, manually page the
captain and notify run operators with the same keys and references. Track
acknowledgments and deadlines. Reconcile duplicates on roll-forward replay
without inventing outcomes. Never roll back data or release automatically.
Stops still bind. Keep nested repository support until cleared. A captain-tier
human can `POST /v0/all-stop/release` with the exact `repo` (including
`group/sub/project`), `stop_id` and `acknowledgment`. Check status and
the next admission.

## What stays untenanted

CLI / bearer-token runs are not bound to an account: the account-scoped authz
check allows an untenanted run (the #1830 NULL-allow window). Under Mode 1 that
is not a cross-tenant exposure — there is exactly one tenant, so there is no
other tenant's data to reach.

## Residency posture

One cell, one database, no directory plane. Residency is a property of where the
operator runs the deployment, so none of the regional handoff configuration
(`FISHHAWKD_HOME_REGION` / `FISHHAWKD_HANDOFF_SECRET`) applies — leave both
unset and the region-pin surface stays disabled, which a single-cell deployment
never reaches. Region-scoped inference is still available per-process if the
install wants an in-region model endpoint: set `FISHHAWKD_MODEL_BASE_URL` and
`FISHHAWKD_MODEL_API_KEY` **together** (see
[regional-cells.md](regional-cells.md#region-scoped-inference) for the
fail-closed rules, which are identical here).

Per-account audit chaining is on regardless of mode — see
[ARCHITECTURE.md](../ARCHITECTURE.md) §5.1.1.
