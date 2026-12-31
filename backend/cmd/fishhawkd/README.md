# fishhawkd

Fishhawk control-plane daemon binary: the backend HTTP API server plus its operational subcommands
(`serve.go`, `migrate.go`, `token.go`, `audit_rehash.go`, `account.go`, `installation.go`, `member.go`, `oauthclient.go`, `approver_members.go`, `repo.go`).

## `version` (E74.8 / #4117)

`fishhawkd version` and `fishhawkd --version` print `version.String()` — `<Version> (<GitSHA>)`, or the bare `<Version>` on an unstamped build — to stdout and exit 0, the same shape `fishhawk version` prints. Both are handled in `run` BEFORE `splitCommand`, which would otherwise route the `-`-prefixed `--version` to the implicit `serve` (whose flag parse rejects it). The values are stamped by `scripts/release-ldflags fishhawkd …`; see `backend/internal/version/README.md` for every binary's surface.

## Tenancy registration subcommands (`account` / `installation` / `member`, E45.33 / #2923, E44.34 / #2924)

The operator write path for the ADR-057 tenancy `accounts` / `installations` / `account_members`
rows. `account` / `installation` gate GitLab run creation; `member` admits the first human on a
self-hosted install (the first-user bootstrap). Like `token`, they talk to Postgres directly (`--db` /
`FISHHAWKD_DATABASE_URL`), side-stepping the running server, and back the domain surfaces in
`backend/internal/account/{registry,member_lifecycle}.go`. Before these existed the only path was hand-written
SQL (`docs/deploy/gitlab.md`, `docs/deploy/self-hosted.md`).

| Command | Flags | Effect |
|---|---|---|
| `account create` | `--db`, `--provider` (**required**, `github`\|`gitlab`), `--account-key` (**required**), `--display-name`, `--granularity` | Upsert one `accounts` row (idempotent on `provider,account_key`). `--granularity` defaults per provider — `organization` for github, `group` for gitlab — and must be one of `enterprise\|organization\|group\|user`. `user` is the personal-namespace tier: `account_key` is the owner's exact login. Personal auto-join needs an enabled policy and valid endpoint configuration, but no successful list read (E44.35 / #2925). Re-running without `--display-name` clears the stored name; `home_region` (owned by the region pin) is never touched — see the account README's omitted-field convention. |
| `account list` | `--db`, `--provider` (filter) | Render the registered accounts. |
| `installation register` | `--db`, `--provider` (**required**), `--account-key` (**required**), `--installation-ref` (**required**), `--project-path` (**required for `--provider gitlab`**), `--forge-base-url`, `--oauth-base-url` | Upsert one `installations` row under the named account (idempotent on `provider,installation_ref`). **FAILS CLOSED** naming the `account create` remedy when the account does not exist — it never materializes it. |
| `installation list` | `--db`, `--provider` (filter) | Render each installation with its owning `account_key` and `PROJECT_PATH` (the impact-inventory read the auth-change checklist asks for). |
| `member invite` | Login, optional selection, proof or `--unbound`, optional `--role admin\|member` | Without a selection, create a new grant or fail if occupied. A selected active grant can change role or convert from `auto_join` to `invited` with unchanged binding. Converting enterprise auto-join with proof also enrolls the holder. Specify `--role` for an existing admin. Otherwise the default is `member`. No `--origin`. Create the account first. |
| `member list` | Optional `--provider` and/or `--account-key`, or exact login and selection | Show ID, revision, key, provider, current or retired login, role, origin, state and binding or unbound warning. Exact lookup can inspect history by its former login. |
| `member bind` | Login, selection, proof, at most one of `--new-member-ref LOGIN`, `--renew`, `--replace` | Enroll by default, rename the same holder, renew a revoked current row, or replace a revoked bound holder with a fresh invited member on a different host or ID. With proof for the same workspace, retired login, host and ID, return the retired UUID as an invited member. Only this return may remove a revoked login-only entry. Unsupported authorities accept `--unbound` for replacement or unbound renewal. Enterprise auto-join also accepts unbound renewal. |
| `member revoke` | Login, selection, optional proof or `--acknowledge-login-only` | Use stored proof, enroll a verified holder during removal, or explicitly acknowledge the limits of a login-only revocation. Repeat with a fresh selection to end remaining matching sessions. |

The database operator owns these one-shot flags (ADR-161 D1). All four
commands accept `--db` or `FISHHAWKD_DATABASE_URL`. Use each long flag once,
without padding or positional arguments. See `fishhawkd member bind --help`
for the shared syntax.

- Login means `--provider github|gitlab --account-key KEY --member-ref LOGIN`.
  Use the exact forge login. Selection adds `--grant-id UUID --revision N`
  from the same `member list` row. Refresh after each change. An exact lookup
  with a stale revision or no matching row exits 1. Incomplete selectors exit 2.
- Proof means `--forge-host HOST[:PORT] --forge-user-id ID`. Verify login,
  authority and positive decimal ID independently with a forge administrator
  and the person. Mirror effective web OAuth endpoints, including `serve`
  overrides, in the environment. The command makes no forge request.
  Unsupported configurations permit explicit unbound invitations and replacements. Login
  reuse can transfer unbound access. Unbound grants cannot qualify for ratification.
- A committed change prints the resulting row and `ended_sessions`, including
  zero. Enrollment ends conflicting linked sessions. Revoke and replacement
  end all links to the selected grant and matching legacy sessions in this
  workspace. Other grants' sessions stay untouched. On removal, first remove
  the person's permission on the operator repository to prevent fresh login
  tokens. Then inventory and revoke API and OAuth tokens separately, including
  dedicated credentials, for each reviewed current and former subject.
  Follow the [ordered cleanup commands](../../../docs/deploy/self-hosted.md#removing-access)
  printed on success. Membership commands change neither token family.

**`--provider` is required with no default** on tenancy writes. A GitLab namespace silently
created as a `github` account would satisfy every local constraint and then be invisible to the
GitLab authorization gate — the exact symptom this closes.

**Per-provider `installation_ref` shape** (validated against the shipped forge parser):

- `gitlab` — `gitlab:<project-id>`, a base-10 **positive** integer id (e.g. `gitlab:4242`).
- `github` — a **BARE** base-10 positive installation id with no `github:` prefix (e.g. `77`).

**Exit-code contract.** A missing-required flag or any input-shape validation failure (bad provider,
out-of-set granularity, malformed ref, non-`https` base URL, out-of-set `member` role) exits `2`
(usage). An unknown-account refusal and any database fault exit `1` (failure) — so a mis-typed flag is
distinguishable from a broken database by exit code alone. The split is driven by typed error kinds
(`account.ErrValidation` / `account.ErrAccountNotFound`, `errors.Is`), not message matching. Long-form
domain contract: `backend/internal/account/README.md`; operator quickstarts: `docs/deploy/gitlab.md`
(GitLab authz), `docs/deploy/self-hosted.md` (first-user bootstrap).

## Webhook receiver secrets

`FISHHAWKD_GITHUB_WEBHOOK_SECRET` (`--github-webhook-secret`) enables `POST /webhooks/github` (HMAC-verified);
when unset the endpoint responds 503 and `serve.go` warns.

`FISHHAWKD_GITLAB_WEBHOOK_SECRET` (`--gitlab-webhook-secret`) enables `POST /webhooks/gitlab` (E45.6 / #1860).
GitLab sends this secret VERBATIM in `X-Gitlab-Token` (no HMAC); when unset the endpoint responds 503.
Deliberately asymmetric with GitHub: an absent GitLab secret logs nothing (GitLab is optional — an absent-warn
would nag every GitHub-only deployment). The shared webhook delivery store (`webhook_deliveries` on Postgres,
else in-memory) is created when EITHER secret is set, so a GitLab-only deployment gets the store too — and
also when alert sources are configured (below), because the alert ingress keeps its replay nonce there.

## Alert trigger ingress (E35.4 / #1601, ADR-053)

`POST /v0/triggers/alert` turns an HMAC-signed alert into a conventions-complete incident issue, deduplicated
by alert fingerprint, with an optional per-source hotfix auto-start that ships OFF. Bearer tokens do not apply:
each source signs with its own secret. Contract (wire format, sources file, payload, response codes):
`backend/internal/alerttrigger/README.md`.

| Env var | Flag | Effect | Default |
|---|---|---|---|
| `FISHHAWKD_ALERT_SOURCES_FILE` | `--alert-sources-file` | YAML file declaring the accepted sources (`version: 1`; per source `id`, `secret_env`, `repo`, `work_item_type`, `parent_epic`, `labels`, `auto_start`, `workflow_id`, `runner_kind`). Secrets live in the env vars `secret_env` names (>= 32 bytes), never in the file. A malformed file, an unknown key, or an unset or short secret **fails startup**. Configured, one INFO names the source ids, a WARN (`alert trigger AUTO-START ENABLED`) names every source with `auto_start: true`, and a WARN names each missing dependency (database, GitHub App, delivery store) the route would otherwise answer `503 alert_store_unconfigured` for. Also creates the webhook delivery store when no forge webhook secret is set. | *(unset — ingress off; the route answers 503)* |
| `FISHHAWKD_ALERT_REPLAY_WINDOW` | `--alert-replay-window` | Timestamp tolerance: a request signed further than this from the server clock, in either direction, is refused `401 alert_replayed`. A Go duration in `(0, 15m]`; an unparseable or out-of-range value **fails startup**, whether or not a sources file is set. | `5m` |

`auto_start` defaults to `false` per source. An auto-started run carries the system-only
`trigger_source: alert` (`POST /v0/runs` refuses it `400 trigger_source_reserved`), is routed as the `diff`
trigger form for `applies_to`, and passes every admission gate a hand-started run does.

## Push notification sinks (#2292)

Optional outbound push when a run parks at a decision. No variable set → no
sink, and behaviour is unchanged. A half- or mis-configured sink FAILS startup
with an error naming the env var (never its value); a configured set logs one
INFO naming the sink kinds, which `/healthz` also lists as `push_sinks`.
Payload contract, delivery model and audit rows: `docs/notifications.md`.

| Env var | Meaning | Default |
|---|---|---|
| `FISHHAWKD_NOTIFY_WEBHOOK_URL` | Generic webhook target (`https`, or `http` to loopback only). | *(unset — sink off)* |
| `FISHHAWKD_NOTIFY_WEBHOOK_SECRET` | HMAC-SHA256 key for `X-Fishhawk-Signature-256`. REQUIRED with the URL; no unsigned mode. | *(unset)* |
| `FISHHAWKD_NOTIFY_SLACK_WEBHOOK_URL` | Slack incoming-webhook URL (a credential; never logged). | *(unset — sink off)* |
| `FISHHAWKD_NOTIFY_EMAIL_SMTP_ADDR` | SMTP `host:port`. | *(unset — sink off)* |
| `FISHHAWKD_NOTIFY_EMAIL_FROM` | Sender address; required with any email var. | *(unset)* |
| `FISHHAWKD_NOTIFY_EMAIL_TO` | Comma-separated recipients; required with any email var. | *(unset)* |
| `FISHHAWKD_NOTIFY_EMAIL_USERNAME` / `FISHHAWKD_NOTIFY_EMAIL_PASSWORD` | Optional SMTP AUTH (both or neither); refused over an unencrypted connection. | *(unset)* |
| `FISHHAWKD_NOTIFY_EMAIL_STARTTLS` | STARTTLS toggle. | `true` |

Shutdown drains in-flight deliveries after the HTTP server stops, bounded by
one 15s deadline that never waits on an abandoned delivery.

## MCP route (`--mcp-route`, ADR-076 slice 2 / E66.2 #2390)

`FISHHAWKD_MCP_ROUTE` (`--mcp-route`) controls whether fishhawkd serves the
Fishhawk MCP tool surface at `POST/GET/DELETE /mcp`.

| Env var | Flag | Values | Default |
|---|---|---|---|
| `FISHHAWKD_MCP_ROUTE` | `--mcp-route` | `on` \| `off` (empty means `on`) | `on` |
| `FISHHAWKD_MCP_ALLOWED_ROOTS` | `--mcp-allowed-roots` | OS path-list (`:` unix, `;` Windows) of absolute checkout roots | *(empty — fail closed)* |

**LOUD NOTE — leaving `FISHHAWKD_MCP_ALLOWED_ROOTS` unset REFUSES every
path-taking verb over `/mcp`** (E66.63 / [#3589](https://github.com/kuhlman-labs/fishhawk/issues/3589)).
`working_dir` and `spec_file` are caller-supplied filesystem paths, so over an
HTTP transport any authenticated MCP caller could otherwise point a verb at an
arbitrary directory on this host. Every such input must now resolve — after
`filepath.Clean` plus symlink evaluation of BOTH the candidate and each
configured root — inside an allow-listed root, or the call is refused
`path_outside_allowed_roots` BEFORE any filesystem read. An empty list is the
FAIL-CLOSED posture, not "unrestricted": `fishhawk_validate`,
`fishhawk_start_run`, `fishhawk_run_stage`, `fishhawk_dispatch_stage`,
`fishhawk_run_children`, `fishhawk_drive_run`, `fishhawk_start_campaign` and
`fishhawk_start_campaign_item_run` all refuse until a root is configured.
(Inline `workflow_spec` reads no filesystem and is unaffected.) Containment
compares cleaned, symlink-resolved paths BYTE-WISE with a separator anchor, so
`/roots/repo-evil` is not inside `/roots/repo` — and because it is byte-wise
there is no case folding: on a case-insensitive filesystem (Windows, macOS by
default) supply roots in the canonical case the filesystem reports. A checkout
path containing the OS path-list separator cannot be expressed in the list. This
is a BEHAVIOUR CHANGE for an existing HTTP-driven loop: set the variable (or the
flag) to the checkout roots your callers legitimately drive. Full contract:
[mcpserver README — path confinement over HTTP](../../internal/mcpserver/README.md).

Any other value FAILS STARTUP with `invalid --mcp-route` rather than degrading
silently: an operator who wrote `--mcp-route=disabled` intending to close the
surface must be told, not discover later that the route was served all along.

**LOUD NOTE — the shipped `--addr` default blocks the route.** The route is
loopback-only per ADR-033, and the default `FISHHAWKD_ADDR` / `--addr` value
`:8080` binds EVERY interface (`net.Listen` treats an empty host as "all
available unicast addresses"). So on a stock configuration `/mcp` answers
`403 mcp_route_loopback_only` until the listen address is set to
`127.0.0.1:8080`. The unspecified host is deliberately not clamped to loopback:
fishhawkd has already bound every interface by then, so treating `:8080` as
loopback would serve the tool surface off-host behind a bare bearer.

Use `--mcp-route=off` as the explicit opt-out for a deployment that binds a
non-loopback address on purpose — all three methods then answer
`404 route_not_found`, which is distinguishable from an unrouted path.

**A HOSTNAME `--addr` binds its resolved loopback IP, not the name.** When the
route is served and `--addr` names a host (e.g. `localhost:8080`), the daemon
binds the loopback IP that host resolved to at startup. Handing the name to
`net.Listen` would re-resolve it at bind time, so a DNS record changed between
startup and the bind could put the bare-bearer tool surface on an off-host
interface the route still classified as loopback. If the bound address is
somehow not loopback while the route is enabled, **fishhawkd refuses to serve at
all** (naming `FISHHAWKD_ADDR=127.0.0.1:8080` / `--mcp-route=off`) rather than
serving REST with an exposed `/mcp`. Every other verdict — route off, a
non-loopback or unparseable address — binds `--addr` exactly as configured.

`serve.go` wires `mcpserver.NewServer` into `server.Config.MCPServerFactory`;
the route reaches the tool registry through that seam rather than importing the
package (a direct import would close an import cycle in `mcpserver`'s own test
binary). A deployment that somehow left it unwired gets `503
mcp_route_misconfigured` naming the gap.

There is deliberately **no `--mcp-self-url` flag.** The base URL the tools dial
back on is derived from the validated loopback listener (and pinned to its
resolved IP), so no operator-settable knob can aim the loopback round-trip — and
every caller's raw bearer — off-host. Long-form contract:
`backend/internal/server/README.md`.

## Dev fixtures (`--dev-fixtures`, E72.2 / #3326)

DEV ONLY. `scripts/dev preview` sets it on the acceptance-preview serve line so
the sandboxed acceptance agent can materialize named scenarios; never enable
it on a production deployment.

**Either `--dev-fixtures` or `--dev-stub-forge` puts the daemon in DEV MODE
(E72.13 / #3500).** A dev-mode daemon refuses the host-dispatch spawn marker
(`POST /v0/runs/{run_id}/stages/{stage_id}/host-dispatch`) for EVERY caller —
anonymous, `fhm_` and `write:runs` operator tokens alike, before the auth
ladder — with 403 `host_dispatch_refused_dev_mode` plus a
`host_dispatch_refused` audit row, so no MCP host-spawn verb can spawn a runner
from it; `/healthz` advertises `dev_mode: true`; and every prompt response
carries `forge_writes: deny`, which the runner's pre-spawn forge-writes gate
refuses on (`runner_failed` reason `forge_writes_denied`, category C). There is
no separate flag: dev mode is the presence of a dev surface. Contract:
`backend/internal/server/README.md` § "Preview/dev-mode host-dispatch refusal".

| Env var | Flag | Effect | Default |
|---|---|---|---|
| `FISHHAWKD_DEV_FIXTURES` | `--dev-fixtures` | With `--db`: registers `GET/POST /v0/dev/fixtures` and `POST /v0/dev/sign` (a `WARN` names the surface at boot). Every route refuses a non-loopback peer `403 dev_surface_loopback_only` and is credential-less (no CSRF exemption is needed — the csrf middleware passes a session-less identity). Without `--db` the surface stays OFF and the log says so (`dev fixtures requested but no database configured; surface stays off`). **Trace-store consequence:** with `FISHHAWKD_S3_BUCKET` unset the daemon selects an in-memory trace store (`trace store: in-memory (dev fixtures)`) so the preview's `POST /v0/runs/{id}/trace` → `cost_recorded` → `spend_alert` / `unpriced_model_alert` path is drivable (#1874); a configured bucket always wins. If the trace store is the ONLY thing you want, use `--dev-trace-store` instead — it selects the same store without mounting a dev surface, so forge writes stay live (E45.76 / #3601). | `false` |
| `FISHHAWKD_DEV_STUB_FORGE` | `--dev-stub-forge` | **DEV ONLY (E72.3 / #3327).** Serves GitHub AND GitLab from ONE in-process stub forge (`backend/internal/forge/stub`): `cfg.GitHub` and the registered `gitlab` forge are pointed at `http://stub-github.invalid` / `http://stub-gitlab.invalid` through an in-process round-tripper (no socket, no second port), the gate merger is bound as the App block binds it, and the six loopback-only, credential-less `/v0/dev/forge*` control routes are registered (snapshot, reset, seed/read issues, seed pulls, signed in-process webhook delivery). **Refuses to coexist** with `FISHHAWKD_GITHUB_APP_ID` or `FISHHAWKD_GITLAB_TOKEN` — boot fails with `dev stub forge misconfigured … --dev-stub-forge cannot coexist with a configured GitHub App or GitLab token`. **Defaults both webhook secrets** (`FISHHAWKD_GITHUB_WEBHOOK_SECRET` / `FISHHAWKD_GITLAB_WEBHOOK_SECRET`) to the stub's fixed dev constants when unset, so both receivers and the delivery store come up; an operator-supplied secret wins per family. A `WARN` (`DEV STUB FORGE ENABLED`) names the surface at boot. Does not need `--db`. Never enable in production. |  `false` |
| `FISHHAWKD_DEV_TRACE_STORE` | `--dev-trace-store` | **DEV ONLY (E45.76 / #3601).** With `FISHHAWKD_S3_BUCKET` unset, selects the same in-memory trace store `--dev-fixtures` does — boot line `trace store: in-memory (dev trace store)` — but mounts **NO dev surface**, so the daemon is NOT in dev mode: forge writes stay live, host-dispatch is not refused, and `/healthz` omits `dev_mode`. The store is **EPHEMERAL**: every trace bundle is lost on restart, which the boot log says in its own `WARN` (`trace store is EPHEMERAL … selected_by=dev trace store`). A configured bucket always wins; `--dev-fixtures` wins the `selected_by` attribution when both are set. Prefer `FISHHAWKD_S3_BUCKET` + `make s3-init` for a durable local loop. Does not need `--db`. | `false` |

**A dev-mode boot emits a one-line consequence `WARN`** (`DEV MODE ACTIVE (… mounted): forge writes are DENIED …`, E45.76 / #3601) naming every consequence above plus both trace-store alternatives, emitted once after both surfaces resolve. It is keyed on the MOUNTED surfaces, not on the flags: `--dev-fixtures` without `--db` mounts nothing, so that boot draws no denial warning — a daemon never warns about a denial it is not applying.

Route contract: `docs/api/v0.md` § "Dev fixtures (preview only)"; scenario
catalog and applier: `backend/internal/devfixtures/README.md`; agent-facing
rules: `docs/acceptance-preview.md` § "Seeded fixtures".

## OAuth 2.1 authorization server (ADR-076 slice 3 / E66.19 #2436)

Five flags/env vars configure the embedded OAuth 2.1 authorization server that
mints Fishhawk access tokens to MCP clients (the four
`/.well-known/oauth-authorization-server` + `/v0/oauth/{authorize,token}`
routes). **`--oauth-issuer` alone enables the AS** — empty means off, and every
one of the four routes then answers `503 oauth_as_unconfigured`. When the issuer
is set but any input is defective the server resolves MISCONFIGURED and the four
routes answer the same `503` (never a partial metadata document); an INVALID
issuer or resource **refuses to start**. Full state machine and handler contract:
`backend/internal/server/README.md`.

| Env var | Flag | Meaning | Default |
|---|---|---|---|
| `FISHHAWKD_OAUTH_ISSUER` | `--oauth-issuer` | RFC 8414 issuer — an **https origin-only** URL (no path); the sole AS enablement signal. An invalid value refuses startup | empty (AS off) |
| `FISHHAWKD_OAUTH_RESOURCE` | `--oauth-resource` | RFC 8707 resource indicator the AS binds tokens to | empty → `<issuer>/mcp` |
| `FISHHAWKD_OAUTH_CODE_TTL` | `--oauth-code-ttl` | authorization-code lifetime | `60s` |
| `FISHHAWKD_OAUTH_ACCESS_TOKEN_TTL` | `--oauth-access-token-ttl` | issued access-token lifetime (`expires_in`). **Short by design** (E66.5 / #2393): a session rides the refresh grant (rotation + reuse detection), so a leaked bearer is useful for minutes, not an hour. A deployment that needs the old lifetime sets `1h` explicitly; a client refreshing proactively derives its margin from this value (`credstore.RefreshSkew`), pinned together by `oauthttlskew_test.go` | `15m` |
| `FISHHAWKD_OAUTH_REFRESH_TOKEN_TTL` | `--oauth-refresh-token-ttl` | issued refresh-token lifetime | `336h` |
| `FISHHAWKD_OAUTH_CIMD_RATE_BURST` | `--oauth-cimd-rate-burst` | per-source burst for the CIMD outbound-fetch limiter (#2441); zero/negative → default. There is no off switch — raise the burst to loosen it | `5` |
| `FISHHAWKD_OAUTH_CIMD_RATE_INTERVAL` | `--oauth-cimd-rate-interval` | per-source refill interval (one token per interval) | `10s` |
| `FISHHAWKD_OAUTH_CIMD_GLOBAL_RATE_BURST` | `--oauth-cimd-global-rate-burst` | GLOBAL burst — bounds total outbound fetch rate under /64 source rotation | `30` |
| `FISHHAWKD_OAUTH_CIMD_GLOBAL_RATE_INTERVAL` | `--oauth-cimd-global-rate-interval` | GLOBAL refill interval (one token per interval) | `1s` |
| `FISHHAWKD_OAUTH_REQUIRE_LOOPBACK` | `--oauth-require-loopback` | code-enforced loopback gate: when `true`, all four OAuth routes answer `403 oauth_as_loopback_only` unless the listener is loopback. OFF by default so it does not silently 403 the live-walk deployments that need a public bind — the limiter above is what protects an operator who leaves it off | `false` |

The CIMD limiter (#2441) bounds the outbound amplification the two unauthenticated
OAuth AS routes (`GET /v0/oauth/authorize`, `POST /v0/oauth/token`) expose: an
unseen `client_id` URL triggers one outbound CIMD fetch, and these knobs cap the
rate/volume. A refused request answers `429 temporarily_unavailable` with a
`Retry-After` header. The limiter is consulted ONLY on the store-miss branch, so a
pre-registered `client_id` is never throttled. See
`backend/internal/server/README.md` for the two-bucket contract.

These are the AS ISSUER-side knobs and are unrelated to the GitHub sign-in
OAuth-CLIENT endpoints below (`FISHHAWKD_OAUTH_AUTHORIZE_URL` et al.), which
point fishhawkd AT a forge's OAuth endpoints for user sign-in.

## OAuth client pre-registration and token revocation (`oauth client` / `oauth token`, E66.21 / #2438, E66.5 / #2393)

The operator write path for `oauth_clients` rows — the only caller of
`oauthstore.UpsertClient`. `resolveOAuthClient` (E66.19 / #2436) prefers a
pre-registered row over a CIMD fetch, so this verb is the documented path for a
client that hosts **no CIMD document** (Codex, #2394) and the surface where an
operator would otherwise hand-write SQL and get `redirect_uris` or
`token_endpoint_auth_method` subtly wrong. Direct DB via `--db` /
`FISHHAWKD_DATABASE_URL`, side-stepping the running server (the
`account`/`installation`/`member` precedent).

| Command | Flags | Behavior |
|---|---|---|
| `oauth client register` | `--db`, `--client-id` (**required**), `--redirect-uri` (**repeatable, ≥1 required**), `--token-endpoint-auth-method` (default `none`), `--grant-type` (repeatable; default `authorization_code`+`refresh_token`), `--response-type` (repeatable; default `code`), `--client-name`, `--client-uri`, `--logo-uri`, `--scope`, `--provider`+`--account-key` (owning **tenant**) | Upsert one `oauth_clients` row (idempotent on `client_id`, refresh-on-fetch). Validates every field the AS enforces AT REGISTRATION TIME. Prints `created` on a fresh row and `refreshed` on a re-register (read from the returned row's `first_seen_at`/`updated_at`). |
| `oauth client list` | `--db` | Render every registration with `SOURCE`, `ACCOUNT_ID`, `AUTH_METHOD`, both timestamps and `REDIRECT_URIS`. Empty table prints `no oauth client registrations`. |
| `oauth client remove` | `--db`, `--client-id` (**required**) | Delete the registration. **FAILS CLOSED** naming the id when no row carried it — a no-op delete reported as success would tell an operator they had revoked access when they had not. |
| `oauth token revoke` | `--db`, `--subject` (**required**), `--client-id` (optional filter; default every client) | Revoke every still-live AS-issued **access AND refresh** token for the subject via `oauthstore.RevokeGrantsForSubject` — one transaction, refresh tokens first, serialized with any in-flight rotation of the subject's lineages (E66.5 / #2393). Prints `access_revoked=N refresh_revoked=M` plus the resolved filter (`client_id=*` when unfiltered). A subject with nothing live is a **successful no-op** (`0`/`0`), unlike `client remove`: the already-revoked state IS the desired end state. Whitespace-padded `--subject` / `--client-id` are **refused naming the flag**, never trimmed into a different subject. This verb is the operator revocation surface; the RFC 7009 endpoint is deliberately NOT shipped (no public unauthenticated AS route in this slice). |

**Validation, each refusal naming the offending input:** every `--redirect-uri`
is run through `oauthas.MatchRedirectURI(uri, uri)` **self-paired** — exactly the
registered-side component rules the live authorize path applies (no userinfo, no
query, no fragment, absolute with a host), and unforgeable by the byte-equality
branch because both sides are the same string. `--token-endpoint-auth-method`
must be **`none`** — the only method the AS supports (a public-client-only token
endpoint that rejects any Authorization header). The resolved grant-type set must
contain **`authorization_code`**. `--provider` and `--account-key` must be
supplied **together or not at all**.

**`--client-id` is deliberately NOT validated as an https CIMD URL.**
Pre-registration exists precisely for a client that hosts no CIMD document, and
`resolveOAuthClient` URL-checks the id only on the store-MISS fall-through — so a
pre-registered non-URL id resolves store-first and is never URL-checked. Only
non-emptiness and absence of surrounding whitespace are enforced.

**Grant types default to `authorization_code`+`refresh_token`** (not an empty
set): the read-time default in `registeredGrantTypes` is `authorization_code`
ONLY, so a registration persisted with an empty set could never use
`grant_type=refresh_token` at the token endpoint — a pre-registered MCP client
would break on its first token refresh.

**`--provider`/`--account-key` name the owning TENANT, not a client-registration
forge.** `oauth_clients` has no `provider` column since 0064 (#2437); the flag
names deliberately match `account create` for operator muscle memory. The pair is
resolved to an `accounts` row and **FAILS CLOSED** naming the `account create`
remedy when it does not exist — never materialized. An untenanted registration is
legal (the column is nullable). `UpsertClient`'s `COALESCE` account stickiness
(#2433) is preserved: a refresh can adopt an untenanted row once but can never
MOVE a registration between tenants.

**`SOURCE` renders the constant `pre-registered` for every row, and that is the
truth, not a stub.** `resolveOAuthClient` deliberately performs no `UpsertClient`
on the authorize hot path (persisting a CIMD-fetched document there would make the
store-first branch shadow every later refresh and convert the fetcher's bounded
TTL into a permanent pin), so this CLI is the table's ONLY writer and every row is
pre-registered by construction. A `source` COLUMN is deliberately not added — it
could hold only that one value, the defect 0064 called out when it dropped
`provider`. Revisit if any future code path outside this CLI ever calls
`UpsertClient`.

**Exit codes:** a mis-typed/missing flag and any registration-validation refusal
exit `2` (usage); an unknown-account refusal, an unknown-client removal and any
database fault exit `1` (failure). Rendered output goes to stdout; every
diagnostic to stderr. Long-form store contract: `backend/internal/oauthstore/README.md`.

## Configurable GitHub / OAuth endpoints (E44.2 / #1826)

For GitHub Enterprise Server (Mode 1, self-hosted) and data-resident GitHub
Enterprise Cloud `<slug>.ghe.com` (Mode 2, EMU), the GitHub REST / App API and
OAuth hosts are configurable. All are **optional**: an empty value keeps the
`github.com` / `api.github.com` default, so an existing github.com deployment is
unchanged. `resolveGitHubEndpoints` (in `serve.go`) maps each env var onto the
matching per-client override; the four GitHub clients already accept a base-URL
override, so this is wiring only.

| Env var | Flag | Overrides | Default |
|---|---|---|---|
| `FISHHAWKD_GITHUB_API_URL` | `--github-api-url` | App installation-token mint + REST client base | `https://api.github.com` |
| `FISHHAWKD_GITHUB_UPLOAD_URL` | `--github-upload-url` | REST client release-asset upload host | `https://uploads.github.com` |
| `FISHHAWKD_OAUTH_AUTHORIZE_URL` | `--oauth-authorize-url` | OAuth web-flow authorize URL | `https://github.com/login/oauth/authorize` |
| `FISHHAWKD_OAUTH_TOKEN_URL` | `--oauth-token-url` | OAuth web-flow token URL | `https://github.com/login/oauth/access_token` |
| `FISHHAWKD_OAUTH_USER_URL` | `--oauth-user-url` | OAuth web-flow user-profile URL | `https://api.github.com/user` |
| `FISHHAWKD_OAUTH_ORGS_URL` | `--oauth-orgs-url` | OAuth web-flow user-orgs URL | `https://api.github.com/user/orgs` |
| `FISHHAWKD_GITHUB_INSTALLATION_HOST_ALLOWLIST` | `--github-installation-host-allowlist` | fail-closed allowlist of hosts the Mode-2 per-installation GitHub base URL (App mint + REST) may resolve to (comma-separated; exact host or `.ghe.com` leading-dot suffix) | empty → scheme/parse validation only |
| `FISHHAWKD_GITLAB_INSTALLATION_HOST_ALLOWLIST` | `--gitlab-installation-host-allowlist` | fail-closed allowlist of hosts the Mode-2 per-installation **GitLab** base URL may resolve to (separate from GitHub's — a workspace's github.com and gitlab.com hosts differ) | empty → scheme/parse validation only |

The forge-neutral **identity provider** (device flow + REST reads) is threaded
too, at Mode 1 only: its REST base comes from `FISHHAWKD_GITHUB_API_URL`, and its
device-flow / OAuth host is derived from the scheme+host of
`FISHHAWKD_OAUTH_AUTHORIZE_URL` (an unset or unparseable value keeps
`github.com`).

## GitLab browser sign-in (E44.22 / #2109)

Per-deployment OAuth credentials enable the GitLab browser sign-in pair
`GET /v0/auth/gitlab/{login,callback}`, mirroring the GitHub OAuth leg. The
endpoint host is `FISHHAWKD_GITLAB_BASE_URL` — the **same** base URL the
login-gate group lister uses — so a configured base URL both registers the
gitlab group lister and hosts this sign-in flow, making the seam-first group
auto-join (#1832) reachable. Deployment-default only: the whole flow runs at or
before user identification, so no installation (hence no per-installation
`oauth_base_url`) is knowable, mirroring the deferred GitHub web-OAuth leg. The
credential trio is **all-three-or-error** — a partial config exits at startup —
and all three are empty by default (feature off, both endpoints respond `503`).

| Env var | Flag | Purpose |
|---|---|---|
| `FISHHAWKD_GITLAB_OAUTH_CLIENT_ID` | `--gitlab-oauth-client-id` | GitLab (group-scoped) OAuth application client_id; empty disables `/v0/auth/gitlab/*` (503) |
| `FISHHAWKD_GITLAB_OAUTH_CLIENT_SECRET` | `--gitlab-oauth-client-secret` | GitLab OAuth application client_secret (secret: never logged); required with the client_id |
| `FISHHAWKD_GITLAB_OAUTH_CALLBACK_URL` | `--gitlab-oauth-callback-url` | public URL of `/v0/auth/gitlab/callback`; required with the client_id |
| `FISHHAWKD_GITLAB_DEVICE_CLIENT_ID` | `--gitlab-device-client-id` | client_id of a **separate, NON-Confidential** GitLab application for the RFC 8628 device flow (`fishhawk token login --provider gitlab`); requires `FISHHAWKD_GITLAB_BASE_URL`; **no fallback** to `FISHHAWKD_GITLAB_OAUTH_CLIENT_ID` |

### Two GitLab applications, not one (E66.4 / #2392)

An operator running BOTH GitLab legs registers **two** GitLab applications:

| Leg | Application | Config |
|---|---|---|
| Browser sign-in (`/v0/auth/gitlab/*`) | **Confidential** — the code exchange sends a `client_secret` (`auth/gitlab_oauth.go` `ExchangeCode`) | `FISHHAWKD_GITLAB_OAUTH_CLIENT_ID` / `_SECRET` / `_CALLBACK_URL` |
| Device flow (`fishhawk token login --provider gitlab`) | **NON-Confidential** — RFC 8628 §3.4 specifies the device access-token request as `client_id`-only for a public client, with no secret | `FISHHAWKD_GITLAB_DEVICE_CLIENT_ID` + `FISHHAWKD_GITLAB_BASE_URL` |

The two ids are **independent** and there is deliberately **no fallback** from
the device id to the browser id. No citable GitLab documentation was found
stating that one application serves both; the no-fallback design rests on the
absence of that citation rather than on a positive finding that one application
fails. Falling back would advertise an id in `GET /v0/tokens/login` discovery
that the CLI cannot drive.

Each leg is configured independently — either, both, or neither. Half-configured
is legal and silent-safe: a device leg without the browser trio still advertises
`gitlab` in discovery while `/v0/oauth/authorize` renders only the GitHub
sign-in; the converse offers both sign-in choices while discovery advertises
only `github`.

The device flow's `PermissionLevel` / `ResolveMembership` reads reuse the
EXISTING deployment credential `FISHHAWKD_GITLAB_TOKEN` (no new variable). It
is **never** sent on `VerifyAccessToken`'s `GET /api/v4/user`, which carries
only the submitted user token. When the credential is absent those reads go
ANONYMOUS: GitLab answers an unauthenticated members read on a private project
`404`, which maps to `PermissionNone`, which the mint's permission gate denies.
That fails CLOSED but is non-functional for the common private-repo case, so
boot WARNs, as it does when a base URL is set without a device client id.

The requested OAuth **scope is `read_api`**, which authorizes BOTH
`GET /api/v4/user` (the profile) and `GET /api/v4/groups` (the group-membership
auto-join list). `read_user` grants only the former and would deny every group
auto-join, so `read_api` is the single scope the whole flow needs. User identity
is forge-scoped (`users.provider`, migration 0061, `UNIQUE (provider,
github_user_id)`) so a GitLab numeric id never overwrites a GitHub user of the
same id.

**Mode 2 (per-installation)** rides on top of Mode 1: when a DB pool is present,
a single shared `account.EndpointResolver` (reading `installations.forge_base_url`)
is late-bound via `installationBaseURLResolver` into every per-installation forge
consumer:

- **GitHub App mint** — `githubapp.Client.ResolveBaseURL` (provider `github`).
- **GitHub REST client** — `githubclient.Client.ResolveBaseURL` (provider
  `github`), applied at the `buildRequest` choke point so every REST method
  routes without per-method edits; it reuses the SAME
  `FISHHAWKD_GITHUB_INSTALLATION_HOST_ALLOWLIST` as the mint (an install's host is
  identical whoever reads it).
- **GitLab forge** — the `gitlabclient.Factory` behind `forge/gitlab` (provider
  `gitlab`), gated by the separate `FISHHAWKD_GITLAB_INSTALLATION_HOST_ALLOWLIST`.

A SET column overrides the deployment default for that install; a NULL column or
unknown installation falls back to the deployment default; a **real DB error
FAILS CLOSED** (no credential shipped) rather than silently targeting the default
host. A nil DB pool leaves every hook nil → deployment default everywhere. Only
`forge_base_url` is consumed; `oauth_base_url` is **not** — its would-be consumer
(the OAuth / device-flow login host) is pre-identification, so the
per-installation OAuth + identity leg is **deferred** (see
`backend/internal/auth` and `backend/internal/identity`). See
`backend/internal/account/README.md`.

The resolved override is always validated for scheme/parse/host before the App
JWT ships (an `http://`, hostless, or malformed value fails the mint). On top of
that, `FISHHAWKD_GITHUB_INSTALLATION_HOST_ALLOWLIST` is an **optional,
default-off, fail-closed** host allowlist (E44.15 / #2093): when configured, the
resolved per-installation host must be an allowlisted entry — an exact host
(`acme.ghe.com`) or a leading-dot suffix (`.ghe.com`, matching any subdomain at
a true label boundary, so `notghe.com` is rejected) — or the mint fails before
the credential is transmitted. **Empty (the default) preserves today's posture
exactly** (scheme/parse validation only), which is safe because the sole writer
of `installations.forge_base_url` is the trusted operator-side
`UpsertInstallation` path (the same trust boundary as any config column). A
future production / tenant-facing writer of `forge_base_url` **must** configure
this allowlist — that deferral trigger is recorded in
`githubapp.Client.AllowedInstallationHosts`.

## Single-tenant deployment profile (ADR-057 Mode 1, E44.9 / #1833)

Five optional env vars bootstrap the ONE implicit account a self-hosted install admits through.
All five default **empty**, and an all-empty deployment is byte-identical to the hosted
multi-tenant posture (no bootstrap, no write).

| Env var | Flag | Effect | Empty means |
|---|---|---|---|
| `FISHHAWKD_SINGLE_TENANT_ACCOUNT_KEY` | `--single-tenant-account-key` | enterprise slug / org login / GitLab group path / **owner login** (for `user` granularity) — **and the sole enablement signal**. For `user` granularity it must match the authenticated login EXACTLY, including case (the comparison is byte-exact; no normalization) | hosted multi-tenant; bootstrap skipped |
| `FISHHAWKD_SINGLE_TENANT_GRANULARITY` | `--single-tenant-granularity` | `enterprise` \| `organization` \| `group` \| `user` | `enterprise`, once the key is set |
| `FISHHAWKD_SINGLE_TENANT_AUTO_JOIN_ROLE` | `--single-tenant-auto-join-role` | role minted on auto-joining members | `member`, once the key is set |
| `FISHHAWKD_SINGLE_TENANT_DISPLAY_NAME` | `--single-tenant-display-name` | cosmetic | NULL |
| `FISHHAWKD_SINGLE_TENANT_PROVIDER` | `--single-tenant-provider` | `github` \| `gitlab` | `github`, once the key is set |

**The account key alone enables the profile.** The defaults above are applied INTERNALLY after
enablement, never as flag defaults — otherwise every hosted boot would look configured. So the
three states are unambiguous: nothing set → skip; key set → bootstrap with defaults filled; any
other field set with the key EMPTY → **startup error** naming `--single-tenant-account-key`. That
last one is deliberate: degrading a half-configured profile to hosted mode boots a deployment
with no admitting account, where every sign-in is denied and nothing says why.

Startup also fails on an out-of-set granularity or provider (naming the flag and the accepted
values, instead of a raw SQLSTATE 23514 from the `accounts` CHECK constraints), on a configured
profile with no `FISHHAWKD_DATABASE_URL`, and on a bootstrap write error. The upsert is idempotent
and never touches `home_region`. Contract: `backend/internal/account/README.md`; operator guide:
`docs/deploy/self-hosted.md`.

## Repo-scoped in-workspace visibility (ADR-057 Amendment A2, E44.10 / #2071)

Membership in a workspace account is not membership in every repository inside it. On top of the
existing account scoping, read paths are narrowed for a **non-admin cookie-session** caller to the
repos that caller holds at least `read` on at the forge, mirrored per identity by
`backend/internal/repoacl` with a freshness TTL.

Both the admin bypass and admin writes require a positive role decision for
the exact grant linked at sign-in. A browser session issued before the workspace-grant migration
has no grant link. Requests made with that browser session have member-level access. Captains and admins must sign in again immediately and verify an
[all-stop read](../../../docs/deploy/self-hosted.md#rolling-out-workspace-grants).

| Env var | Flag | Effect | Unset means |
|---|---|---|---|
| `FISHHAWKD_REPO_ACL_TTL` | `--repo-acl-ttl` | how long a mirrored forge permission is served before it is re-resolved | `repoacl.DefaultTTL` (15m) |

**The filter is wired only when a database AND a configured identity provider are both present**
(`resolveRepoVisibility`). Either one missing leaves `server.Config.RepoVisibility` nil, which is
the untenanted-allow posture — exactly the pre-#2071 read surface, not a deny-all — and startup
logs a WARN naming which input was missing. That is also the no-code-revert kill switch: unwire the
identity provider and filtering stops. Startup logs an INFO with the effective TTL when it IS on.

The TTL is the whole staleness bound, in both directions: a permission GRANTED on the forge becomes
visible within it, and one REVOKED stays visible until the entry expires. Sign-in purges the
signing-in subject's mirrored entries so a fresh session re-resolves immediately; that purge is
deliberately **non-fatal** — if it fails, the surviving entries (grants included) simply revert to
the same TTL-bounded exposure the design already accepts everywhere else, which is a better trade
than failing sign-in closed on a transient DB blip. Shorter TTLs are safer but spend more forge
rate limit on cold pages.

Two failure classes are kept apart and must stay that way. A **forge** fault (outage or rate limit)
means the permission is unknown: that repo is not visible for the request, nothing is memoized, the
request otherwise proceeds, and it is logged at WARN naming the repo and reason — so a short page is
never silent. A **mirror-store** fault means the filter cannot function and the request answers
`503`. Long-form contract: `backend/internal/repoacl/README.md`; HTTP behavior and the
`repo_forbidden` code: `docs/api/v0.md`.

## Regional cells: handoff surface + region-scoped inference (ADR-062, E44.7 / #1831)

Four optional env vars turn this process into a *regional cell*. All four default empty, and an
all-empty deployment is byte-identical to a single-cell one.

| Env var | Flag | Effect | Empty means |
|---|---|---|---|
| `FISHHAWKD_HOME_REGION` | `--home-region` | the region THIS cell serves (`us`, `eu`, …) | region-pin surface **disabled** |
| `FISHHAWKD_HANDOFF_SECRET` | `--handoff-secret` | HMAC-SHA256 key shared with the directory plane | region-pin surface **disabled** |
| `FISHHAWKD_MODEL_BASE_URL` | `--model-base-url` | region-scoped inference endpoint for the Anthropic SDK reviewer | SDK default (`api.anthropic.com`) |
| `FISHHAWKD_MODEL_API_KEY` | `--model-api-key` | credential presented to that endpoint | falls back to `FISHHAWKD_ANTHROPIC_API_KEY` **only when `FISHHAWKD_MODEL_BASE_URL` is also empty** |

The two region-inference knobs are set **together or not at all**: either half alone is refused,
in the direction each half fails (see below).

**Pin surface construction is all-or-nothing.** `resolveRegionPin` (in `serve.go`) returns the
`(server.Config.HandoffSecret, server.Config.RegionPinner)` pair only when the region, the secret
**and** an account query surface (i.e. `FISHHAWKD_DATABASE_URL`) are all present; any one missing
returns `("", nil)` and logs once naming what is missing. Returning an empty secret even when a
secret *was* supplied is deliberate — half-configured is not a distinct posture, and it keeps the
downstream fail-closed guard depending on one condition instead of two.

Disabled is **fail closed, not permissive**: a request to the routed surface
(`server.RoutedOnboardingPath` = `GET /v0/onboarding/start`) that carries directory handoff
parameters is refused with 503 `region_pin_disabled`. Requests carrying no `fh_*` parameters pass
through untouched, which is what makes the flags a no-op for a single-cell deployment. Only that one
path is routed; the OAuth login/callback pair is deliberately not (see
`docs/deploy/regional-cells.md`).

**Region-scoped inference is process-level** (ADR-062 Q3(a)) — there is no per-account endpoint
registry. `FISHHAWKD_MODEL_BASE_URL` + `FISHHAWKD_MODEL_API_KEY` are threaded into
`anthropic.Config{BaseURL, APIKey}` by `planReviewerSet.newAnthropic`, so **both** the plan-review
and implement-review calls (one adapter, two prompt shapes) target the cell's in-region endpoint and
the review text never leaves the region. It governs the Anthropic **SDK** adapter only — the
`claudecode` and `codex` adapters are subprocesses whose endpoint is the CLI's own configuration.
`FISHHAWKD_MODEL_API_KEY` redirects a credential; it does **not** select the anthropic adapter,
which `FISHHAWKD_ANTHROPIC_API_KEY` still does.

The credential fallback is confined to the **default** endpoint. With `FISHHAWKD_MODEL_BASE_URL`
set and `FISHHAWKD_MODEL_API_KEY` unset, `inferenceAPIKey` resolves to the empty string rather than
the deployment's `FISHHAWKD_ANTHROPIC_API_KEY`: falling back there would send a production
credential — and the plan/review text it authenticates — to an operator-supplied host, which is
secret exfiltration via configurable egress. That half-configured posture fails closed and logs a
startup warning naming the missing key. Crucially, the protection does **not** rely on an empty
explicit key alone: because an empty `X-Api-Key` would not clear an ambient `Authorization: Bearer`
header, `anthropic.NewClient` appends `option.WithoutEnvironmentDefaults()` whenever the resolved key
is empty, so the Anthropic SDK adapter **neutralizes its ambient credential sources**
(`ANTHROPIC_API_KEY` / `ANTHROPIC_AUTH_TOKEN` / profiles) too. A deployment shell's ambient Anthropic
credential therefore cannot reach the operator-configured region endpoint (#2108).

The **mirror** half-configuration fails closed harder. With `FISHHAWKD_MODEL_API_KEY` set and
`FISHHAWKD_MODEL_BASE_URL` unset, the SDK would fall back to its **global default** endpoint and
send both the region-scoped credential and the plan/implement-review text out of the region.
Withholding the credential is not sufficient there — the request body still travels — so the
Anthropic SDK adapter is withheld **entirely**: `planReviewerSet.Default()` skips it (falling
through to `claudecode`/`codex` if either is configured, on a **non**-region-scoped cell — see the
refusal below) and `For("anthropic")` refuses by name, with a startup warning naming
`FISHHAWKD_MODEL_BASE_URL`. Set the endpoint, or unset the region key to run on the default endpoint
with `FISHHAWKD_ANTHROPIC_API_KEY`.

### A region-scoped cell refuses to boot without fully-configured in-region inference (#2107)

The subprocess fall-through above closes the SDK egress hole but not the subprocess one: `claudecode`
and `codex` carry their **own** (unverified, potentially global) endpoints, so on a region-scoped
cell a fall-through to them would still egress residency-sensitive review text outside the region.
`resolvePlanReviewers` therefore keys a hard **startup refusal** on the cell being region-scoped, not
on the inference config alone: when `FISHHAWKD_HOME_REGION` is set (`regionScoped()`) **and** in-region
inference is not fully configured (`FISHHAWKD_MODEL_BASE_URL` and `FISHHAWKD_MODEL_API_KEY` not both
set, `regionInferenceFullyConfigured()`) **and** any reviewer adapter is configured
(`anyReviewerConfigured()`), `resolvePlanReviewers` returns an error naming the missing variable(s)
and `serve()` logs it and returns `exitFailure` — the process refuses to start, so **no** reviewer
adapter can run. The refusal gates on `anyReviewerConfigured()`, so a region-scoped cell brought up
with **no** reviewer (e.g. DB/pin-surface first, reviewers added later) still boots and keeps the
existing "plan-review agent not configured" warning — the refusal fires only when a reviewer would
actually run and therefore egress.

When `FISHHAWKD_HOME_REGION` is **unset** (every deployment today), `resolvePlanReviewers` is
byte-for-byte unchanged: the mirror withhold-and-warn and the `claudecode`/`codex` fall-through above
are preserved. Residual (tracked as an operator follow-up): a region-scoped cell that IS fully
inference-configured but ALSO enables a `claudecode`/`codex` subprocess adapter could still egress via
a spec-declared `reviewers.agents[i].provider = claudecode/codex`; fully locking a regional cell to
region-pinned Anthropic only is a broader change than #2107.

### A subprocess reviewer whose CLI is absent from PATH is refused at resolution (#3583)

`claudecode` and `codex` are **subprocess** adapters: fishhawkd itself spawns them
(`server.reviewGrounding` → `claudecode`/`codex` `Client` builds an `exec.Cmd`). Before #3583,
`planReviewerSet.For()` validated only that the enabling flag was on, so setting
`FISHHAWKD_ENABLE_LOCAL_CLAUDE_REVIEWER` on a deployment with no `claude` binary — a chart install,
whose runtime image is `gcr.io/distroless/static-debian12:nonroot` and carries no agent CLI — turned
an honest `available: false` into a false `available: true` for a reviewer that could never spawn.

`For()` now resolves the configured binary against PATH (`resolveBinary`, through an injectable
`lookPath` seam defaulting to `exec.LookPath`) and fails closed with a message naming the binary, the
distroless constraint and `provider: anthropic` as the in-cluster alternative. Because `For()` is the
single chokepoint, the doctor `reviewers` rung, run-create's `unavailableSpecReviewers` (which emits
`reviewer_capability_unavailable`) and the review dispatch loop all inherit the refusal with no
change of their own.

Four properties, each test-pinned in `TestPlanReviewerSetForRequiresBinaryOnPATH`:

- **Branch order is load-bearing.** The flag refusal still wins when the flag is OFF — an operator who
  never enabled the provider keeps the `set FISHHAWKD_ENABLE_*` message and is not told about PATH —
  and the PATH check runs BEFORE `verifyModel`, so a deployment that cannot spawn the CLI at all is
  not first told its model is wrong.
- **The binary checked is the binary that will be spawned.** An empty `--local-claude-binary` /
  `--codex-reviewer-binary` / `--antigravity-reviewer-binary` resolves the adapter's own
  `DefaultBinary` constant, mirroring `claudecode.NewClient`/`codex.NewClient`/`antigravity.NewClient`'s
  zero-value defaulting; a configured absolute path is resolved verbatim (`exec.LookPath` treats a
  name containing a separator as a direct path).
- **Antigravity reviewer flags (ADR-162 D6 / #6098):** `--enable-antigravity-reviewer`
  (`FISHHAWKD_ENABLE_ANTIGRAVITY_REVIEWER`, default `false`), `--antigravity-reviewer-binary`
  (`FISHHAWKD_ANTIGRAVITY_BINARY`, default `agy`), `--antigravity-reviewer-model`
  (`FISHHAWKD_ANTIGRAVITY_MODEL`), `--antigravity-reviewer-effort`
  (`FISHHAWKD_ANTIGRAVITY_REASONING_EFFORT`), and `--gemini-api-key`
  (`FISHHAWKD_GEMINI_API_KEY`). Follows the same capability-gate, PATH-check, and
  region-scoped subprocess refusal rules as `claudecode` and `codex`.
- **`anthropic` is never probed.** It is an SDK adapter and spawns no subprocess.
- **`Default()` is deliberately NOT gated.** It has no error channel, so it cannot refuse; the bare
  count form still constructs the adapter and fails at spawn with the adapter's own
  `binary not found` error, as before.

The check is per reviewer RESOLUTION, not once at startup. A CLI installed after fishhawkd boots is
therefore picked up without a restart, at the cost of a TOCTOU window between the check and the
spawn — a window the adapter's own spawn-time error already closes, so the worst case is the
pre-change behaviour.

**Operator remedy on a chart install:** use `provider: anthropic` (set `FISHHAWKD_ANTHROPIC_API_KEY`).
There is no in-cluster fix — the distroless image has no CLI to install and no package manager.

#### Live validation (not covered by the offline tests)

Both refusal surfaces below are structural in unit tests but were NOT exercised against a running
fishhawkd in this change. To validate:

1. **Doctor refuses a reviewer whose CLI is absent.** Boot fishhawkd with
   `FISHHAWKD_ENABLE_LOCAL_CLAUDE_REVIEWER=true` on a host with no `claude` on PATH
   (`PATH=/usr/bin:/bin fishhawkd serve …`, having confirmed `command -v claude` is empty). Call
   `fishhawk_doctor` against a repository whose fetched spec declares `provider: claudecode`. The
   `reviewers` rung must report `available: false` with a reason naming the binary (`claude`) and
   `PATH` — and NOT the old `set FISHHAWKD_ENABLE_LOCAL_CLAUDE_REVIEWER` text.
2. **Run-create degrades on an unrunnable reviewer.** On that same posture, `POST /v0/runs`. The
   resulting `reviewer_capability_unavailable` audit entry must carry the PATH reason in its `error`
   key (that key was added by #3586).

### The run repository refuses to boot without the reap-path CAS capability (#2672)

`runRepoCASWiringError(cfg.RunRepo)` is a second **startup refusal**, called ONCE immediately before
`server.New` — after every decorator has been applied to `cfg.RunRepo` — mirroring the #2107
convention: the helper returns the error and the call site is the single distinctive point that logs
it (`run repository wiring refused startup`) and returns `exitFailure`. A non-nil `RunRepo` that does
NOT implement `run.StageCASTransitioner` refuses startup, because the reap-failure endpoint
(`POST /v0/runs/{run_id}/stages/{stage_id}/reap-failure`) HARD-REQUIRES that capability: rather than
degrade to `run.FailStage` (which can fail a live park), the reap path refuses every report at runtime
with `503 reap_failure_repo_not_cas`, so a daemon whose reap path is inert must not boot. The check is
scoped to a **non-nil** repo: a database-less boot legitimately leaves `RunRepo` nil (the reap endpoint
already answers `503 reap_failure_unconfigured`) and is unaffected. It is **inert for the postgres
repository** — `postgresRepo` implements the capability (guaranteed by a compile-time assertion in
`backend/internal/run/postgres.go`), so this refusal is unreachable in a real deployment; it exists as
defence-in-depth so a future non-CAS `RunRepo` wiring fails at boot instead of silently at the first
reap report.

## Work-management provider registration at startup (#1104)

`workmgmt_wiring.go` — `registerWorkmgmtProviders(cfg.GitHub, jiraClient, gitlabClient)`, called from
`serve.go`, registers each work-management provider gated on its OWN client:

- A configured **GitHub** client registers the `github_projects` work-item provider
  (`*githubclient.Client` satisfies the work-item `API` interface directly) **and** the
  product-feedback provider — the latter via `feedbackAPIAdapter`, since
  `FeedbackAPI.SearchOpenIssues` returns the workmgmt/github `MatchedIssue` type.
- A configured **Jira** client registers the `jira` work-item provider.
- A configured **GitLab** client registers the `gitlab` work-item provider
  (`*gitlabclient.Client` satisfies the gitlab `API` interface directly). It is gated on
  `FISHHAWKD_GITLAB_BASE_URL` + `FISHHAWKD_GITLAB_TOKEN` (all-or-warn, the jira precedent), built by
  `resolveGitLabClient` in `serve.go` (ADR-058 Phase 2, #1856).

An unconfigured client leaves that provider unregistered, and the affected endpoint keeps returning
**501** — the v0 not-yet-wired posture. This is the wiring behind #1104: `fishhawk_file_issue` /
`fishhawk_report_product_issue` answer 501 unless the providers are registered.

### The two GitLab surfaces are configured ASYMMETRICALLY (E44.8 / #1832)

`FISHHAWKD_GITLAB_BASE_URL` alone now enables a GitLab surface, so the
"gitlab partially configured … leaving it disabled" warning above does **not**
describe every GitLab path. Both facts, explicitly:

| Surface | Requires | Without the token |
|---|---|---|
| **Login-gate group auto-join** (`GitLabMembershipLister`, `backend/internal/auth/`) | `FISHHAWKD_GITLAB_BASE_URL` **only** — it reads `GET /api/v4/groups` with the **signing-in user's** OAuth access token | **enabled** |
| **Forge + work-item provider** (`gitlab` adapter, `fishhawk_file_issue`, …) | `FISHHAWKD_GITLAB_BASE_URL` **and** `FISHHAWKD_GITLAB_TOKEN` (PRIVATE-TOKEN) | disabled, endpoint 501 |

Startup logs both: the partial-config warning covers only the token-gated
provider, and a separate `gitlab login-gate group auto-join enabled …` line
names the lister. The lister becomes **reachable in production** once the GitLab
browser sign-in flow is configured (`FISHHAWKD_GITLAB_OAUTH_*`, E44.22 / #2109 —
see "GitLab browser sign-in" above), which drives `/v0/auth/gitlab/callback`
through the resolver with `provider=gitlab`. The two GitLab OAuth surfaces are a
THIRD asymmetry axis: the login-gate lister needs only the base URL (it reads as
the signing-in user), the forge/work-item provider additionally needs
`FISHHAWKD_GITLAB_TOKEN`, and the browser sign-in flow additionally needs the
`FISHHAWKD_GITLAB_OAUTH_*` credential trio (which shares the base URL as its
endpoint host).

### EMU enterprise auto-join (E44.8 / #1832)

Pointing `FISHHAWKD_OAUTH_AUTHORIZE_URL` at a data-resident GitHub Enterprise
Cloud host (`https://<slug>.ghe.com/login/oauth/authorize`) additionally enables
**enterprise-granularity** login-gate auto-join: the enterprise short code is
split off the EMU login (`<username>_<shortcode>`) and matched against
`enterprise`-granularity accounts carrying an `auto_join_role`. No new flag and
no extra forge call. On github.com / GHES posture no enterprise key is derived
at all — a public login cannot contain an underscore, so an ungated derivation
would be a spoofing surface. Seed such an account keyed by the enterprise SHORT
CODE. Enterprise automatic grants always stay unbound and use the login.
Ordinary enterprise invitations follow the configured authority rules.
Startup logs `emu_enterprise_auto_join` and `membership_providers`.

## Per-repo work-management conventions loader + break-glass override (E45.16 / #2022)

`serve.go` installs the per-repo conventions loader after `server.New`:
`buildRepoConventionsLoader` assembles `server.RepoConventionsLoader` from the forge registry
(`registeredFileFetcher("github")` / `("gitlab")` — an absent forge yields a nil fetcher and that
provider falls through), the server's GitHub repo-scope resolution
(`srv.GitHubRepoScopeResolver()`), the deployment gitlab credential scope (non-zero exactly when
the gitlab forge is registered; the E45.5 static-token provider ignores the ref), and the
accounts provider discriminator (`account.NewResolver` over the pool — nil without a database, so
every filing then falls through to override/Default, the pre-#2022 posture). The loader fetches
`.fishhawk/work-management.yaml` from the filing repo's **own** forge, resolved via
`accounts.provider`; full contract in `backend/internal/server/README.md`.

`FISHHAWKD_WORKMGMT_CONVENTIONS` (ADR-058 Phase 2, #1856) is retained as the loader's
**break-glass fallback**, no longer THE loader: `loadConventionsOverride` still reads and parses
it fail-fast at startup — an unreadable or invalid file aborts serve with a precise error naming
the path + cause — but the parsed document is now served only when the per-repo resolution falls
through (provider not found/ambiguous, unregistered forge, no credential scope, or no committed
file). The run-absent GitHub installation-resolution branch in `workitems.go` remains gated on
`provider == github_projects`, so a gitlab filing never attempts GitHub egress.

`FISHHAWKD_WORKMGMT_ALLOWED_DESTINATIONS` (flag `--workmgmt-allowed-destinations`, E44.14 /
#2090) is the administrator-controlled escape hatch for the loader's destination binding: a
repo-fetched conventions file may only name a filing destination owned by the filing repo's own
tenancy account (contract in `backend/internal/server/README.md`). The value is comma-separated
`<account-key>:<provider>:<destination-key>` entries — e.g.
`acme:github_projects:enterprise,acme:jira:FISH` — with `provider` one of `github_projects`,
`gitlab`, `jira`; empty means strict binding with no exceptions. A `gitlab` destination key is the
namespace **root** (`group`), never a project path (`group/team`) — a full-path entry is rejected
at startup naming the root entry to use, because it could never match. A **malformed value fails
startup** with an error naming the variable and the offending entry: it must never degrade to an
empty (strict) allow-list, because a typo silently reverting to strict would masquerade as the
security posture working while breaking a legitimate cross-namespace deployment. Every refusal
names the exact entry to add here.

## `installation register --project-path` (E45.26 / #2877)

`--project-path` records the GitLab `path_with_namespace` the run-creation
authorization gate binds EXACTLY. It is **required** for `--provider gitlab` and
ignored for `--provider github`, whose payload identity arrives HMAC-signed and
resolves through the installation id rather than a path.

Validation (all wrapping `account.ErrValidation`, so they exit `exitUsage`, and
all applied BEFORE any row is written):

- non-empty after trimming;
- of the form `<namespace>/<project>`, split on the **FIRST** separator only —
  GitLab groups NEST, so `acme/platform/widgets` is valid and its namespace is
  `acme`. A validator demanding exactly two segments would make every
  nested-group project unregisterable. Nesting is not a licence for empty
  components: EVERY component — the namespace, each intermediate group, and the
  terminal project — must be non-empty, so `acme//widgets`,
  `acme/platform//widgets` and `acme/widgets/` are all refused (GitLab never
  canonicalises a `path_with_namespace` carrying an empty component, so such a
  row could only ever refuse every trigger);
- its namespace segment must equal the resolved `--account-key`, and the error
  names both values.

`installation list` renders the value in a `PROJECT_PATH` column. A **gitlab**
row recording none renders `(unbound)`; a github row renders blank, because it
records no project path by design and marking it would manufacture a false
alarm. An unbound gitlab row is REFUSED by the authorization gate (audit reason
`gitlab_project_path_unbound`), so this column is how an operator enumerates
what needs re-registering after upgrading past migration `0078`. Full operator
procedure: `docs/deploy/gitlab.md`.

## Divergence question: env knobs and `precedent-tuning` (E75.5 / #3733, ADR-082)

When enabled, the server records a `precedent_divergence` entry when a captain's decision at an
allow-listed gate (a concern waive, a concern defer, or a plan **reject**) goes against clear
precedent. The pure rule is `precedent.Decide` (`backend/internal/precedent/divergence.go`); the
gate hook is `backend/internal/server/gate_divergence.go`.

**Shipped DISABLED.** With no override, `server.Config.DivergenceConfig` is nil: nothing is
detected, nothing is recorded, no response changes. The knobs (`divergenceConfigFromEnv` in
`serve.go`):

| Variable | Default | Meaning |
|---|---|---|
| `FISHHAWKD_PRECEDENT_DIVERGENCE_ENABLED` | `false` | Master switch (`strconv.ParseBool`). |
| `FISHHAWKD_PRECEDENT_DIVERGENCE_MIN_DECISIONS` | `5` | N: fewest prior HUMAN decisions that can be clear precedent (>= 1). Delegated decisions never count. |
| `FISHHAWKD_PRECEDENT_DIVERGENCE_MIN_AGREEMENT` | `0.8` | X in (0, 1]: the modal outcome's least share of that set. |
| `FISHHAWKD_PRECEDENT_DIVERGENCE_WINDOW` | `180d` | Recency window: whole days (`180d`) or a Go duration (`4320h`). |
| `FISHHAWKD_PRECEDENT_DIVERGENCE_CLASSES` | (all) | Comma-separated narrowing of the CLOSED allow-list `concern_defer,concern_waive,plan_approval`; it can never widen it. |

Every knob is parsed strictly **whether or not the feature is enabled**: an unparseable or
out-of-range value, or a class outside the allow-list, refuses daemon startup naming the
variable — a typo never silently becomes a default nobody chose. The numeric defaults are
placeholders; pick real values with the report below before enabling.

### `fishhawkd precedent-tuning`

```sh
fishhawkd precedent-tuning --repo owner/name [--db <url>] \
  [--min-decisions 3,5,8] [--min-agreement 0.7,0.8,0.9] [--window 90d,180d,365d] \
  [--classes concern_waive,concern_defer,plan_approval] [--limit 10000]
```

Replays the rule (`precedent.Replay`, `backend/internal/precedent/tuning.go`) over the
repository's recorded decision history for every cell of the cartesian (N, X, window) grid. For
each historical decision of an examined class, the precedent set is reconstructed AS OF that
decision — strictly earlier rows (by `decided_at`, then source sequence), same repository, newest
500 per comparison class, ranked top 20 through the same `precedent.Rank` the live hook uses — and
the decision's own `decided_at` and doctrine version are the `now` and version `Decide` runs
under. A concern waive and a concern defer are compared against prior decisions of BOTH classes;
plan approvals are examined only on a reject. Each candidate is evaluated as though enabled.

Rows are read through `decisionindex.Store.List` un-scoped by account (the deployment posture of
`decision-index backfill|check`), `--limit` rows per class newest first (`0` = unbounded); run
`fishhawkd decision-index backfill` first if the index is empty. Output is stdout, one line per
candidate sorted by fire rate ascending (quietest first, ties in grid order):

```
precedent-tuning repo=acme/widgets rows_read=7 candidates=4
...
min_decisions=5 min_agreement=0.80 window=30d examined=7 fired=1 fire_rate=0.1429 below_min_decisions=5 outside_window=0 doctrine_version_mismatch=0 below_min_agreement=0 agreed_with_precedent=1
```

`examined` counts the decisions the candidate could have fired on; the five trailing counts are
the per-reason breakdown of the ones it did not (the first unmet condition, in `Decide`'s order:
N, window, doctrine version, agreement — or it agreed with precedent).

**Fails closed** (non-zero exit, named message on stderr, no report): a missing or blank `--repo`;
an unparseable, empty-element or out-of-range threshold; an empty list (`empty grid`); a class
outside the allow-list; a negative `--limit`; no `--db`/`FISHHAWKD_DATABASE_URL`; a read failure;
and **zero rows read** — a typo'd repository or an un-backfilled index would otherwise print an
all-zero report that reads as "never fires".

Until E71.2 / #3242 lands, an index row's doctrine version is `runs.workflow_sha`, so any workflow
spec edit resets precedent; the `doctrine_version_mismatch` column shows what that costs.

## `approver-members`: the `approvals.members` dry-run and impact inventory (#4116)

`approvals.members` is enforced as an exact-match approver allow-list at approval-row gates, and at
merge-settled review gates against forge identities when the PR merges (#4132) (contract:
`backend/internal/server/README.md` § "`approvals.members` enforcement (#4116)"). This
command answers "who would that refuse?" BEFORE the enforcement ships or a members list changes,
and is the impact inventory the AGENTS.md auth-change checklist asks for.

```sh
fishhawkd approver-members --spec <path> [--db <url>] [--window 30d | --since <RFC3339>] \
  [--repo owner/name] [--forge github|gitlab]
```

It parses `--spec` with `spec.ParseBytes` (v2 `defaults`/`extends` resolved, like the gate's
cached-spec read), collects every approval gate with a NON-EMPTY `approvals.members` (an empty or
absent list restricts nobody — with none, it says so and exits 0 without reading the database), and
reads one aggregate over `audit_entries` ⋈ `runs`: `approval_submitted` rows with
`payload.decision = approve` and `ts >=` the lower bound, optionally for one `--repo`. Each gate is
marked `enforced_at=merge` when it sits on a review stage declaring a `pull_request` input (it
settles on PR merge, `stageSettlesOnMerge`), else `enforced_at=approval_row`. Each row's
**principal** is the recorded `on_behalf_of` for a delegated row (the real operator, or the seated
captain for an agent-kind delegation), else the actor subject. Every human principal is evaluated
against EVERY `enforced_at=approval_row` members gate through the same `identity.SubjectListed` the
gate runs (an `approval_submitted` principal can never reach a merge-settled gate), with a plain
(unqualified) member qualified by `--forge` (default `github`) — so the inventory is an upper bound
when gates carry different lists, since it does not join a row to the gate it was recorded at.

**Credential leg (#4633; ADR-123, #4750, RATIFIED 2026-10-27).** The gate also refuses a
LISTED principal whose presenting credential is not forge-verified (`identity.ForgeVerifiedCredential`:
`session`, `oauth`, `oauth_as`; `backend/internal/server/README.md` § "`approvals.members`
enforcement"), so the aggregate also groups by the payload's `auth_method` and the
`predicate_snapshot.members_credential`. A group's credential kind (`credentialKind`) is the
recorded `members_credential` when present, else derived from `auth_method` by
`identity.AuthMethodCredentialKind`, the mapping the gate shares (`oauth` → `oauth`,
`static` → `static`, empty → `unrecorded`, other → `unknown`). Only **credential-bound** rows are
evaluated (`credentialBound`: the principal is the row's own actor subject, or the actor is the
synthetic `operator-agent/delegated` subject of a delegated human-kind approval); an agent-kind
delegation recorded on behalf of the seated captain is not. A credential-bound row on a refused
kind counts toward `credential_refused`, and an `unrecorded` one toward `credential_unrecorded` —
**never** a refusal, because the audit row records no `auth_method` for a browser session, an
authorization-server token or a legacy row, so history cannot decide the kind. Both are tallied
only for a principal some `enforced_at=approval_row` members gate LISTS (an unlisted principal is
refused on the subject first, and a merge-settled gate never sees an approval credential), so a
spec whose members gates are all merge-settled reports zero credential impact. A principal with
`credential_refused > 0` is `verdict=refused` and counts toward `refused=` and the exit code.

**Window.** `--window` (default `30d`; whole days or a Go duration, via `precedent.ParseWindow`)
bounds at `now - window`. `--since <RFC3339>` passes the parsed instant to the query VERBATIM (no
now-relative arithmetic). The two are **mutually exclusive**: passing both explicitly is a usage
error (exclusivity is read from `flag.FlagSet.Visit`, so the `--window` default alone never
conflicts with `--since`).

**Output** (stdout): a header naming the effective lower bound and each members gate as
`gate <wf>/<stage> members=[...] enforced_at=<approval_row|merge>`; three `note:` lines —
`enforced_at=merge` gates (`resolveReviewStageOnMerge`) are members-checked when the PR merges,
against the forge-read merger and (GitHub) the latest-APPROVED reviewers, which are not
`approval_submitted` rows, so the principal verdicts do not evaluate those gates and a refused merge
is a `merge_settle_members_refused` audit row (#4132); every principal is evaluated against every
approval-row members gate; and the RLS caveat (`audit_entries` is FORCE row-level secured and the command sets no
`app.account_id`, so a role that is neither superuser nor `BYPASSRLS` sees only account-unscoped
rows — a short inventory may be incomplete); then one line per principal and a summary:

```
principal=alice@local approvals=285 verdict=refused refusing_gates=feature_change/plan,... credential_refused=0 credential_unrecorded=0
principal=github:alice approvals=4 verdict=admitted refusing_gates=- credential_refused=0 credential_unrecorded=1
principal=github:bob approvals=2 verdict=refused refusing_gates=- credential_refused=2 credential_unrecorded=0
principal=operator-agent/driver approvals=3 verdict=agent_never_counted refusing_gates=... credential_refused=0 credential_unrecorded=0
impact: refused=2 principals=3 approvals=291 refused_approvals=287 agent_rows_now_refused=3 credential_refused_approvals=2 credential_unrecorded_approvals=1
```

The `credential_*` fields are appended after the pre-#4633 fields, which keep their order.

`refused` / `principals` / `approvals` / `refused_approvals` count HUMAN principals and their
approve rows. An agent-kind or empty principal (the operator-agent token family, or a delegated
row whose seat was vacant) is reported `agent_never_counted`: the unconditional #1709 agent floor
means it never advances a gate, so it is never an impact. Its rows are still summed into
`agent_rows_now_refused` — a NON-delegated agent-kind submission on a members gate is now refused
`403` where it was previously recorded but never counted — and kept OUT of `refused=` and the exit
code.

**Exit codes.** `0` — no human principal would be refused (or no members gate exists); `1` — at
least one would be refused (on the subject or the credential leg), or the database read failed (stderr names it, no `impact:` line); `2` —
usage: missing `--spec`, an unreadable or invalid spec, a bad `--window`, an unparseable `--since`,
`--window` and `--since` together, a `--forge` outside `github|gitlab`, a stray argument, or no
`--db`/`FISHHAWKD_DATABASE_URL`. A usage error never touches the database.

**The auth-checklist impact inventory for #4116.** The no-wedge check counts only approvals
recorded AFTER the operator's forge-identity switch (`fishhawk token login` replacing the static
`FISHHAWK_API_TOKEN`, then `/mcp`); the last static-subject approval was 2026-10-08T16:55:08Z:

```sh
fishhawkd approver-members --spec .fishhawk/workflows.yaml --db $FISHHAWKD_DATABASE_URL --since 2026-10-08T16:56:00Z
```

Safe to ship only when that exits `0`. The 30-day run
(`fishhawkd approver-members --spec .fishhawk/workflows.yaml --db $FISHHAWKD_DATABASE_URL --window 30d`)
is EXPECTED to exit `1` refusing the pre-switch `brett@local-mcp` approvals: that refusal is the
correct pre-switch result, never something to "fix" by widening `members`, special-casing a
subject, or skipping the check.

## `repo backfill` offline repository identity preview and apply (#5327)

`fishhawkd repo backfill --help` prints usage to stderr without a database or
credentials. `fishhawkd repo backfill` previews all NULL repository links across
tenants. The default and `--apply=false` write nothing. Only `--apply` can bind
rows. **Apply requires an offline maintenance window with quiescent writers**
from inventory through commit. The command stops no services and runs no
migrations.

Use schema 0133 or later and an already authorized offline connection with
superuser or BYPASSRLS and the necessary table privileges. Prefer
`FISHHAWKD_DATABASE_URL` to putting a connection string in process arguments.
`--db <url>` overrides it. Protect the report as cross-tenant data.

| Forge | Environment |
|---|---|
| GitHub | Set both `FISHHAWKD_GITHUB_APP_ID` (positive integer) and `FISHHAWKD_GITHUB_APP_PRIVATE_KEY_FILE` (RSA PEM). `FISHHAWKD_GITHUB_API_URL` defaults to `https://api.github.com`. |
| GitLab | Set both `FISHHAWKD_GITLAB_BASE_URL` and `FISHHAWKD_GITLAB_TOKEN`. A visible project still needs a matching registered project path. |
| Installation overrides | `FISHHAWKD_GITHUB_INSTALLATION_HOST_ALLOWLIST` and `FISHHAWKD_GITLAB_INSTALLATION_HOST_ALLOWLIST` independently restrict HTTPS overrides by comma-separated exact host or leading-dot suffix. An empty list adds no host restriction. |

Supply either or both complete pairs. There is no token flag. With neither
pair, preview warns and inventories only. An incomplete pair or malformed
deployment configuration blocks collection and writes. A safe inventory still
lists each key with its refusal. API-specific residency hosts such as
`api.<slug>.ghe.com` remain unresolved pending #5328/#5329.

Stdout shows the mode, totals for all 19 tables and one result per typed key.
Excluded rows lack repository text and count within unresolved. Planned and
committed links identify provider, host, forge ID and local UUID when known.
Unresolved reasons include missing parents, incomplete evidence, invisible
names, ambiguous identities, ownership conflicts, name reuse and rows older
than the repository. Late or absent keys are reported separately. Diagnostics
go to stderr. A failed initial inventory emits no partial counts.

The command bounds database and forge work to 30 minutes. After collection,
a nonempty apply locks accounts and installations in SHARE mode and both
identity tables in SHARE ROW EXCLUSIVE mode, with a five-second lock timeout.
It rechecks the snapshot and locks parents before binding. Drift, a skipped
update or a conflict rolls back the batch. On `changed since read`, repeat
the preview with writers quiescent. Inspect persisted links on uncertain
commit or readback.

| Exit | Meaning |
|---|---|
| 0 | Help or completed inventory, preview or apply, including ordinary unresolved rows. |
| 1 | Configuration, database, source (including truncation), apply, readback or output failure. Apply without credentials is refused. Independent keys can commit despite a source failure. |
| 2 | Usage error, including a missing database, unknown verb, bad flags or extra arguments. |

If stdout fails, stderr reports the apply and commit status, including
uncertainty. Never repeat a committed apply to recover lost output.

The [inventory and proof rules](../../internal/repoidentity/README.md) follow
ADR-057 and ADR-105. Links confer no authority and preserve text and partitions.
Proven same-account moves can supply historical links. Observation times,
including zero-width redirected aliases, establish no prior validity window.
Before reader activation, #5329 must address scoped reads and policies, #5330
must address historical interpretation, and D5 suspension and reconciliation
remain mandatory.

For rollback, stop invoking the command and revert to the preceding text-only
binary. Retain the additive schema, links and history. Never run a production
down migration or clear links automatically. Incorrect mappings require an
operator-reviewed forward repair preserving partitions and history.

## `reconcile-orphan-children`: backfill decomposition children orphaned before the cancel cascade (#4186)

```sh
fishhawkd reconcile-orphan-children [--db <url>] [--apply]
```

Lists every NON-terminal (`pending`/`running`) decomposition child whose parent is `cancelled` or `succeeded` — the rows the pre-#4186 parent cancel left behind — one line each (`child`, `child_state`, `parent`, `parent_state`, `implement_state`, `live`). A `failed` parent is deliberately excluded: `ReviveRun` can re-admit it, and its children are then wanted again. Scans every tenant (no account filter), like the other host-admin subcommands. `--db` falls back to `FISHHAWKD_DATABASE_URL`.

- **Dry run is the default** and writes nothing: it ends with `dry-run: N orphan(s); re-run with --apply to cancel them`.
- **`--apply`** cancels each orphan through the run state machine and appends one system-actor `decomposition_child_cancelled` row on the child's chain (`reason: parent_terminal`, `cancel_source: orphan_backfill`), deduped per parent, then prints a per-child outcome and `applied: N orphan(s): cancelled=… skipped_terminal=… failed=…`. A second `--apply` finds 0.
- **Exit codes:** `0` success (including the dry run), `1` a connect or scan failure, or any child that failed to cancel or whose row failed to append, `2` a usage error.
- **Parent stages settle on the next sweeper tick.** The child-completion sweeper never reads the parent run state, so once `--apply` makes every child of a cancelled parent terminal, the first sweeper tick after it settles each affected parent's `awaiting_children` implement stage `failed`-C with one `children_settled` row (its `Advance` no-ops on the cancelled run). See `backend/internal/childcompletion/README.md`.

Core: `backend/internal/childcancel` (`FindOrphans` + `Reconcile`). Tests: `reconcile_children_test.go` (`TestReconcileOrphanChildren_DryRunThenApply` end to end over pgtest).

## `sweep-stale-runs`: reconcile stale non-terminal top-level runs (#4185)

```sh
fishhawkd sweep-stale-runs [--db <url>] [--days 14] [--apply] [--cancel-unobserved-pr]
```

Classifies every `pending`/`running` run with NO decomposition parent whose last activity — max(`run.updated_at`, every `stage.updated_at`, the newest audit entry), over the run and every decomposition child it has — is older than `--days` (default 14), and prints one line per candidate: `run=<id> state=<s> class=<c> action=<a> target=<t|-> last_activity=<RFC3339> stages=<type:state,...> pr=<merged|closed|opened|none> [pr_url=<url>]`. Classes, first match wins: `fresh` and `live_runner` (skipped), `stages_settled` (reconciled to the run's `completeRun` target), `merged` (delegated: a `remedy: fishhawk_reconcile_merge / POST /v0/runs/<id>/reconcile-merge` line, no transition), `pr_closed` (cancelled), `pr_unobserved` (skipped with a remedy line unless `--cancel-unobserved-pr`), `abandoned` (cancelled). Scans every tenant. `--db` falls back to `FISHHAWKD_DATABASE_URL`. Contract, precedence and payload: `backend/internal/stalesweep/README.md`.

- **Operator order.** Run `fishhawkd reconcile-orphan-children --apply` FIRST (decomposition children are out of this sweep's scope), then `sweep-stale-runs` (dry run, read it, then `--apply`). Re-run until it reports `re-run with --apply to transition 0`.
- **Dry run is the default** and writes nothing: it ends with `dry-run: N candidate(s): fresh=… live_runner=… stages_settled=… merged=… pr_closed=… pr_unobserved=… abandoned=…; re-run with --apply to transition M`.
- **`--apply`** transitions each eligible run through the run state machine (`pending → succeeded` walks via `running`); a cancelled run also gets its non-terminal stages CAS-cancelled and its decomposition children cascaded (`cancel_source: stale_sweep`). Each transitioned run gets ONE system-actor `stale_run_swept` row, deduped per run. It prints `applied run=<id> class=… outcome=… from=… to=… path=… stages_cancelled=N children_cancelled=N [error=…]` per run and an `applied: N run(s): transitioned=… skipped_terminal=… skipped_changed=… failed=… errors=…` summary. A second `--apply` transitions 0.
- **Live-runner probe; `--apply` fails closed.** The sweep shells `ps -axww -o pid=,args=` and skips any run a live `fishhawk-runner … --run-id <uuid>` process carries, or whose decomposition child one carries. If `ps` is unavailable (the distroless fishhawkd image has none) or a live runner carries no attributable `--run-id` (including the single-token `--run-id=<id>` form), a dry run prints a `runner-probe:` warning and `--apply` exits 1 BEFORE any write. Run it from the host that runs the runners, with database access.
- **Role.** `runs` and `audit_entries` are FORCE row-level secured (migration 0057) and the command sets no `app.account_id`: run it as a superuser or `BYPASSRLS` role, or it silently under-sweeps runs and misses audit evidence (which can misclassify a run as `abandoned`).
- **Exit codes:** `0` success (including the dry run; delegated and skipped runs never fail it), `1` a connect or scan failure, an `--apply` refusal (probe failure / unattributed runner), or any run that failed to transition or transitioned with a cascade/append error, `2` a usage error (including `--days` < 1).

Core: `backend/internal/stalesweep` (`Find` + `Apply`). Tests: `sweep_stale_runs_test.go` (`TestSweepStaleRuns_DryRunThenApply` end to end over pgtest).

## Auto-start runner kind: `serve --auto-start-runner-kind` (#4525)

One deployment-level setting for the two paths that start runs without an operator verb: the GitHub webhook intake (a labeled issue or a `/fishhawk run` comment) and the campaign driver (`--enable-campaign-driver`). `--auto-start-runner-kind` (`FISHHAWKD_AUTO_START_RUNNER_KIND`, default `github_actions`) accepts exactly `github_actions` and `local`. Any other value, including `gitlab_ci` (the GitHub intake cannot fire a GitLab pipeline; the GitLab intake mints its own kind), fails startup with `invalid --auto-start-runner-kind` before anything dials a database. `--scheduler-runner-kind` is separate and unchanged.

- **Webhook intake.** `runServe` sets `webhook.Dispatcher.RunnerKind` from the flag. With `local` the minted run fires no `fishhawk.yml` `workflow_dispatch` and its first stage parks at `awaiting_host_dispatch` (`backend/internal/webhook/README.md` § "Auto-start runner kind").
- **Campaign driver.** `campaignRunStarter` resolves each campaign through `server.ResolveCampaignAutoStart`: the campaign's recorded `runner_kind` wins (a recorded `gitlab_ci` included, as `handleStartCampaignItemRun` accepts it), else the flag. A `github_actions` resolution maps to an EMPTY `RunnerKind` and no `WorkingDir`, so the default deployment's start params are byte-identical to before. A `local` resolution passes `RunnerKind: local` and the campaign's absolute `working_dir`. A refused resolution (a `local` campaign with no or a relative `working_dir`, or an invalid recorded kind) returns a `*campaigndriver.StartRefusal` before any forge call, and the driver records `campaign_auto_start_refused` (`backend/internal/campaigndriver/README.md`). Since #5266 `campaignRunStarter` also implements the driver's optional `campaigndriver.RunCanceller` seam, cancelling an abandoned minted run through `server.Server.CancelCampaignRun` (a transition to cancelled, never a delete; `var _ campaigndriver.RunCanceller = campaignRunStarter{}` pins it), and maps a `*server.RunStartIncompleteError` (the run row committed, its stages did not) onto `*campaigndriver.StartIncompleteError{RunID, Err}`, so the driver can cancel an incomplete run whose server type it cannot see. Every driver-started run is stamped `AutoDispatch`; the operator item start is marked only by its own `auto_dispatch: true`.
- **Status block.** `campaignDriverStartDecision` is computed once before `newServer`; `server.Config.CampaignAutoStartRunnerKind` is set to the flag value only when the driver starts (`campaignAutoStartStatusKind`), so `GET /v0/campaigns/{id}/status` reports `auto_start_refusal` only on a deployment whose driver evaluates campaigns. The same decision gates the ticker start. The field has a second reader (#5266): `server.campaignDriverRuns`, which opens a new campaign `running` at `POST /v0/campaigns` so the driver starts its eligible items on the next tick.
- **Startup line.** `campaign driver started` carries `auto_start_runner_kind`.
- **Local stack.** `scripts/dev` passes `--auto-start-runner-kind local` (opt-out `FISHHAWK_DEV_AUTO_START_LOCAL=0`; `scripts/README.md`).

Tests: `serve_test.go` `TestValidateAutoStartRunnerKind`, `TestRunServe_AutoStartRunnerKindFailsStartup`, `TestCampaignRunStarter_AutoStartKind`, `TestCampaignAutoStartStatusKind`, `TestServeGo_AutoStartRunnerKindWiring` (the parsed `runServe` body wires the flag into the dispatcher, the driver and the status config), `TestCampaignDriver_AutoStartLocal_EndToEnd` (flag -> driver tick -> claim -> `server.StartRunForCampaignIssue` -> claimed link -> minted run, over hand-written stores with in-memory claims and an httptest GitHub), `TestCampaignRunStarter_CancelCampaignRun_CancelsThroughServer` and `TestCampaignRunStarter_StartIncomplete_MapsToDriverType`.

## Stall watch: `serve --enable-stall-watch` (#5497)

A page-only ticker. It pages the operator when a failed stage, or a dispatchable decomposition child, has seen no operator or driver act past the threshold, or when a merge dispatch has occupied its base past the ADR-112 merge-queue approval wait (ADR-152 D2; that bound is `--merge-queue-approval-wait`, not `--stall-watch-threshold`), and it never retries, revives, merges or dispatches. The merge-base page exists only with this flag set. `--enable-stall-watch` (`FISHHAWKD_ENABLE_STALL_WATCH`, default off), `--stall-watch-threshold` (default 30m), `--stall-watch-interval` (default 5m) and `--stall-watch-lookback` (default 168h, the failed-run scan window). With the watch enabled, a non-positive threshold or interval, or a lookback below the threshold, refuses to boot (`stall watch config pre-check refused startup`). With no run or audit repository it warns and starts no ticker. Contract and residuals: `backend/internal/stallwatch/README.md`. Tests: `TestServeRegistersStallWatchFlags`, `TestServe_StallWatchDegenerateConfigRefusesToBoot` and `TestStallWatchConfigError` in `serve_test.go`.

## Default host implement limit: `serve --default-host-implement-limit` (ADR-154 D2 / #5744)

`--default-host-implement-limit` (`FISHHAWKD_DEFAULT_HOST_IMPLEMENT_LIMIT`, an integer `1..64`, unset by default) is the host-owned fallback for `local-implement:<host>`: the host value when no fresh host-dispatcher heartbeat for the run's exact account and the marker's label declares a valid `host_implement_limit`. It covers no heartbeat repository, no row, a stale row, a dropped declaration, a fresh row that omits the field and a heartbeat read error. The order is: (a) the fresh declared `host_implement_limit`, then (b) this value, then (c) the workflow's spec value (`{limit: N}`, else the built-in 1).

- **It only caps.** The group is `min(spec value, host value)`; a host value above the spec value never raises it. With neither host value the spec value governs, as before.
- **Read current.** The marker reads it at every request, including a queued waiter's re-POST, whichever spec the run pinned: a waiter queued at spec 3 is capped at 2 at its next evaluation once the running fishhawkd carries `2`. Holders admitted earlier keep holding until they release. It does not lift a waiter pinned at a lower spec value: that is ADR-154's undecided per-repository ceiling.
- **Start-up.** A set value outside `1..64`, `0`, or a non-integer **refuses startup** naming the flag, the variable, the value and the range, resolved before any database dial (`invalid --default-host-implement-limit`); unset sets no host fallback. The value is read once at start-up and is not hot-reloaded: restart fishhawkd to apply a change.
- **Deployment order.** Set it before upgrading the dispatcher. Remove it before reverting fishhawkd: an older fishhawkd refuses the unknown `--default-host-implement-limit` flag at parse, while the environment-variable form is simply ignored by an older binary.
- **Reporting.** `GET /v0/host-dispatchers/{host}/capacity` keeps `host_implement_limit` as the DECLARED value only. The trailing `kind: implement` entry reports the host ceiling and source (`declaration` or `fishhawkd_default`, #5746). With neither, `implement_ceiling_configured` is false and the entry is absent. Stale values and drop reasons explain fallback. Each stage reports its own effective limit and source.

`scripts/dev up` does not derive it from `FISHHAWK_HOST_IMPLEMENT_LIMIT`; set `FISHHAWKD_DEFAULT_HOST_IMPLEMENT_LIMIT` in `.env` (sourced by `up`) to reach fishhawkd. Tests: `TestResolveDefaultHostImplementLimit`, `TestServe_InvalidDefaultHostImplementLimitRefusesStart` and `TestServe_ValidDefaultHostImplementLimitBoots` in `serve_test.go`; the ladder in `TestHostImplementDefault_*` and `TestResolveHostLimits_ImplementDefault` (`backend/internal/server/host_capacity_declaration_test.go`).

## Watch all-stop expiry bound: `serve --watch-all-stop-max-expiry` (ADR-151 D5 / #6185)

`--watch-all-stop-max-expiry` (`FISHHAWKD_WATCH_ALL_STOP_MAX_EXPIRY`, a Go duration, default `24h` = `allstop.DefaultWatchMaxExpiry`) bounds how far ahead an officer-of-the-watch seat holding `all_stop` may set a repository all stop's `expires_at`. It sets `server.Config.WatchAllStopMaxExpiry`; the serving contract is in `backend/internal/allstop/README.md` and `docs/api/v0.md` § "Repository all stop".

- **Refused, never clamped (Captain D23 A).** A watch engage with no `expires_at` is `400 watch_all_stop_expiry_required`; one beyond the bound is `400 watch_all_stop_expiry_too_far`. Each message and `details.setting` name both the variable and the flag, and `details` carries `max_expiry` and `latest_expires_at`. Exactly the bound is admitted. A human engage is not bounded by it.
- **Start-up.** An unparseable or non-positive value **refuses startup** before any database dial (`invalid watch all-stop max expiry`), naming the flag, the variable and the value; there is no fallback to the default. An explicitly empty `FISHHAWKD_WATCH_ALL_STOP_MAX_EXPIRY` is treated as unset (the `envOr` convention), so the default applies. The flag beats the variable. Read once at start-up; restart fishhawkd to apply a change.
- **Seam.** `server.RegisterWatchAllStopMaxExpiry` / `Resolve` / `Apply` (`backend/internal/server/watch_all_stop_bound_flag.go`); `serve.go` calls exactly those three and does no parsing of its own.
- **Rollout (#6186).** Starting the page worker does not enable a pending grant. Upgrade and verify every API replica, including the audit read protections, before attaching a seat with `all_stop`. Inventory existing grants and prevent their use during mixed versions. Enable use only once the three REST entries and `fishhawk_all_stop` are live together.
- **Revert.** An older fishhawkd refuses the unknown flag at parse; the variable form is ignored. Remove the flag before reverting.

Tests: `TestServe_WatchAllStopMaxExpiryStartup` and the supplementary source pin `TestServeGo_WiresWatchAllStopMaxExpiry` in `serve_test.go`; the flag/env to HTTP answer chain in `TestWatchAllStopBound_FlagOrEnvChangesHTTPAnswer` and `TestWatchAllStopBound_ResolveRefusals` (`backend/internal/server/watch_all_stop_bound_flag_test.go`).

### Watch all-stop startup and waiting (#6186)

At startup `serve` warns once when `Config.CharterLeases` is nil. The charter-lease check is inactive and watch release proceeds without that check. This is temporary while there is no lease storage. Before ADR-101 lease activation or reactivation ships, require an authoritative reader on every replica, retire incompatible replicas and fail closed if the reader is absent. Publication must take `allstop.LockRecord` before writing and hold it through commit. A configured release needs a fresh, complete READ COMMITTED view after acquiring the locks. For the exact repository, an account stop checks that account and the untenanted partition. A stop without an account checks every partition. An active lease refuses watch release with 403 `watch_all_stop_release_charter_lease`. An unverifiable view returns 503 `charter_lease_unverifiable`.

Take the captain fence when required, then the watch seat gate and row when needed, the repository ordering key when applicable, the exclusive record key for the target partition and finally the global audit chain partition lock. Hold through outer commit or rollback. Watch release takes no captain lock.

Only watch release and future lease activation or reactivation take the ordering key for the exact repository, shared for an account and exclusive for NULL. Human acts, watch engagement and page writes skip this level. No tenanted act needs the NULL record key. Watch acts, pages and lease writers retry the record without queuing. A human waits only for the current holder and earlier human acts on that partition's record. A waiting NULL human does not delay a different account's watch release or seat retirement.

The new **15 s** acquisition allowance covers all required record keys together for human and watch acts. Pool checkout, prechecks, subsequent work and rollback are outside that allowance. A human lock timeout returns the existing 503 and writes nothing. Repeat that act. Every other 503 leaves the outcome unconfirmed (#6631).

Watch acts have **23 s** from handler entry including prechecks, seat waits and commit. Watch acts, pages and future lease writers may hold the record for **12 s** including outer commit or rollback and cleanup. The lock wait and **10 s** audience scan end earlier if needed. Earlier caller deadlines apply. The two savepoint rollbacks share **5 s** beyond the act deadline within the hold. Refusal append, post-commit queue resume and status read each get 1 s. A failed status read returns 503. The budgets fit the tool HTTP client's **30 s** timeout. These limits do not guarantee end-to-end response time. A timeout during commit or a lost connection can hide a committed act. Read all-stop status first, then decide whether to repeat.

### Captain page replay

At boot and every **60 s**, a single worker per replica reads run-less engagements, releases and page history across accounts from sequence zero, in pages of **500** until a short page. It runs independently of the per-run notice sweep. Missing page store, sequence reader or crew mailbox produces a warning and prevents startup of this worker. All discovery reads share a **30 s** limit. A timeout or read failure (including enforced row-level security, #6191) logs one WARN with elapsed time and rows scanned, resets the slow streak and ends the pass without sending. The next pass starts from zero. Shutdown cancels the sweep and drains it with detached reports and nested captain pages.

Every watch engagement owes a captain report, even with no recipients or after seat retirement. An expired stop still blocks admission. The captain gets a second report if the stop is still engaged at the first expiry claim. Release cancels only an unclaimed expiry. Reports can therefore arrive after release. Check current status before acting. A sent outcome means a durable crew escalation. Push delivery is separate. If a send commits and its outcome is lost, another attempt can repeat the report. Match duplicates by `all-stop:<engage sequence>:<kind>`. Account-bound readers cannot read an untenanted crew message (#6635).

Execution starts after discovery. Each pass reserves 100 attempts for fresh work and 100 for due retries, sharing unused slots. The 200 limit includes lost claims. After **45 s** only the first attempt in either class may still start. Transient failures retry with backoff capped at 30 minutes. Pre-claim failures are parked in memory until due or superseded. Unfinished work remains discoverable on restart.

Each discovery logs elapsed time and rows scanned. The third consecutive discovery taking **at least 15 s** emits one WARN for that streak. A full execution budget leaves 15 s per interval for discovery. Revisit full replay at that threshold, on slipping ticks or if database or memory pressure impairs service. A durable inventory and safe replay point would need to cover open stops, unpaid claims and late commits below a cursor. A high-water sequence alone loses work.

Startup and cost checks live in `TestServeGo_StartsWatchAllStopPageSweep`, `TestServe_CharterLeaseWarning`, `TestWatchPageSweep_StartInterval` and `TestWatchPageSweep_Cost`.

## Spec-declared acceptance provisioner entitlement: `serve --acceptance-spec-provisioner-repos` (ADR-160 D3 / #5989)

`--acceptance-spec-provisioner-repos` (`FISHHAWKD_ACCEPTANCE_SPEC_PROVISIONER_REPOS`, unset by default) lists the `owner/name` repositories whose acceptance stages may run a spec-declared provisioner (`target.provision`). It sets `server.Config.AcceptanceSpecProvisionerRepos`; the serving and refusal contract is in `backend/internal/server/docs/acceptance.md` § "Spec-declared acceptance provisioner serving".

- **Format.** Comma-separated `owner/name` entries, parsed by the same `parseSchedulerRepos` as `--scheduler-repos`: entries are trimmed, empties and exact duplicates dropped. A malformed entry (`not-a-repo`, `a/b/c`, an empty owner or name) **fails startup** with `invalid --acceptance-spec-provisioner-repos` before anything dials a database.
- **Matching.** An entry matches the RUN RECORD's repository under case folding (`strings.EqualFold`), never spec text, runner input or request data. There is no wildcard, and unset or empty entitles no repository: every `target.provision` acceptance stage is then refused `409 acceptance_provisioner_not_enabled` on the signed prompt fetch and fails category C.
- **Supply is separate.** Each runner host has its own switch, `FISHHAWK_RUNNER_SPEC_PROVISIONERS` (#5990): only at the exact value `1` does the runner advertise the `spec-provisioner` capability token and execute a served block. A runner without the token is refused `409 spec_provisioner_capability_missing` first, whatever this list says. Runner contract: `runner/README.md` § "Spec-declared provisioner".
- **Read once.** The value is read at start-up and not hot-reloaded: restart fishhawkd to apply a change.
- **Residual (ADR-160 D3).** On the local stack the value lives in the launch configuration (`.env`), which any process running as the same OS user can read and edit; the entitlement is an operator-intent switch, not a boundary against that user.

Tests: `TestRunServe_AcceptanceSpecProvisionerReposFailStartup` and `TestServe_AcceptanceSpecProvisionerReposReachConfig` in `serve_test.go`.

## Ops monitor: `serve --enable-ops-monitor` and `ops-probe` (E85.1 / #4142)

Host and process health probes: data-volume free space, sampled GOCACHE size, 1-minute load vs cores, Docker reachability, Postgres reachability (both with an EIO indicator), `fishhawk-runner` processes whose stage or run is terminal, (E85.2 / #4146) the `amendment_window` and `amendment_terminal` probes: pending scope amendments whose decision window is closing or whose stage is terminal, and (E85.11 / #4330) the host-health `memory` and `workload_containers` probes plus load attribution (`host_load_io_wait`). Probe semantics, the fail-safe sweep, the quiet-window dedup and its residuals, the hysteresis latches, the `ops_monitor_alert` trigger row and the comment surface: `backend/internal/opsmonitor/README.md`; the host readers: `backend/internal/hosthealth/README.md`. Wiring: `ops_monitor.go`.

**Serve flags.** `--enable-ops-monitor` (`FISHHAWKD_ENABLE_OPS_MONITOR`, default off) starts the ticker on its own goroutine after the server is constructed; a panic in it is recovered into a WARN, and nothing it does logs at ERROR, so it can never block or crash startup. The shared flags below are validated only when the monitor is enabled, before anything dials a database; an invalid value then fails startup with `invalid ops monitor configuration` (exit 1). Each has a `FISHHAWKD_OPS_MONITOR_*` env fallback (an unparseable env value falls back to the default, like every other `envOr*` knob).

| Flag | Env | Default | Meaning |
|---|---|---|---|
| `--ops-monitor-interval` | `FISHHAWKD_OPS_MONITOR_INTERVAL` | `5m` | sweep interval; > 0 |
| `--ops-monitor-deployment` | `FISHHAWKD_OPS_MONITOR_DEPLOYMENT` | `auto` | `auto\|local\|kubernetes\|remote`; `auto` = `kubernetes` when `KUBERNETES_SERVICE_HOST` is set, else `local`. Under `kubernetes`/`remote` the host-local probes (disk, gocache, load, docker, runners, memory, workload_containers) report `not_applicable` without running; postgres and the two amendment probes run everywhere. Pass `remote` on a non-k8s host that does not share the runners' host |
| `--ops-monitor-quiet-window` | `FISHHAWKD_OPS_MONITOR_QUIET_WINDOW` | `1h` | one audit row + one comment per failing condition+subject per window; > 0 |
| `--ops-monitor-disk-path` | `FISHHAWKD_OPS_MONITOR_DISK_PATH` | home directory | a path on the data volume; empty reads `unknown` |
| `--ops-monitor-disk-min-free-gb` | `FISHHAWKD_OPS_MONITOR_DISK_MIN_FREE_GB` | `20` | free-space floor (GiB); > 0 |
| `--ops-monitor-gocache-dir` | `FISHHAWKD_OPS_MONITOR_GOCACHE_DIR` | empty | cache root; empty resolves `go env GOCACHE` lazily at each probe, never at startup (empty/`off`/error → `unknown`) |
| `--ops-monitor-gocache-max-gb` | `FISHHAWKD_OPS_MONITOR_GOCACHE_MAX_GB` | `50` | sampled-estimate ceiling (GiB), matching `FISHHAWK_GOCACHE_MAX_GB`; > 0 |
| `--ops-monitor-load-factor` | `FISHHAWKD_OPS_MONITOR_LOAD_FACTOR` | `4.0` | fails above factor × cores, matching the runner's `hostload` default; > 0 |
| `--ops-monitor-notify-issue` | `FISHHAWKD_OPS_MONITOR_NOTIFY_ISSUE` | empty | `owner/name#N`; empty = audit-only. Posted through the GitHub App client; with no App configured it WARNs and runs audit-only |
| `--ops-monitor-amendment-window` | `FISHHAWKD_OPS_MONITOR_AMENDMENT_WINDOW` | `15m` | scope-amendment decision window; mirrors the implement agent's decision wait-poll (`server.AmendmentPollWindowSeconds`, pinned equal by `TestOpsMonitorAmendmentWindowDefaultMatchesPollWindow`); > 0 |
| `--ops-monitor-amendment-warn-lead` | `FISHHAWKD_OPS_MONITOR_AMENDMENT_WARN_LEAD` | `10m` | `amendment_window` fires once a pending amendment's age exceeds window − lead; `0` = no lead (fires only past the window, never the default); ≥ 0 and < window. Recommended default, not an issue-stated number |
| `--ops-monitor-amendment-lookback` | `FISHHAWKD_OPS_MONITOR_AMENDMENT_LOOKBACK` | `168h` | only pending amendments requested within it are scanned, bounding the pending rows the #4127 lapse step leaves pending (failed-stage rows and any it missed); > window. Recommended default, not an issue-stated number |
| `--ops-monitor-swap-enter-pct` | `FISHHAWKD_OPS_MONITOR_SWAP_ENTER_PCT` | `0` (= 90) | `memory`: used-swap percent of swap total that trips `host_memory_pressure`; `0` or in (0,100), above the exit |
| `--ops-monitor-swap-exit-pct` | `FISHHAWKD_OPS_MONITOR_SWAP_EXIT_PCT` | `0` (= 70) | `memory`: used-swap percent below which a tripped swap signal clears (hysteresis); `0` or in (0,100), below the enter |
| `--ops-monitor-mem-available-min-pct` | `FISHHAWKD_OPS_MONITOR_MEM_AVAILABLE_MIN_PCT` | `0` (= 5) | `memory`: available-memory percent of RAM at or below which it trips (LOW-water); the band scales with it (clears above 2×, critical at 0.4×); `0` or in (0,50) |
| `--ops-monitor-critical-swap-pct` | `FISHHAWKD_OPS_MONITOR_CRITICAL_SWAP_PCT` | `0` (= 97) | `memory`: used-swap percent at which pressure is CRITICAL (what the dispatch hold keys on); `0` or in (0,100), above the swap enter |
| `--ops-monitor-holder-min-pct` | `FISHHAWKD_OPS_MONITOR_HOLDER_MIN_PCT` | `0` (= max(1 GiB, 25%)) | `memory`: a process at or over this percent of RAM is named as a contributor (attribution only, no latch); `0` or in (0,100) |
| `--ops-monitor-containers-max` | `FISHHAWKD_OPS_MONITOR_CONTAINERS_MAX` | `0` (= max(4, cores/2)) | `workload_containers`: more running `fishhawk-gate-` containers than this trips `workload_containers_high`; ≥ 0 |
| `--ops-monitor-containers-mem-pct` | `FISHHAWKD_OPS_MONITOR_CONTAINERS_MEM_PCT` | `0` (= 50) | `workload_containers`: total gate-container memory percent of RAM that trips it; clears below 0.8×; `0` or in (0,100) |
| `--ops-monitor-dispatch-hold` (serve only) | `FISHHAWKD_OPS_MONITOR_DISPATCH_HOLD` | `false` | the INTERIM dispatch hold below |
| `--ops-monitor-host-label` (serve only) | `FISHHAWKD_OPS_MONITOR_HOST_LABEL` | empty (= fishhawkd's own host label) | the host whose memory the probe measures; the dispatch hold refuses only markers naming it or no host. 1..253 of `[A-Za-z0-9._-]`, else startup fails (validated only with the monitor enabled) |

**Host-health thresholds (E85.11 / #4330).** Every host-health threshold flag is a PERCENT whose `0` default keeps `hosthealth.DefaultThresholds`, resolved against the host's total RAM (read at Check time, so no subprocess runs at flag registration) and `runtime.NumCPU`. Startup validates each value's range and then the COMPOSED bands through `hosthealth.Thresholds.Validate`, which knows each signal's direction: a high-water band (swap, PSI, container memory) needs exit < enter, the low-water available-memory band needs exit > enter, and the critical entries must be beyond the failing ones. So `--ops-monitor-swap-enter-pct 60` alone fails (the default exit 70 is above it): set the exit too. `ops_monitor.go` `hostThresholdOverrides`; pinned by `TestResolveOpsMonitorConfig` and `TestHostThresholdOverrides_Thresholds`.

**Interim dispatch hold (E85.11 / #4330).** `--ops-monitor-dispatch-hold` is default-off and INTERIM: ADR-100's adaptive concurrency controller absorbs it. It takes effect only with `--enable-ops-monitor` AND a resolved `local` deployment (under `kubernetes`/`remote` it WARNs and is ignored, because the memory probe would not observe the runners' host). `runServe` builds ONE `*opsmonitor.AdmissionHold` before `newServer`, sets `server.Config.HostAdmissionHold` to it and hands the SAME pointer to the ticker, which updates it every tick: held while the memory probe reads CRITICAL pressure, and read not-held once the ticker has not updated it for 3 × its effective interval. While held, the host-dispatch marker refuses NEW admissions for the measured host with `409 host_memory_pressure`; in-flight and already-dispatched stages are never touched (`backend/internal/server/README.md` § "Interim host memory hold"). Pinned end to end by `TestServe_OpsMonitorDispatchHoldWiring` (a critical fake host turns the captured server hold held, which needs the shared pointer).

- **Measured-host label ([#5619](https://github.com/kuhlman-labs/fishhawk/issues/5619)).** The hold is keyed to one label: `--ops-monitor-host-label`, else fishhawkd's own, resolved by the ladder `fishhawk-mcp` uses (`mcpserver.ProcessHostLabel`: `FISHHAWK_HOST_LABEL` > persisted host-id > hostname), else `unknown`. A marker naming that label, or no host, is refused; a marker for any other host is admitted and WARN-logged. With `unknown` the hold refuses EVERY marker and startup WARNs naming `--ops-monitor-host-label`.
- **The environments must match.** `FISHHAWK_HOST_LABEL`, and the host-id environment (`HOME` / `XDG_STATE_HOME`), must be identical for fishhawkd and every co-located MCP process, or the hold stops applying to the mismatched process (its marker names a label the hold treats as another host).
- **An explicit label must also be what they send.** With `--ops-monitor-host-label` (or `FISHHAWKD_OPS_MONITOR_HOST_LABEL`), identical environments are NOT enough: the hold takes that value verbatim and never resolves the ladder, while co-located MCP processes, fishhawkd's own `/mcp` route included, still send their ladder label. Set `FISHHAWK_HOST_LABEL` to exactly the same value for fishhawkd and every co-located MCP process; otherwise the hold admits their markers under CRITICAL pressure, with only the per-marker WARN to show it.
- **Log lines and side effect.** Startup logs `ops monitor dispatch hold keyed to host` with `host` and `source` (`flag`, `override`, `persisted`, `hostname` or `none`). The ladder is resolved only when the hold is built and no explicit label is set; that resolution may create the persisted host-id file at boot.

- **The notify issue must be access-controlled.** The comment carries pids, run ids and host metrics (never `Detail`: no host paths or process argv). Point it at a private operator repository's issue.
- **Postgres and runners use fishhawkd's own pool.** Without `--db` the postgres probe and the runners probe read `unknown` (`no database configured`). The runners probe reads `runs`/`stages`, which are FORCE row-level secured (migration 0057) with no `app.account_id` set here: under a role without `BYPASSRLS`, a tenanted run reads as not-found. A not-found runner (that, or one pointed at another backend) is unobserved, so the runners probe reads `unknown` naming the not-found count, never `ok`.
- **The amendment probes read `scope_amendments` through fishhawkd's pool** (`opsAmendmentReader`; a nil pool is a nil reader, so they read `unknown` `no database configured`). The resolved window, warn lead and lookback are passed to the probes verbatim. A pending amendment whose stage is hidden by row-level security reads `unknown`, never `ok`. Semantics: `backend/internal/opsmonitor/README.md` § "Scope amendments".
- **Startup line.** `ops monitor started` with `deployment`, `interval`, `quiet_window`, `notify_issue` (whether a notifier is wired) and `dispatch_hold` (whether the interim hold is wired), plus `dispatch_hold_host` (the measured-host label) when it is.
- **Host-health reads go through one seam.** `newOpsProbes` appends `memory` and `workload_containers` after the eight E85.1/E85.2 probes and wires `LoadProbe.Attribution`; all three read the host through `opsMonitorSeams.Host` (a `hosthealth.Reader`; the zero value reads the running host).

### `fishhawkd ops-probe`

```sh
fishhawkd ops-probe [--deployment auto|local|kubernetes|remote] [--db <url>] [--json] [--ops-monitor-* threshold flags]
```

One dry-run sweep with the same probes and flags as the serve ticker; it writes NOTHING (no audit row, no notification). `--deployment` is an alias of `--ops-monitor-deployment`. `--db` falls back to `FISHHAWKD_DATABASE_URL`; without it postgres, runners and both amendment probes read `unknown`, under every deployment. With `--db` the amendment probes run the real scan, so `ops-probe --db` previews which pending amendments the serve ticker would report. A single sweep cannot confirm an orphaned runner (confirmation needs 2 consecutive sweeps), so `ops-probe` never reports `orphaned_runner`; a runner seen terminal once is counted in the runners result's `detail.pending_confirmation` (`--json`), and the serve ticker is what confirms and reports it. Output: one line per result, `<status> <probe> [condition="…"] [subject="…"] [observed="…"] [threshold="…"] [contributors="…"] [remedy="…"] [reason="…"]` (empty fields omitted, values quoted; `contributors` is `name[pid] 8.0 GiB, …` from the result's bounded, sanitized contributors), or a JSON array of results with `--json` (each carrying `contributors`). It never updates a dispatch hold and writes no `ops_monitor_alert` row. Exit codes: `0` nothing failing, `1` any result failing or a `--db` connect failure, `2` a usage error (including an invalid flag value).

Tests: `ops_monitor_test.go` (config table, ticker wiring with every seam failing, the serve wiring through the `newServer`/`serveContext` seams, `ops-probe` end to end through `run`, including a real-Postgres `--db` case where both amendment probes read `ok` over the real scan; the amendment-window default pin; the nil-pool reader; E85.11: the host-health flag table and env fallbacks, `TestHostThresholdOverrides_Thresholds`, `TestNewOpsProbes_HostHealthWiring` over a fake Linux host, `TestOpsAdmissionHold`, `TestServe_OpsMonitorDispatchHoldWiring` and `TestOpsProbe_MemoryContributors`; #5619: `TestResolveOpsMonitorConfig_HostLabel` and `TestValidOpsHostLabel_MatchesMarker`, which posts each sample label to a real server's marker).
