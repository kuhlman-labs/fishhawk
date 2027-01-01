# backend/internal/auth

Authentication helpers for fishhawkd: the GitHub and GitLab OAuth sign-in flows, the browser session model, the workspace-membership login gate, and the GitHub App manifest conversion flow.

## OAuth sign-in + sessions (E4.2 / ADR-005)

`postgresRepo.SignIn` upserts the `users` row and creates a `sessions` row
with the SHA-256 hash of an opaque session token. The plaintext goes into
the `fishhawk_session` cookie (HttpOnly, Secure, SameSite=Lax). Middleware
tries the cookie before bearer authentication. It resolves the session to
an `Identity` with `Subject="<provider>:<login>"`, `UserID`, `SessionID` and
`AccountID`. Both providers share `/v0/auth/me` and `/v0/auth/logout`.

`GitHubOAuth` serves `/v0/auth/github/login` and `/v0/auth/github/callback`.
Configure it with `--oauth-client-id`, `--oauth-client-secret` and
`--oauth-callback-url`. It requests `read:user user:email read:org` so
the membership gate can see private org memberships via `/user/orgs`.
See the membership section below for GitLab configuration and scopes.

### Sign-in evidence for Captain history (#6365)

The ADR-083 evidence amendment comes from [ratified ADR-170, pending
transcription](https://github.com/kuhlman-labs/fishhawk/issues/6354).
For both forges, `handleForgeCallback` pairs `ExchangeForSession` with
`FetchSessionProfile` on the same client. The callback uses the same token
for membership and the same profile for sign-in. No extra lookup occurs.
`WithOAuthTransport` lets tests supply a private transport for one client.
Production uses the default transport and exposes no configuration for this
option (`TestOAuthTransportProductionWiring`).

Only direct token and profile responses on matching configured HTTPS
authorities can supply evidence. The public GitHub user API maps
`api.github.com` to `github.com`. Explicit ports are significant. A redirect
on either leg, an uncertain origin or a standalone `FetchProfile` leaves
the observation empty. Only an otherwise eligible unbound grant can admit
an uncertain sign-in.

`SignIn` checks the observed provider, qualified login and positive numeric ID
against the explicit inputs before applying the legacy GitHub default.
Migration 0142 stores only `forge_subject`, canonical `forge_host` and
`forge_user_id` on that session, or three NULLs. These columns contain no
credentials, hashes or profile blob. `Session.VerifiedForgeUser` returns a
copy only while the linked user, provider, login and ID still match. A rename
can invalidate the observation. Current user data and a newer sign-in cannot
supply evidence to an older cookie. The observation grants no live authority.

Session lifetime is bounded by revocation, a 24-hour sliding expiry and a
seven-day absolute expiry. The profile read precedes session creation and
event emission follows authentication, so the observation can be slightly
older than seven days at emission. The workspace-grant migration records the admitting
grant separately. Follow the [deployment sequence](../../../docs/deploy/self-hosted.md#rolling-out-workspace-grants)
before reopening sign-in. The first new sign-in stores a link and blocks
reversal, even for an unbound grant.

### Endpoint binding — deployment default only (E44.16 / #2094)

Web OAuth uses the deployment's endpoints. No installation has been
selected when the client constructs `AuthorizeURL`, exchanges the code or
fetches the profile. Even the optional `ListUserOrgKeys` call discovers
memberships before workspace selection. An invitation can skip that call
entirely. The callback never requires installation registration or reads
`installations.oauth_base_url` to route these requests. See
`TestWebOAuthFlow_DeploymentDefaultHostOnly` for the GitHub flow.

## Workspace-membership login gate (E44.3 / #1827, ADR-057 Amendment A2)

After the paired OAuth profile read, `AdmissionResolver.ResolveAdmissions`
selects grants from `account_members`. `MembershipResolver.ResolveAccounts`
projects the same walk to sorted account UUIDs for compatibility. Those IDs
alone cannot authorize session issuance.

**Holder and reservation checks.** Before evaluating invitations, the
resolver reads the login slot and identity reservations in each workspace.
A bound row needs the exact current provider-qualified login and an
observation matching its canonical host (including port) and numeric ID.
Without verified proof a matching provider and ID can exclude a reserved
holder but cannot establish a match. An unresolved rename, a reused bound
login, a revocation or a retired identity blocks that workspace even
beside another invitation or a matching policy. Other workspaces remain
independent.

On a known unsupported authority, an active unbound invitation takes
precedence over retired reservations at that same login in that workspace.
`AdmissionConflicts` applies this exception at resolution and locked issuance.
It never permits an automatic grant, a different login or an uncertain
profile to bypass a reservation.

**Admission order.** The resolver returns all eligible active `invited`
grants first, without listing memberships. Otherwise it evaluates the exact
`user` pair before consulting the provider's `ForgeMembershipLister` and
combines personal matches with matches from a successful list.
An existing `auto_join` grant needs an enabled `auto_join_role` and its own
matching pair on every sign-in. A failed
predicate leaves the row intact. Sign-in never binds, moves, upgrades or
renews an existing grant. The callback chooses the first admitted account
in UUID order.

| Granularity | Provider | Source | Live forge call |
|---|---|---|---|
| `organization` | github | `GitHubOAuth.ListUserOrgKeys` — GET `/user/orgs` with the USER's OAuth token, never an App token | yes |
| `enterprise` | github, **EMU posture only** | the enterprise short code split off the EMU login itself (`emu.go`) | no enterprise API, requires a successful GitHub list |
| `group` | gitlab | `GitLabMembershipLister.ListUserOrgKeys` — GET `/api/v4/groups` with the USER's OAuth token, never `FISHHAWKD_GITLAB_TOKEN`; **paginated** to exhaustion (Link `rel="next"`, else a full page implies another) under a 50-page cap, each page body read under a 4 MiB byte cap | yes |
| `user` | any | the authenticated login itself — the single pair `{login, "user"}` (`selfPairs`, E44.35 / #2925). The personal-namespace tier: `account_key == authenticated login`, byte-exact | **no** |

**Policy keys.** `ListAutoJoinAccountsByKeys` pairs each key with its own
granularity by position. Membership in an organization named `acme` cannot
satisfy an enterprise policy for `acme`. GitHub enterprise matching derives
the short code from `<username>_<shortcode>` only under `IsEMUOAuthHost`
(data-resident `<slug>.ghe.com`). The full login remains the subject and
member reference. An underscore alone cannot establish EMU membership.

**First automatic grant.** For a free slot and an enabled matching policy,
`account.AutoJoinGrant` conditionally inserts an `auto_join` row with the
policy role. A concurrent winner must match the same automatic grant,
holder and policy. A known conflict excludes that workspace. A storage
error or unexplained miss fails resolution, even after a personal match.

- On a supported authority, bind to the paired profile observation. A new
  list-derived grant also needs a direct list from the paired authority,
  including every GitLab page. A redirected or mismatched list cannot
  establish a new binding or alter the session observation. A malformed
  or mismatched list endpoint blocks even personal grant creation. Public
  GitHub requires the OAuth host `github.com` and API host `api.github.com`.
  A misplaced public endpoint disables new grants and logs the setting name.
- A complete configuration incapable of proof (HTTP, split OAuth hosts or a
  coherent GitHub residency pair) supports unbound invitations and automatic
  grants. `ConfiguredGrantAuthority` shares the web defaults and endpoint
  checks with offline commands. Unreadable or incomplete configuration
  cannot authorize creation. Enterprise auto-join always stays unbound,
  even with proof. Check reservations on the observed host when available.
  A selected invitation with proof converts enterprise auto-join to an
  ordinary bound invitation.
- An uncertain exchange or profile read, including a successful redirect,
  creates or renews no grant. Existing unbound rows can still admit by
  current login and their ordinary predicate. A recycled login can inherit
  this access, including admin. Unbound grants cannot establish ratification
  eligibility. See [operator enrollment](../../../docs/deploy/self-hosted.md#managing-workspace-grants).

**Issuance.** `AdmissionRepository.ForAdmission` prepares a single-use
`AdmissionIssuer` with the resolver's private snapshot. `SignIn` checks the
profile, then locks the account followed by the selected grant in a tenant
transaction. It rechecks the login, binding, reservations, revision, role,
origin, active state and applicable policy before writing the user and
session. It sets `sessions.admitted_grant_id` exactly once on the new row and
reads back the link, owner, account, token hash match, observation and
issuance time. The stored `issued_at` must be at least the grant's
`updated_at`. Failure rolls back the issuance transaction. Only after
commit can the issuer return the plaintext and report `StoredAdmission`
(session, user, account and grant IDs).
Direct fixture calls without preparation store no link and report no receipt.

The cookie path carries `sessions.account_id` to `Identity.AccountID` and
`/v0/auth/me`. A NULL admission link, even with 0142 evidence, confers no
admin authority. A pre-deploy browser session remains valid until expiry or
revocation. Requests made with that browser session have member-level access. Sign in again for admin. See the
[server role checks](../server/docs/auth.md) and [grant lifecycle](../account/README.md).

Enrollment ends sessions linked to that grant in this workspace whose
recorded identity conflicts with the verified holder. Revocation and
replacement end all sessions linked to that grant plus matching unlinked
sessions. The grant change and session endings commit together. Other
grants' sessions remain untouched. The count covers browser sessions only.
Remove repository permission first and review API and OAuth tokens
separately as described in [removing access](../../../docs/deploy/self-hosted.md#removing-access).

**GitLab browser sign-in (#2109).** `GitLabOAuth` uses
`FISHHAWKD_GITLAB_BASE_URL` for `/oauth/authorize`, `/oauth/token` and
`/api/v4/user`. The `read_api` scope also covers `/api/v4/groups`, which
`read_user` cannot read. The callback passes `provider="gitlab"` through
resolution, issuance and mirror invalidation. The unique user key
`(provider, github_user_id)` keeps GitLab and GitHub IDs separate.

**SSO boundary.** GitHub Enterprise and GitLab handle SSO through their
OAuth flows. Fishhawk acting as a SAML service provider and SCIM
provisioning remain deferred to the v1 SSO/SAML roadmap.

**Admission outcomes**

| Mode | Behavior |
|---|---|
| `Config.AuthMembership == nil` | deny all sign-ins with 302 to the denial page carrying only `reason=no_membership_resolver`, no session issued |
| Eligible invitation | skip list dispatch entirely, even if the provider has no registered lister |
| No lister | only eligible invitations or personal accounts can admit |
| List error | retain an admitted personal account, otherwise return 502 `membership_resolution_failed` |
| No admitting account or selected grant changed or vanished before issuance | log the denial and redirect (302) to `Config.AuthAccessDeniedRedirect` (default `/access-denied`) with only `reason=no_admitting_account` and no session |
| Underscore-bearing login on github.com posture | no enterprise key derived at all → no enterprise admission (spoofing guard) |
| EMU posture, login with no underscore / empty half (`alice_`, `_acme`) | no enterprise key contributed; org auto-join unaffected |
| GitLab group response is non-200, undecodable, exceeds 50 pages or exceeds 4 MiB on a page | reject the whole list as a list error, never admit from a partial result |
| Grant lookup, policy read or automatic insert fails | 502 `membership_resolution_failed` even if another account qualified |
| Missing admission capability, invalid selection, failed preparation, other sign-in errors or rejected receipt | 500 `internal_error` before mirror purge or session and CSRF cookies. On receipt rejection, attempt to revoke the issued session and log cleanup failure. |
| Session with no resolvable account (deleted account → FK SET NULL, or a pre-gate session) | `/v0/auth/me` 403 `account_unresolved` |

**`/user/orgs` caveat.** Third-party application restrictions or the single
`per_page=100` page can omit a real membership. An operator can independently
verify the holder and invite them without relying on this list.

`serve.go` wires `NewMembershipResolver` to `NewAccountMembershipStore`,
`resolveMembershipListers` and `WithEMUOAuthHost`. The single-tenant profile
bootstraps an account with an automatic policy and uses the same checks.
See [server configuration](../../cmd/fishhawkd/README.md). The main cases
are `TestGrantAuthority`, `TestGrantAdmission`, `TestAdmittedSignIn` and
`TestAdmissionInterleaving`.

## GitHub App manifest flow (E4.7)

`github_manifest.go` implements `GitHubManifest.Convert(ctx, code)`, which POSTs to `https://api.github.com/app-manifests/{code}/conversions` and returns App ID + slug + OAuth client ID/secret + webhook secret + PEM.

Two handlers in `backend/internal/server/manifest.go`:

- `GET /v0/auth/github/manifest-flow-start` mints state, sets a short-lived `fishhawk_manifest_state` cookie (separate from the OAuth state cookie), and renders an auto-submitting form to GitHub's manifest endpoint.
- `GET /v0/auth/github/manifest-callback` validates state (single-use; cookie cleared on entry), exchanges the one-shot `code`, and renders an HTML success page with the secrets and a copy-paste `.env` block. `Cache-Control: no-store` keeps the page out of browser history.

Operator-facing flow in `docs/github-app/README.md`. The hosted-deploy "persist secrets to the configured backend" path is deferred.
