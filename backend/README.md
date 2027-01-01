# fishhawkd

The Go service that orchestrates workflow runs in Fishhawk. Owns the
workflow run / stage state machine, the policy evaluator, approval state,
the audit log writer, the GitHub App webhook receiver, and the REST API
consumed by the CLI and the Web UI.

This directory is its own Go module. It is tied into the repo via
`go.work` at the root so it can be tagged and released independently of
the runner action and the CLI. See
[ADR-014](https://github.com/kuhlman-labs/fishhawk/issues/78) for the
multi-module rationale.

## Layout

- `cmd/fishhawkd/` — the binary entrypoint with `serve` and `migrate` subcommands.
- `internal/postgres/` — pgx pool wrapper and embedded `golang-migrate` runner. Migrations live under `internal/postgres/migrations/`.
- [`internal/receiptcutover/`](internal/receiptcutover/README.md) — ADR-179 owner transaction and release catalog. Only tests supply authority or invoke it.
- `internal/run/` — workflow run / stage state machine. Domain types in `run.go`, transition tables in `transition.go`, `Repository` interface in `repository.go`, Postgres adapter in `postgres.go`. sqlc-generated code under `internal/run/db/`.
- `internal/server/` — HTTP server, middleware, handlers.
- `internal/version/` — build version exposed via `-ldflags`.

## Build and test

From the repo root (workspace-aware):

    go build ./backend/...
    go test ./backend/...
    golangci-lint run ./backend/...

Integration tests under `internal/run/postgres_test.go` require Docker (testcontainers spins up Postgres 16). Devs without Docker get a `t.Skip`.

To regenerate sqlc code after editing `internal/run/queries.sql`, run the FULL
config in a throwaway copy and copy back ONLY the target package's `db/`:

    cp -r backend /tmp/sqlc-x && (cd /tmp/sqlc-x && sqlc generate) && cp /tmp/sqlc-x/internal/run/db/*.go backend/internal/run/db/

The full `sqlc.yaml` parses (#2880 fixed the two pre-existing query errors that
used to abort it), but every OTHER `internal/*/db` package is hand-maintained
and a full run rewrites all of them — never run `sqlc generate` in the
worktree, and `git status --porcelain` afterwards must list only the intended
package. Long-form: `internal/run/README.md` § sqlc.

## Status

- **E3.1 (#41)** — module scaffold.
- **E3.2 (#42)** — HTTP server, middleware, `/healthz`. Middleware order: `recovery → requestID → logging → authStub → mux`.
- **E3.3 (#43)** — run/stage state machine on Postgres. Transitions are validated against an explicit table; persistence uses `SELECT … FOR UPDATE` inside a transaction so concurrent transitions can't both succeed. `fishhawkd migrate up|down` applies the embedded migrations.

Upcoming under epic E3 (#3):

- E3.4 (#44) — policy evaluator.
- E3.5 (#45) — approval state + SLA tracking.
- E3.6 (#46) — REST API surface for CLI + UI.
- E3.7 (#47) — GitHub App webhook receiver wiring.

## Run

Bring up Postgres locally:

    docker compose up -d postgres

Before a fresh install or upgrade, rehearse each boundary you cross with
the effective migration identity. Follow the
[0136 progress checks](internal/postgres/README.md#before-crossing-0136),
[0137 receipt preflight](internal/postgres/README.md#before-crossing-0137),
[0138 clock preflight](internal/postgres/docs/0138-run-terminal-clocks.md#before-crossing-0138),
[0139 observation preflight](internal/postgres/docs/0139-receipt-cutover-observation.md#before-crossing-0139)
and [0143 occupancy preflight](internal/postgres/docs/0143-receipt-key-occupancy.md#before-crossing-0143)
in order.
At clean 136 record the TRUE/NULL cursor and its `xmin`. Check public names,
creator defaults, schema and journal privileges and REFERENCES on the
`id` columns of `accounts`, `runs` and `audit_entries`. Schedule a quiet window.
FK creation can block writers. The two-second ceiling applies per lock
and preserves tighter limits.

At [clean 137](internal/postgres/README.md#verify-0137) expect an empty,
write-blocked table with forced RLS, only internal FK triggers and an
unchanged cursor. Stop if visibility is incomplete. The
[five refusal codes and audit link](internal/postgres/README.md#before-lifting-the-barrier)
do not enable a writer. #6466 and #6233 still need a tested mapping of
route decisions. Audit every receipted refusal in the same transaction
or first review and migrate the schema.

For 0138, 0139 and 0143 check PL/pgSQL USAGE and
[function defaults](internal/postgres/docs/0143-receipt-key-occupancy.md#function-defaults) too. At
[clean 138](internal/postgres/docs/0138-run-terminal-clocks.md#verify-0138)
verify the same seed and receipt barrier, empty protected clocks and an
unattached owner-only function. The new FK adds internal triggers on
`runs` and the clock. No observation or cleanup begins.

At [clean 139](internal/postgres/docs/0139-receipt-cutover-observation.md#verify-0139)
verify an empty, owner-only observation table with a validated false check,
forced RLS and an ALWAYS statement guard. Both earlier barriers and all
`runs` triggers must be unchanged on this upgrade.

At [clean 143](internal/postgres/docs/0143-receipt-key-occupancy.md#verify-0143)
verify two unused owner-only functions and an otherwise unchanged schema.
Repeat this check after any restore. A later change to a policy, owner or row
security on `runs` or `operator_action_receipts` must
[replace both functions](internal/postgres/docs/0143-receipt-key-occupancy.md#changes-to-either-source-table).

Neither `migrate up` nor `serve` initiates tracking. There is no registered
cutover command. Above 139 the journal version alone cannot distinguish
[inert and installed databases](internal/postgres/docs/0139-receipt-cutover-observation.md#cutover-states).
Preserve any committed observation and continuous tracking. If evidence
is missing or inconsistent, follow [cutover recovery](internal/postgres/docs/0139-receipt-cutover-observation.md#cutover-failure-and-recovery).
Test later migrations on both states using the [two-profile matrix](internal/receiptcutover/README.md#integrated-verification).

On failure, stop before starting the server. Save the first error,
identify the file and direction and use the recovery matrix for
[0136](internal/postgres/README.md#failure-and-recovery),
[0137](internal/postgres/README.md#0137-waits-and-recovery),
[0138](internal/postgres/docs/0138-run-terminal-clocks.md#waits-and-recovery),
[0139](internal/postgres/docs/0139-receipt-cutover-observation.md#waits-and-recovery)
or [0143](internal/postgres/docs/0143-receipt-key-occupancy.md#waits-and-recovery).
For 0137, dirty 137 on up or dirty 136 on down can accompany either
prefix. For 0138 the corresponding destinations are 138 and 137.
For 0139 they are 139 and 138. For 0143 they are 143 and 142. Verify
schema and journal separately. Never force based on retry text. Production repairs go forward only.
[Local reversal](internal/postgres/docs/0143-receipt-key-occupancy.md#disposable-reversal-only)
requires exclusive disposable use. Check 0143,
[0139](internal/postgres/docs/0139-receipt-cutover-observation.md#disposable-reversal-only),
0138, 0137 and 0136 in that order, including attachments, identity
sequences and other owned sequences.

Apply migrations and start the server:

    export FISHHAWKD_DATABASE_URL='postgres://fishhawk:fishhawk@localhost:5432/fishhawk?sslmode=disable'
    go run ./backend/cmd/fishhawkd migrate up
    go run ./backend/cmd/fishhawkd serve

    curl http://localhost:8080/healthz

Override the listen address with `--addr` or `FISHHAWKD_ADDR`.

Flags for credentials (the database URL, tokens, secrets, API keys and the Jira
account email) take their value from the environment, but `-h` and the text after a
mistyped flag do not show it. In `fishhawkd`, register such a flag with
`credentialFlag`.

Optional flags:

- `--start-nonce` (or `FISHHAWKD_START_NONCE`) — per-start opaque identity token echoed by `GET /healthz` as `start_nonce`; unset omits the field. `scripts/dev` sets one per spawn and requires the round-trip in its readiness gate (and consults it in `down`'s port fallback), so it can prove the listener on the port is the daemon it started even across OS pid reuse (#1018).
- `--projects-token` (or `FISHHAWKD_PROJECTS_TOKEN`) — optional user PAT/UAT carrying the **`project`** scope. It lets `fishhawk_file_issue` place items on a **USER-owned** Projects v2 board (e.g. Project #7, owner `kuhlman-labs`). A GitHub App installation token cannot reach a personal-account Projects v2 — there is no user-projects permission for Apps — so without this token, board placement on a user-owned project degrades to best-effort `boarded:false` (#1107). It is routed only through the user-owned board-placement GraphQL (issue creation and epic sub-issue linking stay on the installation token). **Secret:** never logged or traced; startup logs presence only (`projects_token_configured`). Unset leaves the #1107 behavior unchanged.
- `--jira-base-url` / `--jira-email` / `--jira-api-token` (or `FISHHAWKD_JIRA_BASE_URL` / `FISHHAWKD_JIRA_EMAIL` / `FISHHAWKD_JIRA_API_TOKEN`) — enable the **jira** work-item provider (#1094) so `fishhawk_file_issue` resolves `provider: jira` instead of returning 501. All three must be set; a partial config is warned and leaves the provider disabled. The base URL is the Jira Cloud instance address (e.g. `https://acme.atlassian.net`); the email + token are the HTTP Basic credentials. The **instance URL + credentials are server-side env** — secrets cannot live in a checked-in repo config — while the per-repo `.fishhawk` work-management `jira` block selects only the project (`project_key` + optional `issue_types`). **Secret:** the email + token are never logged or traced; startup logs presence only (`credentials_configured`) plus the non-secret base URL. Board placement is a best-effort workflow transition (#1107) and the board-state `Transitioner` capability is not implemented for jira in v0.
- `--gitlab-base-url` / `--gitlab-token` (or `FISHHAWKD_GITLAB_BASE_URL` / `FISHHAWKD_GITLAB_TOKEN`) — enable the **gitlab** work-item provider (ADR-058 Phase 2, #1856) so `fishhawk_file_issue` resolves `provider: gitlab` instead of returning 501. **Both** must be set; a partial config is warned and leaves the provider disabled. The base URL is the GitLab instance address — GitLab.com SaaS (`https://gitlab.com`) or a self-managed host, both covered by the same client. The **instance URL + token are server-side env** — secrets cannot live in a checked-in repo config — while the per-repo `.fishhawk` work-management `gitlab` block carries only the optional `project` override (a namespaced project path; absent means the filing repo's `owner/name`). **Secret:** the token is never logged or traced; startup logs presence only (`token_configured`) plus the non-secret base URL. Board placement is label-driven — the canonical state maps to a GitLab label applied at create time — and `parent_epic` links via the Free-tier issue-links API (GitLab Premium group epics are deliberately unused in v0); the board-state `Transitioner` capability is not implemented for gitlab in v0.
- `--workmgmt-conventions` (or `FISHHAWKD_WORKMGMT_CONVENTIONS`) — path to a YAML work-management conventions file serving as the **break-glass fallback** inside the per-repo conventions loader (E45.16 / #2022; introduced as the sole conventions source by ADR-058 Phase 2, #1856). The loader fetches `.fishhawk/work-management.yaml` from each filing repo's **own** forge — resolved via the ADR-057/ADR-058 `accounts.provider` discriminator — and serves this override only when that per-repo resolution falls through (provider not found/ambiguous, unregistered forge, no credential scope, or no committed conventions file); with the override also unset the fall-through lands on the shipped `Default()`. It is still **parsed fail-fast at startup**: an unreadable or invalid file aborts serve with a precise error naming the path + cause, rather than serving a half-configured provider. Full loader contract: `backend/internal/server/README.md`; wiring: `backend/cmd/fishhawkd/README.md`.
- `--enable-sla-timer` (or `FISHHAWKD_ENABLE_SLA_TIMER=true`) — start the background goroutine that times out `awaiting_approval` stages past their gate SLA, transitioning them to failed with category D. Off by default so dev runs aren't racing the timer.
- `--sla-interval` — scan interval; defaults to `60s`. Hour-grained SLAs need no finer cadence.
- `--enable-merge-reconciler` (or `FISHHAWKD_ENABLE_MERGE_RECONCILER=true`) — start the merge-status reconciler (ADR-031 Phase 1). It resolves a run's review gate on a verified PR merge state when the `pull_request.closed` webhook was missed — `merged → succeeded`, `closed-unmerged → cancelled`, through the same idempotent path the webhook uses. Each tick also heals dropped `fishhawk_audit_complete` Check Run publishes (#973): every review stage parked in `awaiting_approval` gets a recompute+republish, so a publish lost to a transient GitHub failure lands within one tick of recovery (already-published states dedup to a no-op). Without this flag the publish stays one-shot best-effort. Off by default; requires a GitHub App wired.
- `--merge-reconciler-interval` — reconciler scan interval; defaults to `60s`. **Each tick makes one GitHub `GetPullRequest` call per parked review stage with no per-stage cooldown, plus up to one more inside the audit-check republish recompute — up to 2 calls per parked stage.** Acceptable at v0 scale, but tune this upward at scale to stay within GitHub's 5,000/hour per-installation REST budget.
- `--enable-merge-outcome-observer` (or `FISHHAWKD_ENABLE_MERGE_OUTCOME_OBSERVER=true`) — start the merge-outcome CI observer (E82.2 / #3779). It records each merged run's merge-commit CI conclusion ONCE, as a `run_merge_ci_observed` audit row (green / red / missing), fixed as of forge `merged_at` + `--merge-outcome-ci-window`. Eligibility keys on the run's chain merge-evidence time (14-day lookback), not its creation time. Off by default; requires a GitHub App wired — without RunRepo, AuditRepo or the GitHub client it logs the missing dependency and does not start. Contract: [`internal/mergeoutcome/README.md`](internal/mergeoutcome/README.md).
- `--merge-outcome-interval` — observer scan interval; defaults to `10m`. Each tick makes at most 20 forge evaluations (one `GetPullRequest` plus 1–5 check-run pages each); a failing run backs off exponentially and does not spend the per-tick cap.
- `--merge-outcome-ci-window` — maturity window; defaults to `6h`. A check attempt that completes after `merged_at + window` does not change the recorded conclusion.
- `--review-resolution` (or `FISHHAWKD_REVIEW_RESOLUTION`) — deployment-level review-gate resolution provider (ADR-031 Phase 2); defaults to `github_merge`. Selects which `reviewresolver.Resolver` the merge-status reconciler routes through. The default `github_merge` provider resolves a run's review gate only on a verified GitHub merge — `succeeded` always means a verified merge, there is no force-succeed path. **An unknown value fails startup** (fail closed) rather than silently defaulting, so a misconfigured resolver cannot mask a deployment error.
- `--oidc-audience` (or `FISHHAWKD_OIDC_AUDIENCE`) — turn on GitHub Actions OIDC verification on the signing-key endpoint. Callers must present a `Bearer` token whose `aud` claim matches this value, and whose `repository` + `workflow` claims bind to the path's run. Unset = endpoint accepts only direct requests from this machine (`403 signing_key_local_only` otherwise); the runner does not send an OIDC token on its key request yet, so a GitHub Actions runner gets no key either way. Do not set this to admit one. Any proxy or port forward on the same machine that adds no forwarding header is not detected, whether it rewrites `Host` or passes the client's through, because the client chooses `Host`: block this route at every such proxy.
- `--oidc-jwks-url` — override the JWKS endpoint. Defaults to GitHub's published URL; useful for testing.
- `--oauth-client-id` / `--oauth-client-secret` / `--oauth-callback-url` (or `FISHHAWKD_OAUTH_CLIENT_ID` / `_CLIENT_SECRET` / `_CALLBACK_URL`) — enable the GitHub OAuth sign-in flow at `/v0/auth/github/*`. All three must be set; mismatched configuration fails fast. The callback URL is the public URL of `/v0/auth/github/callback` (the value the OAuth App is registered with).
- `--oauth-redirect-after-login` (default `/`) — relative path the callback handler redirects to on successful sign-in. Absolute URLs and scheme-relative paths are rejected.
- `--oauth-operator-repo` (or `FISHHAWKD_OPERATOR_REPO`) — the `owner/name` repository the OAuth token-mint gate (`POST /v0/tokens/login`, E39.3 / #1708) reads a verified subject's permission tier on. A subject must hold at least `--operator-min-permission` on this repo to mint a token. If unset, the mint endpoint returns `503 tokens_unconfigured` for both providers. Discovery can still advertise their device client IDs.
- `--operator-min-permission` (or `FISHHAWKD_OPERATOR_MIN_PERMISSION`, default `write`) — the minimum repository permission (`none|read|triage|write|maintain|admin`) a verified subject must hold on `--oauth-operator-repo` to mint an OAuth token. An unrecognized value fails startup (fail closed) rather than silently under-gating.
- `--external-url` (or `FISHHAWKD_EXTERNAL_URL`) — operator-facing root URL of the SPA, e.g. `https://app.fishhawk.example.com`. Used to build links in surfaces that escape the backend (today: GitHub Check Runs, #231 — `details_url` on the published `fishhawk_audit_complete` check points back here so a reviewer who clicks the check on github.com lands in Fishhawk). Empty disables the publish-to-GitHub paths cleanly; the in-Fishhawk gate enforcement still works without it.
- `--web-dir` (or `FISHHAWKD_WEB_DIR`) — directory with the built Web UI (`frontend/dist`, from `make build-frontend`). fishhawkd then serves the UI and the API on one port: GET and HEAD requests whose first path segment no API route uses get the UI, and everything else is answered exactly as without it. A directory with no `index.html` fails startup. Empty (the default) serves the API only. Code: `internal/server/webui.go` (#6531).
- `--spend-alert-multiple` (or `FISHHAWKD_SPEND_ALERT_MULTIPLE`, default `3`) — warn-only spend-anomaly threshold (#649). The trace upload handler writes a `spend_alert` audit entry when the current hour's estimated model spend exceeds this multiple of the rolling average of prior hours (24h window). It never gates or fails a run; the detector stays quiet until a baseline of prior hours with spend exists.

- **Per-stage allowed-model policies** (#1013, #1416) — the approval gate validates the RESOLVED model for each agent stage against an optional per-adapter allow-list. Format is `adapter=model1,model2;adapter2=model3` (e.g. `claudecode=claude-opus-4-8,claude-sonnet-4-6;codex=gpt-6.2-astra`); an unset policy — or an adapter/provider with no configured set — **fails open** (any model accepted, byte-identical to today). A disallowed resolved model is rejected `422` at the gate, naming the resolved source.
  - `--implement-allowed-models` (or `FISHHAWKD_IMPLEMENT_ALLOWED_MODELS`) — validates the resolved **implement** model, keyed by the implement stage's `executor.agent` adapter (rejection code `plan_invalid_model`).
  - `--plan-allowed-models` (or `FISHHAWKD_PLAN_ALLOWED_MODELS`) — validates the resolved **plan** model (plan `executor.model` or the `plan_model` approval override), keyed by the plan stage's `executor.agent` adapter (rejection code `plan_model_not_allowed`).
  - `--review-allowed-models` (or `FISHHAWKD_REVIEW_ALLOWED_MODELS`) — validates the resolved **review** model (review `executor.model` or the `review_model` approval override), keyed by each implement-stage reviewer provider the override is applied to; a run with no agent reviewers has nothing to validate and fails open (rejection code `review_model_not_allowed`).

- **Size-aware review budget** (#747) — the advisory plan-/implement-review reviewer runs under a per-invocation deadline computed from the prompt size, so large diffs are no longer killed mid-inference with the verdict silently dropped. `--plan-review-timeout` (or `FISHHAWKD_PLAN_REVIEW_TIMEOUT`, default `300s`) is the **floor**; `--review-budget-per-kb` (or `FISHHAWKD_REVIEW_BUDGET_PER_KB`, default `10s`) is the per-KB allowance; `--review-budget-cap` (or `FISHHAWKD_REVIEW_BUDGET_CAP`, default `1200s`) is the ceiling. The effective deadline is `floor + per_kb*ceil(promptBytes/1024)`, clamped to `[floor, cap]`. Set `FISHHAWKD_REVIEW_BUDGET_PER_KB=0` to collapse the budget to a flat floor (the pre-#747 fixed-timeout behaviour) without a redeploy. A reviewer killed by this deadline is recorded as a `*_review_failed` audit entry with `timeout: true`, distinguishing it from a transport/decode failure.

- **Issue-set resolution budget** (E54.59 / #3113) — `--issue-set-resolution-budget` (or `FISHHAWKD_ISSUE_SET_RESOLUTION_BUDGET`, default `120s`, permitted maximum `10m`) bounds the no-epic campaign source's issue-set dependency resolution on `POST /v0/campaigns`. That path costs one forge round-trip per named item, so a full ratified grooming order can run for minutes; before #3113 it had **no server-side deadline at all** and the caller's own client timeout was what gave up, producing a transport error carrying no counts. On expiry the endpoint now answers `504 issue_set_resolution_timeout` naming how far it got (`resolved` of `items_total`) and, when one can be proven to fit, a `suggested_grooming_order_limit` to retry with. A **negative** value, or one **above the permitted maximum**, REFUSES startup naming both the configured value and the maximum: the maximum is what the MCP client's issue-set request timeout is set above, so a larger budget would put the client back in the position of being what gives up first. `server.issueSetResolutionBudget()` clamps to the maximum at the read site regardless of how the `server.Config` was built, so the relationship holds for embedded uses too. The **epic** path (`epic_ref` present) is not bounded by this budget — it reads the sibling set in one call.

- **Default host capacity** (ADR-094 Amendment A5 item 2(b), #5614) — `--default-host-capacity` (or `FISHHAWKD_DEFAULT_HOST_CAPACITY`, default unset) is the limit of each `host:<host>:capacity` group when no fresh host-dispatcher heartbeat declares one. The marker resolves the governing capacity once per request, before admission, from the first of: (a) a valid `host_capacity` in the FRESH heartbeat row whose account exactly equals the run's account and whose label equals the marker's label; (b) this value; (c) `3`. The marker request's own `capacity` is still validated (`400 field=capacity`) but never sizes admission; when it differs from the governing value the response carries `capacity_warning`. A set value must be an integer in `1..64`; `0`, a negative, an out-of-range or a non-integer value **refuses startup** naming the flag, the variable and the range (resolved before any database dial), so a typo never silently sizes every host at 3. `scripts/dev up` feeds it from `.env` `FISHHAWK_HOST_CAPACITY` as an environment variable (`scripts/README.md` § "Host dispatcher"). Deployment order (ADR-094 A5 Consequences): on upgrade, roll out fishhawkd first; on rollback, roll back the dispatcher first, then fishhawkd, removing any `--default-host-capacity` / `FISHHAWKD_DEFAULT_HOST_CAPACITY` setting first, and keep `FISHHAWK_HOST_CAPACITY` identical in every process until the rollback window closes, because a reverted fishhawkd sizes the group from each request again.
- **Default host implement limit** (ADR-154 D2, #5744) — `--default-host-implement-limit` (or `FISHHAWKD_DEFAULT_HOST_IMPLEMENT_LIMIT`, an integer `1..64`, default unset) is the host value for `local-implement:<host>` when no fresh host-dispatcher heartbeat declares a valid `host_implement_limit`. The order is: (a) that declaration, then (b) this value, then (c) the workflow's spec value. It only caps: the group is `min(spec value, host value)`, never raised. It is read at every marker request, including a queued waiter's re-POST, so a restart with a new value applies to waiters already queued; holders admitted earlier keep holding. A set value outside `1..64` or a non-integer **refuses startup** naming the flag, the variable and the range (resolved before any database dial). Unset sets no host fallback. See [`cmd/fishhawkd/README.md`](cmd/fishhawkd/README.md) for the deployment order.
- **Default host group limits** (ADR-094 Amendment A6 item 2(b), #5661) — `--default-host-group-limit <name>=<n>` (repeatable) and `FISHHAWKD_DEFAULT_HOST_GROUP_LIMITS` (a comma-separated `<name>=<n>` list; default unset) give the limit of each host-scoped group other than capacity and implement when no fresh host-dispatcher heartbeat declares one, applied to every host label. `verify` names `local-verify:<host>` (merge-candidate verify passes and specialist jobs), `preview-target` names `host:<host>:preview-target`, and any other name `<n>` names `host:<host>:<n>`. The governing limit of each such group is resolved once per marker request, before admission, from the first of: (a) that name's entry in a valid `host_group_limits` of the FRESH heartbeat row whose account exactly equals the run's account and whose label equals the marker's label; (b) this list; (c) the built-in `1`. The flag and the variable form ONE list: whitespace around entries is ignored, and a duplicate name (a name given in both included), a reserved name (`capacity`, `implement`), a name outside `^[a-z0-9][a-z0-9._-]{0,62}$`, a value outside `1..64`, an empty entry or more than 16 entries **refuses startup** with `invalid --default-host-group-limit`, naming the flag, the variable, the entry and the range (resolved before any database dial). An unset or empty variable sets nothing. `scripts/dev up` feeds it from `.env` `FISHHAWK_HOST_GROUP_LIMITS` as an environment variable (`scripts/README.md` § "Host dispatcher"). A limit above 1 for `verify` is the operator's statement that that many verify gates fit on the host (ADR-094 A6 item 5). Deployment order (ADR-094 A6 Consequences): on upgrade, roll out fishhawkd first, because an older fishhawkd refuses a heartbeat carrying `host_group_limits`; on rollback, unset `FISHHAWK_HOST_GROUP_LIMITS`, revert the dispatcher, remove `--default-host-group-limit` / `FISHHAWKD_DEFAULT_HOST_GROUP_LIMITS`, then revert fishhawkd. Rows admitted under a larger limit keep holding until they release.

- **Review grounding** (#2486) — `--review-grounding` (or `FISHHAWKD_REVIEW_GROUNDING`, default `false`) grounds the plan-/implement-review agents against an exported read-only source tree at the reviewed commit, so a reviewer can read and search the repository's tracked files to confirm diff-invisible facts. Set `FISHHAWKD_REVIEW_GROUNDING=true` to opt in on a trusted single-tenant host; the environment scrub is independent of this flag and always applied. **Grounding ships DORMANT and the default STAYS `false`** (#2522): a grounded reviewer's reads are now bounded per adapter — codex gets OS-enforced deny-by-default confinement via a synthesized `confined` permission profile, claude gets a bounded credential-root deny-rule BLOCKLIST that is defence-in-depth and explicitly NOT confinement — but flipping the default is a SEPARATE operator-filed follow-up gated on a recorded operator run of the opt-in live harness passing on BOTH adapters. `--reviewer-env-passthrough` (or `FISHHAWKD_REVIEWER_ENV_PASSTHROUGH`, comma-separated EXACT variable names) appends to each reviewer adapter's scrub allow-list — the escape hatch for a Bedrock/Vertex/proxy deployment whose auth vars the minimal built-in list omits. Since E45.90 / #3625 the posture is operator-visible: `fishhawk doctor` (and the `fishhawk_doctor` MCP tool) renders a deployment-scoped `review_grounding` rung from `GET /v0/onboarding/readiness` reporting whether grounding is on and restating the per-adapter bounds honestly — it is a readout only, the default is unchanged, and `off` renders at status `ok` with a hint rather than a warning. Details: `backend/internal/reviewsandbox/README.md`; rung contract: `backend/internal/server/README.md` § "Review-grounding rung".

- **Per-run budget tripwire** (`server.Config.MaxRunUSD` / `MaxRunTokens`, default `0` = disabled) — the whole-run safety rail of ADR-030 (#653): a global operator backstop that HALTS a single run once its cumulative estimated cost reaches the configured ceiling, independent of the per-workflow periodic budgets. `MaxRunUSD` is enforced against the run's rolled `cost_usd_total` (#649); `MaxRunTokens` against the run's cumulative input+output tokens. **Decomposition-family aggregation (E24.6 / #1146):** the tripwire sums cost + tokens across the whole decomposition **family** (the parent plus every child) before evaluating, so a wide fan-out can't blow the run budget even when no single child is over its own ceiling; a non-decomposed run's family is just itself, so its figure is unchanged. On breach the trace upload handler cancels the run (terminal state `cancelled`, non-retryable — a protective stop, not a work failure), writes a `run_budget_exceeded` audit entry naming the breached dimension + figures, and dispatches no further stage. A non-positive ceiling disables that dimension, so the default deployment is unaffected. **Note:** this slice ships the config + enforcement + cross-layer test; the CLI flag / `FISHHAWKD_MAX_RUN_USD` env wiring in `cmd/fishhawkd/serve.go` is a deferred follow-up (out of this child run's scope), so today the ceilings are set programmatically on `server.Config`.

- **Per-stage budget enforcement** (`stage_budget_exceeded`, #2328 / E48.55) — the stage-scoped sibling of the per-run tripwire: on each raw trace upload the backend (`trace.go::checkStageBudget`) sums a single stage's recorded `cost_usd` (deduped by bundle `content_hash`) and compares it against the stage's workflow-declared `budget.limit_usd`, but **only for a spec major ≥ 2 with a positive `limit_usd`** — `workflow-v0`/`workflow-v1` cannot express `limit_usd` (their `$defs/budget` is `additionalProperties:false`), so legacy specs never enforce a stage ceiling. `enforcement: blocking` cancels the run (terminal `cancelled`) and short-circuits further advancement; `enforcement: advisory` (the default this repo declares on every agent stage) records the audit entry and lets the run proceed. Operator-facing: enable a ceiling by declaring `budget.limit_usd` on a v2 stage; `max_tokens`/`max_runtime` are decoded but **not** enforced (calibration-pending, #2328). No config knob and no Notifier surface — the ceiling is a spec field, evaluated per stage. The single-owner predicate + fail-open ladder live in `backend/internal/budget/README.md`.

- **Merge-candidate verdict transfer** (ADR-096 D1/D2/D5 under ADR-098 D3, E87.2 / #4293) — `--merge-candidate-transfer` (or `FISHHAWKD_MERGE_CANDIDATE_TRANSFER`) is `off | shadow | enforce`, **default `shadow`**; any other value **refuses startup** naming the value and the allowed set. At a CLEAN base advance Fishhawk performs (the rebase verb's performed merge, or the ADR-092 queue admission's auto-advance), the backend decides whether the prior head's PASSED merge-candidate verdict may transfer to the new merge commit. `shadow` never skips a pass: the ADR-090 pass starts exactly as before and the would-be decision is classified asynchronously into an INTERNAL `merge_candidate_verdict_transfer_shadow` row (a `would_transfer` head whose pass later goes red also appends an advisory `merge_candidate_verdict_false_transfer` row). `enforce` — the captain's act per ADR-098 D3 — appends `merge_candidate_verdict_transferred` for an independent delta and starts NO pass (a queued entry is re-anchored to the new head, keeping its place), or `merge_candidate_verdict_transfer_refused` naming the failing condition and runs the pass as before. A transferred verdict counts as passed ONLY while the mode is `enforce`: switching back to `off`/`shadow` revokes every transfer already written (fail closed to unverified). `off` computes nothing. Budgets: on the rebase verb the classification runs on a detached context bounded by the post-merge tail budget (60s), inside which the transfer sub-budget (30s default) applies, so basedelta's own 5-minute ceiling is never reached; on queue admission it gets at most 30s and always leaves 60s of the hand-off budget for the re-anchor, the reads, the pass start and Unadmit, and an overrun is `undecidable:deadline_exceeded` (the pass runs). fishhawkd logs a WARN at boot naming the mode whenever it is not `shadow`, and — outside `off` — a WARN naming each of `git` / `go` missing from its PATH. **The distroless container image carries neither `git` nor `go`, so it yields no shadow data (every decision is `undecidable`) unless the deployment supplies both binaries**; that is fail closed, never a skipped pass. A run with no local `working_dir` (a `github_actions` runner) refuses with `no_working_dir`. The surface is the repository's top-level workflow-v2 `verdict_transfer` declaration, read only from the run's admission spec (ADR-124 / #4657): a repository whose admission spec declares no `verdict_transfer` block refuses every transfer (`undecidable:surface_undeclared`), a workspace with no `go.work` or `go.mod` at its root refuses `undecidable:unsupported_language`, and `enforce` acts only for a declaration naming `completeness_check` (otherwise that run stays in shadow, `enforce_withheld`). Residual, deliberate: a delta that REMOVES a package the PR head imports makes the candidate tree fail `go list`, so the decision is `undecidable`, not `reach_overlap` — fail closed. Contract: `backend/internal/server/merge_candidate_transfer.go`, `backend/internal/basedelta/README.md`.
- **Operator merge window bounds** (ADR-156, E115.18 / #5753) — `--merge-window-wait-bound` (or `FISHHAWKD_MERGE_WINDOW_WAIT_BOUND`, **default `30m`**) and `--merge-window-open-bound` (or `FISHHAWKD_MERGE_WINDOW_OPEN_BOUND`, **default `15m`**) are Go durations; an empty, non-positive or unparseable value **refuses startup** naming the flag and env var (resolved before any database dial). The wait bound is how long a window may wait to take effect before the server records `merge_window_wait_overdue` once (it keeps waiting); the open bound is how long it may stay in effect before it closes `open_bound_expired`. A per-request `wait_bound_seconds` / `open_bound_seconds` (60..86400) on the open verb overrides either. Both are evaluated every pump tick and at boot from stored database timestamps, before and independent of the forge read. Contract: `backend/internal/server/docs/merge-queue.md` § "Operator merge window".
- **Merge-queue approval wait** (ADR-112 R3, E89.28 / #4632) — `--merge-queue-approval-wait` (or `FISHHAWKD_MERGE_QUEUE_APPROVAL_WAIT`) is a Go duration, **default `30m`**; a non-positive or unparseable value **refuses startup** (resolved before any database dial). It is how long the merge queue's head of line holds the base when its forge-approval fold does not qualify (review required, dismissed, absent, undetermined, reviews truncated) before the entry YIELDS its place (held, marked, skipped by admission); a veto or an unsupported provider yields at once. The wait anchor is persisted and judged on the database clock. fishhawkd also starts the yield re-probe at the queue pump's 1-minute tick: it posts a yield to the run's issue thread once per episode (`merge_queue_yield_posted`, after one tick) and re-probes at most one due yielded entry per base on a doubling backoff from `yielded_at`; a qualifying approval clears the marker if every other gate passes, and the entry rejoins the line at its original place. An operator publication whose head the queue advanced still needs a new merge request for that head. Wait cost: with no human present, each waiting entry can hold its base for up to the window. Contract: `backend/internal/server/README.md`, `backend/internal/mergequeue/README.md` § "Yield".
- **Merge-queue gate wait** (docs/adr/112 A3.2, #4780) — `--merge-queue-gate-wait` (or `FISHHAWKD_MERGE_QUEUE_GATE_WAIT`) is a Go duration, **default empty, meaning the approval wait above**; a non-positive or unparseable value **refuses startup** (resolved before any database dial). It is how long a merge-queue head of line whose required checks are pending, unreported or unreadable (A3.1(b)), or whose implement-review round is still settling (A3.1(c)), holds the base before it YIELDS `merge_checks_pending` or `merge_review_pending` (next step `retry_after`); a red or cancelled required check (A3.1(a)) yields `merge_checks_red` / `retrigger_ci` at once and never waits. The window opens at the entry's FIRST such hold in each admission epoch (never at admission) and is drawn from a persisted per-entry budget of 3 holds, refilled one per hour not holding; with the budget empty the entry yields at once. A merge-gate hold never touches the approval-wait anchor. Wait cost: each held entry can hold its base for up to the window per admission epoch, at most 3 times before the budget refills. Contract: `backend/internal/server/docs/merge-queue.md`, `backend/internal/mergequeue/README.md` § "Yield".

- `--max-parallel-children` (or `FISHHAWKD_MAX_PARALLEL_CHILDREN`, default `0` = unlimited) — the global default cap on how many decomposed child runs may dispatch **concurrently** for a single run (E24.6 / #1146). A per-workflow `decomposition.max_parallel` knob (workflow-v0.6) overrides it when `> 0`; `0 = unlimited` on both. The orchestrator resolves the effective cap from the run's cached workflow spec and **surfaces** it (a log line plus `effective_max_parallel` in the `plan_decomposed` audit payload) — it does **not** yet throttle the fan-out (every child is still minted). The concurrency throttle that consumes the resolved cap lands in E24.3 (#1143).

### Inspecting OTel trace spans locally (#649 / #679)

The runner emits a per-run OpenTelemetry GenAI trace — a `stage <name>` span with a `chat <model>` child carrying token counts, estimated cost, and reproducibility attrs (span shape detailed in `docs/ARCHITECTURE.md` §10, "Local OTLP trace collector"). Emission is a no-op unless `OTEL_EXPORTER_OTLP_ENDPOINT` is set, so the default loop is unaffected.

To view a run's trace tree end-to-end against a local collector:

```sh
# 1. Start the opt-in Jaeger all-in-one (the `otel` compose profile —
#    it does NOT start under the default `docker compose up -d`).
docker compose --profile otel up -d

# 2. Point the runner at it (no-op when unset).
export OTEL_EXPORTER_OTLP_ENDPOINT=http://localhost:4318

# 3. Run a stage, then open the Jaeger UI and select service
#    `fishhawk-runner` to see the per-run trace.
open http://localhost:16686
```

**Execution-locality caveat**: the collector must be reachable from wherever the runner *actually* executes. The standard dogfood loop dispatches the runner to a GitHub-hosted CI runner (`.github/workflows/fishhawk.yml`, `runs-on: ubuntu-latest`), where `localhost:4318` is the CI host's loopback — not this machine. End-to-end local viewing therefore requires the runner to run on a host that can reach the collector: invoke `fishhawk-runner` locally (see `runner/README.md` "Local invocation") with the endpoint set. Exporting from the GHA job is deferred human-led `.github/workflows/**` work.

### Bootstrapping API tokens

`/v0/tokens` requires an authenticated identity to mint a new token (a chicken-and-egg). For the first token, use the CLI:

```sh
fishhawkd token issue --subject github:42 --scopes read:runs,write:runs
```

The CLI prints the bearer to stdout once. The server stores only its SHA-256 hash. A token from `fishhawkd token issue` records `auth_method=static` and has no workspace account. A child minted through `POST /v0/tokens` inherits the caller's account. A bearer can delegate a subset of its scopes and a session can delegate a subset of the operator defaults. Both exclude `adr:ratify`, even when present. A wider request returns `403 scope_escalation_refused`.

**Device login.** `fishhawk token login` discovers the device client at `GET /v0/tokens/login`. For GitHub and GitLab, `POST /v0/tokens/login` verifies that the forge issued the access token to that client and that the user holds at least `--operator-min-permission` on `--oauth-operator-repo`. Both modes issue accountless `oauth` tokens. Ordinary login defaults to the operator scopes excluding `adr:ratify`.

**Dedicated ADR credential (#6355).** Run `fishhawk token login --provider github --adr-ratify` or select `--provider gitlab`. The flag requests exactly `["adr:ratify"]` from Fishhawk. The device owner and repository permission holder must match on provider, qualified subject, canonical forge host (including any explicit port) and immutable numeric user ID. The CLI prints the token ID and separate provider file path. Keep both for rotation. `fishhawk token list` shows only ordinary local credentials.

Migration 0141 leaves existing tokens unbound. Only a fresh `--adr-ratify` login issues a dedicated credential. Ordinary login stores the verified account on its token too, so a stored account alone does not mark a dedicated credential. Revoke the old ID as its owner with `DELETE /v0/tokens/{token_id}` before replacing the local entry. Manual ratification and human approval remain unchanged. No ratification routes are active. See [inventory and rollback](internal/apitoken/README.md#inventory-and-rotation), [server checks and diagnostics](internal/server/docs/auth.md#ordinary-and-dedicated-login-6355) and [local cleanup](../credstore/README.md#revoke-and-remove-a-dedicated-credential).

A token for an operator-agent role instance (ADR-040 D4) uses the subject convention `operator-agent/<role-spec-version>` — e.g. `fishhawkd token issue --subject operator-agent/operator-role-v0` — and gets the same default operator scope set. Issuance rejects an `operator-agent/` subject naming an unrecognized role-spec version; delegated-action audit entries written under such a token record `actor_kind=agent` with the full subject. See `docs/spec/operator-role.md` "Identity and token issuance".

## Container image

`fishhawkd` ships as a distroless static-binary image at
`ghcr.io/kuhlman-labs/fishhawkd`. Two tag streams:

- `:main` and `:sha-<full-commit>` — published by the reusable `.github/workflows/backend-build.yml` after the same main push passes CI and changes image inputs (including shared workspace modules). The signed digest is promoted to `:main` only while its image inputs match main; later docs-only commits are harmless. The legacy short-SHA tag remains available.
- `:v<version>` and `:latest` — pushed by `.github/workflows/backend-release.yml` on `backend/v*` tags. Tagged releases also attach an SPDX-JSON SBOM to the GitHub Release.

Both streams are signed keylessly with [cosign](https://docs.sigstore.dev/cosign/overview/) via GitHub Actions OIDC. To verify before pulling:

```sh
cosign verify ghcr.io/kuhlman-labs/fishhawkd:<tag> \
  --certificate-identity-regexp '\.github/workflows/backend-(build|release)\.yml@.*' \
  --certificate-oidc-issuer https://token.actions.githubusercontent.com
```

To build locally (matches the CI build, including version stamping):

```sh
docker build \
  --build-arg VERSION=$(git rev-parse --short HEAD) \
  -f backend/Dockerfile \
  -t fishhawkd:dev .
```

The image's entrypoint is `/fishhawkd serve`; override with the `migrate` subcommand to apply migrations: `docker run … fishhawkd:dev migrate up`. Hosted deploy (ECS Fargate task definition + IAM scaffolding per [ADR-009](https://github.com/kuhlman-labs/fishhawk/issues/73)) is tracked separately in [#148](https://github.com/kuhlman-labs/fishhawk/issues/148).

## See also

Larger context: `docs/MVP_SPEC.md` §5.1.1 (component) and §5.2 (execution flow); `docs/ARCHITECTURE.md` §4–§6 for the workflow lifecycle, storage model, and invariants.

## Report model usage for an adopted PR

Use the external coding tool's usage for the individual turns spent on the
change. Give each turn a durable ID including its tool and session. When a
provider's input count includes cache hits, subtract those hits to obtain
fresh input. The following example reports 900 fresh input tokens, 100 cache
reads and 60 output tokens. Replace the example ID, model and counts with
the session's actual evidence.

```sh
curl --fail-with-body -X POST "$FISHHAWK_URL/v0/runs/$RUN_ID/external-usage" \
  -H "Authorization: Bearer $FISHHAWK_TOKEN" -H 'Content-Type: application/json' \
  --data '{"turn_id":"codex/session-123/turn-7","model":"gpt-6.2-sol","input_tokens":900,"cache_read_input_tokens":100,"output_tokens":60}'
curl --fail-with-body "$FISHHAWK_URL/v0/runs/$RUN_ID/cost" -H "Authorization: Bearer $FISHHAWK_TOKEN"
```

Use an operator token with `write:runs`. Submit one request per attributable
turn. An identical retry returns 204, including after the run ends. Reusing the
ID with changed counts or for another run in the same workspace returns 409.
The cost report shows known external estimates under `operator_reported` and
includes them in run and merged-PR totals. Check `unpriced_turns` for partial
coverage. Reported usage leaves runtime budget and authorization inputs unchanged.
