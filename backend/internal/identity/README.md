# backend/internal/identity

Forge-neutral identity: operator verification, repo permission tier, org/team membership (E39.1 / #1706).

## IdentityProvider interface and forge implementations

The `IdentityProvider` interface (`identity.go`) speaks provider-qualified subjects (`github:<login>`, `gitlab:<username>`) and a forge-neutral `Permission` vocabulary (`none`/`read`/`triage`/`write`/`maintain`/`admin`); NO `github.com/*` type crosses the boundary.

`GitHubIdentityProvider` (`github.go`) is a hand-rolled REST + OAuth-device-flow implementation (mirroring `githubclient`/`githuboidc`: net/http + encoding/json, test-overridable base URLs):

- `VerifyUser` drives the device flow to a subject.
- `VerifyAccessToken` re-verifies a CLI-obtained access token server-side to a subject (the "server-side re-verify" half of the CLI-driven device-flow login, E39.3 / #1708), after binding it to the deployment's own device OAuth client (#4627; see "Client binding").
- `PermissionLevel` maps GitHub's `role_name`.
- `ResolveMembership` resolves org (`GET /orgs/{org}/members/{login}`) or team (`.../teams/{team}/memberships/{login}`).
- `Permission.AtLeast` orders the tiers for "at least" gating.
- It owns rate-limit detection net-new (`rateLimitError` → `ErrRateLimited` on 403/429 + `X-RateLimit-Remaining: 0`/`Retry-After`) because `githubclient` does none.

`NoOpIdentityProvider` (`noop.go`) is the deny-by-default fallback: `VerifyUser`/`VerifyAccessToken` fail closed with `ErrNotConfigured`.

### Device identity for ADR credentials (#6355)

GitHub and GitLab implement the optional `DeviceIdentityProvider`. Ordinary device login uses `VerifyDeviceIdentity`, or `VerifyAccessToken` when that read cannot give a number, and `PermissionLevel`. GitHub needs only the login for ordinary verification. GitLab requires a nonblank username and a positive integer `id` from `/api/v4/user` for both `VerifyAccessToken` and `VerifyUser`. The dedicated, accountless `adr:ratify` credential requires two independent observations.

1. `VerifyDeviceIdentity` checks the issuing application [before resolving the owner](#client-binding-4627). It reads the login and positive signed 64-bit integer ID together using the submitted bearer.
2. `PermissionIdentity` looks up the subject in the configured operator repository. It returns the observed holder and permission tier together. Only permission and membership reads use the deployment repository credential.

| Provider | Authenticated owner | Independent permission holder and tier |
|---|---|---|
| GitHub | `GET /user` returns `login` and `id` | `GET /repos/{repo}/collaborators/{login}/permission` returns `user.login`, `user.id` and `role_name`. Keep the full Enterprise Managed User suffix. |
| GitLab | `GET /api/v4/user` returns `username` and `id` | The exact project member row supplies `username`, `id` and `access_level` in the bounded walk below. |

The caller checks the selected provider, compares both observations with `ForgeUser.Matches` and enforces the minimum tier. Matching requires a known provider, fully qualified subject with a nonblank login, canonical host including any explicit port, and positive numeric user ID. Every field must agree exactly. A recycled login can resolve to a different ID. A later authorization must compare a fresh forge observation with the active credential row. These reads make no approval decision and do not change `evaluateApprover`.

Both strict methods call `IdentityEndpoint` before sending credentials. They use its HTTPS root, retaining the deployment path prefix and explicit port, and record its lowercase authority. GitHub maps only the exact public API authority `api.github.com` to `github.com`, requires the effective OAuth authority to agree and refuses residency API hosts. GitHub follows no redirect on any strict read. GitLab uses one configured root and checks every redirect as described below. An unusable root yields an `*EndpointError` for `503 tokens_unconfigured`. The request host, redirect and login supply no authority. Each provider's `WithTransport` copies the provider and HTTP client, replacing only the transport.

A hidden repository (404) yields `ErrInvalidForgeUser` for strict permission reads. Ordinary reads return `PermissionNone` for 404 or a blank or missing GitHub `role_name`. A strict GitHub read accepts a blank role only with `permission: "none"`, returning `PermissionNone` with no holder. This cannot establish a binding. A missing or invalid ID cannot prove identity, even when the tier is high. Both permission paths distinguish `ErrRateLimited` first, then HTTP refusal (`*ForgeStatusError`), `ErrTransport`, `ErrCredentialAccessor` and `ErrInvalidPermissionResponse`. The mint can report a closed reason without logging raw forge causes, credentials or response bodies.

The closed errors also reach callers outside device login.

- **Quorum.** GitHub's no-access reply remains a denial. A GitLab null member page or an exact match with missing or null `access_level` now makes the permission or membership check unavailable. Approval submission returns `503 forge_unavailable` and quorum cannot count that evidence.
- **repoacl.** A forge error means unknown visibility. The mirror warns and hides the repository without caching a denial.
- **Forge approvals.** A membership error leaves the candidate undetermined. If the decision depends on that candidate, the caller can retry.

The shared GET helpers discard DNS, TLS, cancellation and installation-token acquisition errors. Permission errors also omit response bodies, decoder details and rate-limit hints. Callers retain the error class and, for HTTP refusals, the status.

`TestGitHubDeviceIdentity`, `TestGitLabDeviceIdentity`, `TestDeviceIdentityOrigins`, `TestGitLabDeviceIdentityOrigins` and each provider's permission failure tests exercise these contracts.

### Forge-neutral seam helpers (E66.4 / #2392)

- `ProviderGitHub` / `ProviderGitLab` — the provider names that qualify a subject. Callers use the constants rather than re-spelling the discriminator as a string literal.
- `ProviderOf(subject)` — the substring before the first `:` of a `<provider>:<login>` subject; `""` for an unqualified one. Total by contract (never errors, never panics): it sits on the authorization path, where a parse failure must degrade to "unknown provider" — which every caller treats as a deny — rather than to a 500.
- `IsConfigured(p)` — reports whether `p` can actually authenticate somebody. **False for a nil interface, a typed-nil concrete provider, and `*NoOpIdentityProvider`.** This is the single primitive the server's "which providers are configured" enumeration is built on, and it lives here so the server and the fishhawkd wiring consult ONE definition. It is a **deny-list of known-inert providers, not an allow-list of blessed ones**: an unrecognized implementation is reported configured, so a future real provider is never silently dropped from discovery.

**The NoOp is never a configured provider.** It satisfies `IdentityProvider` so an unconfigured backend has something inert to hold, but it authenticates nobody. Counting non-nil interface values would advertise it as a forge and hand a client a provider from which every `VerifyAccessToken` returns `ErrNotConfigured` — the "advertises a provider that cannot authenticate anyone" state binding constraint 8 forbids. Enumerate through `IsConfigured`.

### Approver allow-list matching: `CanonicalMember` / `SubjectListed` (#4116)

The approval gate and `fishhawkd approver-members` share one implementation of the workflow spec's `approvals.members` rule. Before submission, `checkApprovalPredicates` calls `evaluateApprover` with just the members leg on the principal. It handles the credential itself before any second call, which runs only the forge predicates on the submitter through `resolvePredicates`. At count time `filterListedSubjects` still calls `SubjectListed` directly. In the server package, `TestEvaluateApprover_GateParity` checks the evaluator against a hand-written call table. `TestApproverGateCharacterization` and `TestEvaluateApprover_Forwarding` pin the handler's choice of calls and the identity and targets sent to the provider. T7 (`TestSubmitApproval_Members_DelegatedAgentKindUsesCaptain`) distinguishes the principal from the presenting subject.

1. A member with a provider prefix (`ProviderOf(m) != ""`, e.g. `github:kuhlman-labs`) is used **verbatim**.
2. A plain member (`alice`) is qualified with the RUN's forge family: `CanonicalMember("alice", "github") == "github:alice"`.
3. The SUBJECT is **never** qualified and must already be FORGE-SHAPED (`github:` / `gitlab:`). A plain subject (`brett@local-mcp`, `operator-agent/...`, `anonymous`) and a non-forge-qualified one (the run-bound MCP subject `mcp:run:<uuid>`) match no member — even one spelled identically. This mirrors `gitLabLoginFromSubject`'s refusal of an unqualified bare login. Rule 3 is a **subject-shape** rule only: a static API token whose subject is spelled `github:<login>` passes it. Whether the presenting credential was forge-verified is the separate credential-kind leg below, enforced by the server caller (#4633).
4. Byte-exact comparison after 1/2: no case folding, no trimming — a casing mismatch refuses, never admits.

An empty list or empty subject returns `false`; "empty list = no restriction" is the CALLER's decision (it must not call `SubjectListed` then). Pinned by `TestSubjectListed` / `TestCanonicalMember`; the static-subject and `mcp:run:` rows are the counterfactual vehicle for rule 3 (qualifying the subject turns them true).

### Credential kinds: `ForgeVerifiedCredential` (#4633)

`credential.go` is the ONE forge-neutral vocabulary for how the credential that authenticated a request was minted, plus its allow-list. Kinds are derived ONCE, by `CredentialKind(sessionID, tokenID, oauthAudience, subject, authMethod)`, which takes the auth middleware's trusted markers as arguments (order: `session`; `oauth_as`, checked before `auth_method`; no token marker → `unknown`; `mcp_run`; then `AuthMethodCredentialKind`: `oauth` / `static` / empty → `unrecorded` / other → `unknown`). The server's approval gate (`approvalCredentialKind`, a thin adapter over `CredentialKind`, in `checkApprovalPredicates`) and `fishhawkd approver-members` (`AuthMethodCredentialKind` for a historical row's `auth_method`) both classify through it and consult `ForgeVerifiedCredential`, so the gate and the inventory cannot disagree. The rule's decision record is ADR-123 (#4750), RATIFIED 2026-10-27.

| Kind | Constant | Source | Forge-verified |
|---|---|---|---|
| `session` | `CredentialSession` | browser session; `auth.SignIn` is called only from the forge OAuth callback | yes |
| `oauth` | `CredentialDeviceFlow` | api token with `auth_method='oauth'` (`IssueOAuth` or `IssueRatificationOAuth`, device-flow mint only) | yes |
| `oauth_as` | `CredentialOAuthAS` | authorization-server `fho_` token; consent refuses without a forge session | yes |
| `static` | `CredentialStatic` | `fishhawkd token issue`, or a child token from `POST /v0/tokens` | no |
| `unrecorded` | `CredentialUnrecorded` | api token with an empty `auth_method` | no |
| `mcp_run` | `CredentialMCPRun` | run-bound MCP token (`mcp:run:<uuid>`) | no |
| `unknown` | `CredentialUnknown` | any other `auth_method`, or an identity with no credential marker | no |

It is an ALLOW-LIST: the default branch refuses, so the empty string, an unrecognised value and a differently-cased spelling (`OAUTH`) are all refused. `ForgeVerifiedKinds` lists the three admitted kinds in stable order for refusal details. Pinned by `TestForgeVerifiedCredential`; its false rows are the counterfactual vehicle for the default deny (a default `true` flips them).

## GitLab implementation (`gitlab.go`, E66.4 / #2392)

`GitLabIdentityProvider` is the co-equal sibling of the GitHub one against a configurable GitLab base URL (SaaS or self-managed). Unlike GitHub, the OAuth endpoints and the REST API hang off the SAME host, so the provider carries one `baseURL` rather than an api/oauth pair. Constructed with `NewGitLabIdentityProvider(baseURL, deviceClientID, token)`; an empty base URL falls back to `DefaultGitLabBaseURL`. Ordinary reads trim whitespace and trailing slashes. Strict reads validate the original root before trimming so repeated slashes cannot disappear. Concurrent use is safe — the struct holds only immutable config, and the production `token` accessor is a closure over an immutable captured string (no round-trip, no lock), deliberately unlike GitHub's `operatorRepoToken`.

No functional-option variadic is offered: in-package tests construct the struct directly (as `github_test.go`'s `newTestProvider` does), so an exported `Option` type with no implementations would be dead routing.

| Method | Endpoint | Notes |
|---|---|---|
| `VerifyUser` | `POST {base}/oauth/authorize_device` → `POST {base}/oauth/token` | RFC 8628 device flow, `scope=read_api`, grant `urn:ietf:params:oauth:grant-type:device_code` |
| `VerifyAccessToken` | `GET {base}/oauth/token/info` → `GET {base}/api/v4/user` | token-info `application.uid` must equal the device client id (#4627); subject is `gitlab:<username>`; **submitted bearer only** on both |
| `PermissionLevel` | `GET {base}/api/v4/projects/{id}/members/all` | bounded paginated exact-match walk |
| `ResolveMembership` | `GET {base}/api/v4/groups/{id}/members/all` | same walk; `ref` is a group `full_path` |

### Subject shape and the foreign-provider guard

Every subject is `<provider>:<login>`. Both permission methods and `ResolveMembership` require the `gitlab:` qualifier. They refuse foreign, unqualified or blank logins before any network call. Strict reads preserve the observed username byte for byte. Ordinary reads retain their whitespace trimming. A `github:alice` and a `gitlab:alice` are distinct accounts, so resolving one against the other's forge would answer an authorization question about the wrong human.

### Credential separation (binding condition 1)

The deployment credential (`FISHHAWKD_GITLAB_TOKEN`, sent as `PRIVATE-TOKEN`) is confined to `PermissionLevel`, `PermissionIdentity` and `ResolveMembership`.

`VerifyAccessToken` and `VerifyDeviceIdentity` send only the submitted bearer on both token-info and user lookup. Sending the deployment credential as well could let a revoked bearer resolve to the deployment user. `TestGitLabVerifyAccessToken_DeploymentCredentialNotSent` serves 401 for the submitted token and 200 for the deployment credential and requires verification to fail.

A nil accessor allows anonymous membership reads. On private projects GitLab answers 404, so ordinary login sees `PermissionNone` and strict login lacks a holder. The server warns at boot if the deployment credential is missing. An accessor failure returns `ErrCredentialAccessor` before any request. There is no anonymous retry.

### Credential-bearing requests refuse cross-origin redirects

The member reads and both verification methods use a client copy whose `CheckRedirect` refuses userinfo or any hop that leaves the original origin (`credentialClient` / `refuseCrossOriginRedirect`). Same-origin hops are still followed, bounded by `gitLabMaxRedirects = 10` (restating the cap that setting `CheckRedirect` displaces).

Go's redirect handling strips only a known set of sensitive headers (`Authorization`, `Cookie`, `WWW-Authenticate`) on a cross-host hop; a **nonstandard** header is copied verbatim — and GitLab's credential header, `PRIVATE-TOKEN`, is exactly that. Without the refusal, a GitLab instance or any proxy in front of it that answers a members read with a `302` to a host it controls receives `FISHHAWKD_GITLAB_TOKEN` in full, and that host's reply is accepted as the authorization answer. A redirect target could also dictate the issuing client or subject, even if the HTTP client stripped the submitted bearer.

Origin comparison is scheme + host, lowercased, with the default port normalized away; a scheme downgrade (`https` → `http`) is a **different** origin and is refused, because sending the deployment credential in clear is a leak too. Pinned by `TestGitLabMembers_CrossOriginRedirect_RefusedAndCredentialNotLeaked` (the redirect target is a real in-test server that grants Owner and records the header, so a followed redirect shows up as both a leaked credential and a wrong `admin` verdict), `TestGitLabVerifyAccessToken_CrossOriginRedirect_Refused`, `TestGitLabMembers_SameOriginRedirect_Followed`, and `TestGitLabOrigin`.

### `slow_down` is MONOTONE

RFC 8628 `slow_down` means "poll less often", so it may only ever **lengthen** the device-flow poll interval. The token endpoint is untrusted input on this path: a response carrying a positive `interval` **smaller than** the one in effect (or below `minPollInterval`) would otherwise shrink the delay, turning the back-off signal into a licence to poll faster. A forge-supplied interval is therefore adopted only when it is strictly larger than the current interval; anything else — smaller, equal, or absent — falls back to the fixed `slowDownIncrement`, so `slow_down` always costs the caller time. `TestGitLabVerifyUser_SlowDownBumpsInterval` covers all four: larger, absent, smaller, and equal.

### Device application ≠ browser application (binding condition 7)

`deviceClientID` is the client_id of a **NON-Confidential** GitLab application. This provider never holds or sends a `client_secret`: RFC 8628 §3.4 specifies the device access-token request as client_id-only for a public client, while the browser sign-in leg (`backend/internal/auth/gitlab_oauth.go`) sends a `client_secret` and so requires a **Confidential** application. Hence a separately-named `FISHHAWKD_GITLAB_DEVICE_CLIENT_ID` with **no fallback** to the browser leg's client id. `TestGitLabDeviceFlow_SendsNoClientSecret` asserts neither device-flow POST carries a secret.

### `access_level` mapping

Deny-by-default: any value not listed maps to `PermissionNone` — including newly-introduced levels such as Planner or Minimal Access — matching `permissionRank`'s posture that an unrecognized tier ranks zero. A Guest therefore does not satisfy the mint's default `write` minimum.

| GitLab `access_level` | Role | `Permission` |
|---|---|---|
| 10 | Guest | `read` |
| 20 | Reporter | `triage` |
| 30 | Developer | `write` |
| 40 | Maintainer | `maintain` |
| 50 | Owner | `admin` |
| anything else | — | `none` |

### The members walk is COMPLETE, not first-page (binding constraint 9)

`PermissionLevel`, `PermissionIdentity` and `ResolveMembership` share `findMemberExact`. It returns the entire matching row. A missing or null access level on that row is an invalid response. It mirrors the pattern this repo already ships and tests at `backend/internal/auth/gitlab_membership.go`:

- `per_page=100`, `page=N`; next page decided by an RFC 5988 `Link rel="next"` header when present, falling back to "the page was full" when the deployment or a proxy strips Link headers. The walk uses only the relation and builds the next request from the same endpoint with an incremented page number.
- **`query=` is never authoritative.** GitLab's `query` is a PARTIAL filter, so it is sent only as a server-side NARROWING optimization; the exact, case-sensitive username comparison happens client-side on every page. A GitLab that widens or ignores `query` changes only how many pages are walked, never the verdict.
- **Per-page byte cap** `gitLabMaxMemberPageBytes` (4 MiB): an oversized body is REJECTED, never truncated-and-parsed. A truncated page is a partial member set, and answering an authorization question from one is the same silent wrong answer the walk exists to prevent.
- **Page bound** `gitLabMaxMemberPages = 50` × `gitLabMembersPerPage = 100` = 5000 members. Exceeding it returns an **error** (the mint surfaces a 500), never a silent `PermissionNone`/`false`: a truncated walk that denies is an invisible wrong-authorization answer, so it must be loud.
- A **404** is a clean deny for ordinary reads (`PermissionNone` / `false`, nil error). Strict reads return `ErrInvalidForgeUser` because no holder was observed.
- Rate limiting → `ErrRateLimited` so the caller backs off. GitLab's headers are the un-prefixed `RateLimit-*` family; a **429** is unambiguously the rate limiter and counts with or without headers, while an ambiguous **403** counts only when it carries `Retry-After` or `RateLimit-Remaining: 0`.

`/members/all` — not `/members` — is deliberate: it includes members INHERITED from an ancestor group, so a user granted Developer on the parent group but never added directly to the project is not denied. That direction is over-permissive relative to `/members`, and the mint's `OperatorMinPermission` gate (default `write`) is the backstop.

## Wiring and first consumer

Wired via config-gated factories into a FORGE-KEYED map: `serve.go::resolveIdentityProvider` constructs the GitHub impl only when OAuth client config is present and hands it to the singular `Config.IdentityProvider`, which `server.New` seeds into `Config.IdentityProviders["github"]` STRICTLY BEFORE defaulting a nil singular field to `identity.NewNoOp()` (so the NoOp is never in the map); `serve.go::resolveGitLabIdentityProvider` lands the GitLab impl directly in `Config.IdentityProviders["gitlab"]` (E66.4).

**Consumers resolve per forge.** The approvals gate (`server/quorum.go::resolvePredicates`, E45.49 / #3466) derives the run's forge from the run row's `InstallationRef` and looks the provider up through `predicateIdentityProvider` — `IsConfigured`-gated (nil / typed-nil / NoOp excluded) with NO device-client-id filter, because quorum needs only `PermissionLevel` / `ResolveMembership`, not the device flow. A forge with no configured provider answers `503 forge_unavailable` / `reason: identity_provider_unconfigured` / `retryable: false` rather than the misleading `403` the NoOp's clean deny used to produce. Two residuals: `resolveGitLabIdentityProvider` still requires BOTH `FISHHAWKD_GITLAB_BASE_URL` and `FISHHAWKD_GITLAB_DEVICE_CLIENT_ID` to construct the provider at all (a base-URL-plus-`FISHHAWKD_GITLAB_TOKEN`-only deployment gets the actionable 503 naming the missing variable), and the repo ACL (`serve.go::resolveRepoVisibility`) remains GitHub-singular.

### Endpoint binding — Mode 1 only; per-installation deferred (E44.16 / #2094)

`WithBaseURLs` sets `apiBaseURL` / `oauthBaseURL` **once at construction** from the deployment-default endpoints (threaded from `FISHHAWKD_GITHUB_API_URL` / `FISHHAWKD_OAUTH_*`). Per-installation (Mode 2) routing is **deferred, not wired** — the sibling REST/GitLab clients route per installation, this provider does not — because no genuine consumer exists in the current code:

- The provider is a **boot-time singleton** and its `IdentityProvider` interface carries **no installation ref** on any method.
- `oauthBaseURL` feeds the **device-flow / OAuth login host**, and login is pre-identification: the installation is unknown until *after* the default-host device flow resolves the subject. So `oauth_base_url` (the override's device-flow leg) has no post-identification consumer here.
- `PermissionLevel` / `ResolveMembership` run post-identification but take `repo` / `subject` / `ref` (no installation ref) and read the API host — there is no seam to resolve an installation from those inputs.

Shipping a per-installation construction path exercised only by tests would be dead routing (binding condition 1 forbids it). A per-installation identity leg needs an interface that carries installation context — an operator-filed follow-up, mirroring the deferred web-OAuth leg (`backend/internal/auth`). `serve.go` still consumes the resolver's `forge_base_url` for the REST client and gitlab forge via `installationBaseURLResolver`; only the `oauth_base_url`/identity leg is deferred.

## Client binding (#4627)

`VerifyAccessToken` and `VerifyDeviceIdentity` both check who issued the token. Owner resolution alone accepts a token the same human obtained through ANY client — another OAuth app, a personal access token, an automation credential — so before the subject is resolved, each provider binds the token to the deployment's OWN device OAuth client through the forge's introspection surface, fail-closed:

| Provider | Introspection call | Accepted only when | Credential |
|---|---|---|---|
| GitHub | `POST {api}/applications/{client_id}/token` `{"access_token":…}` (check-a-token) | `200` and `app.client_id` byte-equals `clientID` | Basic `clientID:clientSecret`, **no** Bearer header |
| GitLab | `GET {base}/oauth/token/info` | `2xx` and `application.uid` byte-equals `deviceClientID` | the presented token as `Authorization: Bearer` only |

- **Refusal classes** (each a non-nil error wrapping a sentinel, so callers classify without reading text): `ErrTokenClientMismatch` (a foreign, empty, null or absent issuer; comparison is exact and case-sensitive), `ErrIntrospectionRefused` (a non-success status — GitHub answers `404` for a token not valid for the client, GitLab `401` for one that is not an OAuth grant), `ErrIntrospectionFailed` (transport error, refused redirect, oversized or undecodable reply), `ErrRateLimited`. No introspection error string carries a response body: GitHub's `200` body echoes the token.
- **`ErrClientCredentialUnconfigured`** is returned before any HTTP call when the provider lacks the introspection credential (GitHub: `clientID` or the secret from `WithClientSecret`; GitLab: `deviceClientID`, which would otherwise compare equal to a null issuer). The mint handler maps it to `503 tokens_unconfigured` naming the env var — never a fallback to owner-only verification.
- **Redirects.** GitHub's check refuses ANY redirect (`refuseAnyRedirect` returns `http.ErrUseLastResponse`, so a `3xx` is refused as a non-200 and the Basic credential never follows a hop). GitLab's token-info keeps `credentialClient`'s policy: a same-origin hop (scheme + host + port) is followed carrying the bearer and the uid comparison runs on the FINAL response; a cross-origin hop, including `https` → `http` on the same host, is refused before the target is contacted.
- **Not on `VerifyUser`**: its token comes from the provider's own device flow by construction. GitLab's `VerifyUser` and `VerifyAccessToken` share one subject derivation (`resolveUser`).
- **GitLab mapping of the "App/installation token" class**: project/group access tokens and CI job tokens (no OAuth application), refused like a personal access token.
- **Counterfactual vehicles**: `TestVerifyAccessToken_RefusesTokenNotIssuedToClient` / `_RefusesForeignOrMissingIssuer` / `_UnconfiguredClientCredential` / `_IntrospectionRedirectRefused` / `_IntrospectionFailureRefuses` and their `TestGitLabVerifyAccessToken_*` twins plus `_TokenInfoSameOriginRedirectFollowed` / `_TokenInfoSchemeDowngradeRedirectRefused`. Each fake forge's user lookup resolves EVERY token in its table, so only the binding refuses.

**Ordinary device login (E39.3 / #1708)** uses the token-login mint handler (`server/tokens.go::handleTokenLoginMint`, `POST /v0/tokens/login`). It verifies the token's owner as described above and gates issuance on `PermissionLevel(OperatorRepo, subject).AtLeast(OperatorMinPermission)` and the operator scope ceiling. `GET /v0/tokens/login` advertises the OAuth `client_id` for the CLI device flow.
