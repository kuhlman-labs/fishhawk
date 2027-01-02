# Configuration ownership

Every `FISHHAWK_*` and `FISHHAWKD_*` value read by Go code, by owner.
[ADR-161](adr/161-configuration-ownership.md) D1 defines the owners and D7
requires this table. It starts from ADR-161 Appendix A.

## Rule

- A new `FISHHAWK_*` or `FISHHAWKD_*` variable, flag or spec field states its
  D1 owner in its owning README or spec section, and the same change adds its
  row here.
- A change that removes or moves a reader removes or updates its row.
- Reviewers flag a runner or MCP-process variable whose correct value is
  repository demand (ADR-161 D7).

## Sweep scope

- **Files:** non-test Go under `backend/`, `runner/` and `cli/`:
  `git ls-files 'backend/*.go' 'runner/*.go' 'cli/*.go' | grep -v '_test\.go$'`.
- **Pattern:** `grep -ohE 'FISHHAWKD?_[A-Z0-9_]*[A-Z0-9]'`, distinct strings.
  At `e1754a9c6` it matches 267 strings. Appendix A matched 268 at `3c5eaca50`.
- **Names are the key.** Line numbers are as of `e1754a9c6` and drift.
- **Reader convention.** The Reader column cites the read site (the
  `getenv`, `LookupEnv` or `envOr*` call, or the prefix scan for a family),
  and that line names either the variable literal or a Go constant (or a
  one-line helper returning it) bound to that literal. Where a loop reads
  each entry of a list of constants, no line is both the call and the name,
  so the cell cites the list line naming the constant; the call is in the
  loop below it. A name with several reads cites the read that consumes the
  value, not a presence probe or unset warning; a name that several binaries
  consume lists one such read per binary.
- **Reader suffixes.** `(writes)` marks a name Go only writes into a child
  environment or CI variable set. `(mention)` marks a name Go only names in a
  deny-list or message; its reader is outside the sweep.
- **Outside the sweep:**
  - names read only by shell scripts (`scripts/dev`, `scripts/test`);
  - names read only by the Web UI (`frontend/`) or the public site (`site/`);
  - fishhawkd flags with no `FISHHAWKD_*` environment twin, such as
    `--campaign-driver-interval` (`backend/cmd/fishhawkd/serve.go`).

## Owners

| Owner | Surface | Source |
|---|---|---|
| Repository demand | a `.fishhawk/` surface; table A1 values still sit on a host-global surface | ADR-161 D1, D6 |
| Tenant entitlement | server-held account policy; table A2 values are server configuration today | ADR-161 D1, D5 |
| Runner supply | the runner's launcher configuration | ADR-161 D1, D4 |
| Server configuration | fishhawkd flags and `FISHHAWKD_*` environment; a seed (D5) is the only repository-keyed kind | ADR-161 D1, D5 |
| Client configuration, Secret, Plumbing, Test hook, Development toggle | outside ADR-161 | ADR-161 D1 "Outside this record" |

A fishhawkd flag and its `FISHHAWKD_*` twin are one row.

## Repository documents

These spec fields sit outside the environment variable counts below.

| Spec and fields | Reader | Owner | Meaning |
|---|---|---|---|
| [workflow-v2](spec/workflow-v2.md#forge-checks-forge_checks) · `forge_checks` and all nested fields | `spec.ParseBytes` | Repository demand | Operator-authored tier-I policy requiring Captain adoption (ADR-157, #6171). No server decision reads it today. |
| [adr-clauses-v1](spec/adr-clauses-v1.md) · `schema_version`, `adr_id`, `scope`, `clauses`, `relationships`, `exclusions`, `deviations` and all nested fields | `adrclause.ParseDeclaration` | Repository demand | Non-executable policy beside the declared index. A closure check names evidence to verify and grants no execution or approval authority. |

## Counts

| Owner | This table | Appendix A | Difference |
|---|---|---|---|
| Repository demand (A1) | 20 | 20 | none |
| Tenant entitlement candidates (A2) | 8 | 8 | none |
| Runner supply | 26 | 24 | `FISHHAWK_FORGE_WRITES` added: the runner honours `deny` from its own environment, a restriction under D1 test 2. `FISHHAWK_ANTIGRAVITY_BIN` was added after Appendix A (#6125). |
| Server configuration | 150 | 143 | Six names were added after Appendix A: five Antigravity reviewer names (`FISHHAWKD_ANTIGRAVITY_BINARY`, `FISHHAWKD_ANTIGRAVITY_MODEL`, `FISHHAWKD_ANTIGRAVITY_REASONING_EFFORT`, `FISHHAWKD_ENABLE_ANTIGRAVITY_REVIEWER` and `FISHHAWKD_GEMINI_API_KEY`, #6110) and `FISHHAWKD_WATCH_ALL_STOP_MAX_EXPIRY` (#6185). Appendix A's per-name list is not committed, so the remaining one-name difference cannot be attributed. |
| Client configuration | 4 | 4 | none |
| Secret | 4 | 1 | `FISHHAWK_RUNNER_ATTEST_TOKEN`, `FISHHAWK_GITHUB_TOKEN` and `FISHHAWKD_ANTHROPIC_AUTH_TOKEN` are credentials (D1 "Secret values"), including a name Go handles only to keep its value out of an output. |
| Plumbing, test hooks, development toggles | 35 | 45 | Four names moved to supply and secret above. The rest cannot be attributed without Appendix A's per-name list. |
| Excluded fragments | 24 | 23 | The pattern matches 267 strings at `e1754a9c6`, against 268. |

The three prefix-family rows each cover a prefix and its named members: at
`e1754a9c6`, 240 rows, plus 3 named family members and 24 fragments, accounted
for all 267 strings. The seven names added since (six Server configuration,
one Runner supply, above) bring the tables to 247 rows, the sum of the This
table column.

## Repository demand (table A1)

The Migration status column is A1's starting point for each value's D6 issue.

| Name | Reader | Owner | Controls | Migration status |
|---|---|---|---|---|
| `FISHHAWK_GATE_IMAGE` | `runner/cmd/fishhawk-runner/gateisolation.go:593` | Repository demand | environment gate image the runner uses when the spec declares none | D6 from step 2 (amends ADR-063 #2136) |
| `FISHHAWK_GATE_SERVICES` | `runner/cmd/fishhawk-runner/gateisolation.go:548` | Repository demand | gate sidecar services | ADR-088; not migrated again |
| `FISHHAWK_GATE_POSTGRES_IMAGE` | `runner/cmd/fishhawk-runner/gateisolation.go:552` | Repository demand | image of the built-in Postgres gate service | ADR-088; not migrated again |
| `FISHHAWK_GATE_MEMORY` | `runner/cmd/fishhawk-runner/gateisolation.go:568` | Repository demand | gate container memory bound (demand plus host maximum) | split under D6 |
| `FISHHAWK_GATE_CPUS` | `runner/cmd/fishhawk-runner/gateisolation.go:572` | Repository demand | gate container CPU bound (demand plus host maximum) | split under D6 |
| `FISHHAWK_TEST_OVERLAP` | `runner/cmd/fishhawk-runner/gateisolation.go:578` | Repository demand | `scripts/test` module-lane overlap switch pinned into the gate | Direction (e); stays a host variable until then |
| `FISHHAWK_GATE_SCOPED_PREPASS` | `runner/cmd/fishhawk-runner/main.go:439` | Repository demand | scoped verify pre-pass mode | D6 |
| `FISHHAWK_ACCEPTANCE_PREVIEW_CMD` | `runner/cmd/fishhawk-runner/previewprobe.go:441` | Repository demand | acceptance preview provision command | ADR-160 D4 |
| `FISHHAWK_ACCEPTANCE_PREVIEW_TEARDOWN_CMD` | `runner/cmd/fishhawk-runner/previewprobe.go:442` | Repository demand | acceptance preview teardown command | ADR-160 D4 |
| `FISHHAWK_ACCEPTANCE_PREVIEW_TIMEOUT_SECS` | `runner/cmd/fishhawk-runner/previewprobe.go:443` | Repository demand | acceptance preview provision timeout | ADR-160 D4 |
| `FISHHAWK_ACCEPTANCE_PREVIEW_READY_TIMEOUT_SECS` | `runner/cmd/fishhawk-runner/previewprobe.go:444` | Repository demand | acceptance preview readiness timeout | ADR-160 D4 |
| `FISHHAWK_ACCEPTANCE_PROVISIONER_<NAME>_*` | `runner/cmd/fishhawk-runner/previewprobe.go:476`; members: `FISHHAWK_ACCEPTANCE_PROVISIONER_DEV_PREVIEW_CMD` | Repository demand | host registry of named acceptance provisioners (`_CMD`, `_TEARDOWN_CMD`, `_TIMEOUT_SECS`, `_READY_TIMEOUT_SECS`) | ADR-160 D4 |
| `FISHHAWK_ACCEPTANCE_REPLAY_MAX_SCENARIOS` | `runner/cmd/fishhawk-runner/acceptancecorpus.go:40` | Repository demand | cap on prior acceptance scenarios replayed | D6 |
| `FISHHAWK_ACCEPTANCE_REPLAY_TIME_CAP_SECS` | `runner/cmd/fishhawk-runner/acceptancecorpus.go:41` | Repository demand | time cap on acceptance scenario replay | D6 |
| `FISHHAWK_ACCEPTANCE_ENV_<NAME>` | `runner/internal/acceptenv/acceptenv.go:179` | Repository demand | passes `<NAME>` into the acceptance invocation environment | secret values: ADR-086 D2 bindings; non-secret values: Direction (e) |
| `FISHHAWK_PREVIEW_ADDR` | `backend/internal/mcpserver/acceptance_slot.go:112` | Repository demand | acceptance preview target address the dispatch process probes | stays until Direction (f) decides which process probes |
| `FISHHAWKD_CAMPAIGN_DRIVER_WORKFLOW_ID` | `backend/cmd/fishhawkd/serve.go:2145` | Repository demand | workflow id the campaign driver starts per campaign issue (flag `--campaign-driver-workflow-id`) | D6 |
| `FISHHAWKD_CAMPAIGN_DRIVER_WORKFLOW_REF` | `backend/cmd/fishhawkd/serve.go:2148` | Repository demand | git ref the campaign driver fetches the spec at; a non-empty value is demand, empty stays the default-branch default (flag `--campaign-driver-workflow-ref`) | D6, with the workflow id |
| `FISHHAWKD_WORKMGMT_CONVENTIONS` | `backend/cmd/fishhawkd/serve.go:2060` | Repository demand | work-management conventions file served for every repository (flag `--workmgmt-conventions`) | D6 from step 2 |
| `FISHHAWKD_BUDGET_LIMIT_OVERRIDE_USD` | `backend/cmd/fishhawkd/serve.go:2437` | Repository demand | overrides the spec's advisory periodic-budget limit (flag `--budget-limit-override-usd`) | deprecated, no successor (D2 item 4, D6) |

## Tenant entitlement candidates (table A2)

Server configuration today. They become account policy (D5) only when a
deployment serves more than one account.

| Name | Reader | Owner | Controls |
|---|---|---|---|
| `FISHHAWKD_IMPLEMENT_ALLOWED_MODELS` | `backend/cmd/fishhawkd/serve.go:2413` | Tenant entitlement candidate (server configuration today) | allowed implement models per adapter (flag `--implement-allowed-models`) |
| `FISHHAWKD_PLAN_ALLOWED_MODELS` | `backend/cmd/fishhawkd/serve.go:2419` | Tenant entitlement candidate (server configuration today) | allowed plan models per adapter (flag `--plan-allowed-models`) |
| `FISHHAWKD_REVIEW_ALLOWED_MODELS` | `backend/cmd/fishhawkd/serve.go:2425` | Tenant entitlement candidate (server configuration today) | allowed review models per adapter (flag `--review-allowed-models`) |
| `FISHHAWKD_BUDGET_ACK_MULTIPLE` | `backend/cmd/fishhawkd/serve.go:2444` | Tenant entitlement candidate (server configuration today) | budget multiple that asks for acknowledgement (flag `--budget-ack-multiple`) |
| `FISHHAWKD_BUDGET_PAGE_MULTIPLE` | `backend/cmd/fishhawkd/serve.go:2449` | Tenant entitlement candidate (server configuration today) | budget multiple that pages (flag `--budget-page-multiple`) |
| `FISHHAWKD_BUDGET_TIMEZONE` | `backend/cmd/fishhawkd/serve.go:2431` | Tenant entitlement candidate (server configuration today) | timezone of the periodic-budget evaluator (flag `--budget-timezone`) |
| `FISHHAWKD_SPEND_ALERT_MULTIPLE` | `backend/cmd/fishhawkd/serve.go:2396` | Tenant entitlement candidate (server configuration today) | spend-anomaly alert threshold (flag `--spend-alert-multiple`) |
| `FISHHAWKD_WORKMGMT_ALLOWED_DESTINATIONS` | `backend/cmd/fishhawkd/serve.go:2063` | Tenant entitlement candidate (server configuration today) | per-account work-management destination exceptions (flag `--workmgmt-allowed-destinations`) |

## Runner supply

| Name | Reader | Owner | Controls |
|---|---|---|---|
| `FISHHAWK_ACCEPTANCE_CREDENTIAL_ISOLATION` | `runner/cmd/fishhawk-runner/acceptancecreds.go:63` | Runner supply | acceptance credential-isolation posture |
| `FISHHAWK_ACCEPTANCE_NET_SANDBOX` | `runner/cmd/fishhawk-runner/acceptancesandbox.go:64` | Runner supply | acceptance network-sandbox posture |
| `FISHHAWK_AGENT_BIN` | `runner/cmd/fishhawk-runner/agentbin.go:32` | Runner supply | agent CLI binary override |
| `FISHHAWK_AGENT_ENV_<NAME>` | `runner/internal/agentenv/agentenv.go:272`; members: `FISHHAWK_AGENT_ENV_GOFLAGS`, `FISHHAWK_AGENT_ENV_AWS_BEARER_TOKEN_BEDROCK` | Runner supply (transport) | transport: passes `<NAME>` into the agent environment; payload classified by D1 (model auth and proxies are supply; a repository toolchain setting such as `GOFLAGS` is demand and waits on Direction (e)) |
| `FISHHAWK_ANTIGRAVITY_BIN` | `runner/cmd/fishhawk-runner/agentbin.go:25` | Runner supply | Antigravity (`agy`) CLI binary override (ADR-162 D1) |
| `FISHHAWK_CODEX_BIN` | `runner/cmd/fishhawk-runner/agentbin.go:23` | Runner supply | Codex CLI binary override |
| `FISHHAWK_DEPLOYMENT_PROFILE` | `runner/cmd/fishhawk-runner/gateisolation.go:541` | Runner supply | runner deployment profile |
| `FISHHAWK_FIXUP_RESUME` | `runner/cmd/fishhawk-runner/fixupresume.go:234` | Runner supply | operator switch: fix-up session resume opt-in |
| `FISHHAWK_FORGE_WRITES` | `runner/cmd/fishhawk-runner/forgewrites.go:158` | Runner supply | `deny` refuses forge writes from this runner process |
| `FISHHAWK_GATE_BUILD` | `runner/cmd/fishhawk-runner/gateisolation.go:560` | Runner supply | gate image build policy |
| `FISHHAWK_GATE_CACHE` | `runner/cmd/fishhawk-runner/gateisolation.go:564` | Runner supply | gate build-cache mode |
| `FISHHAWK_GATE_DOCKER_CONFIG` | `runner/cmd/fishhawk-runner/gateisolation.go:583` | Runner supply | Docker config directory for gate pulls |
| `FISHHAWK_GATE_IMAGE_ALLOWLIST` | `runner/cmd/fishhawk-runner/gateisolation.go:556` | Runner supply | gate image allow-list |
| `FISHHAWK_GATE_ISOLATION` | `runner/cmd/fishhawk-runner/gateisolation.go:537` | Runner supply | gate isolation mode selection |
| `FISHHAWK_HOST_CAPACITY` | `backend/internal/mcpserver/hostcapacity.go:74` | Runner supply | declared host capacity (heartbeat) |
| `FISHHAWK_HOST_DISPATCH_STATE_DIR` | `backend/cmd/fishhawk-mcp/host_dispatch.go:79` | Runner supply | host-dispatch state directory |
| `FISHHAWK_HOST_GROUP_LIMITS` | `backend/internal/mcpserver/hostcapacity.go:127` | Runner supply | declared host group limits (heartbeat) |
| `FISHHAWK_HOST_IMPLEMENT_LIMIT` | `backend/internal/mcpserver/hostcapacity.go:104` | Runner supply | declared host implement limit (heartbeat) |
| `FISHHAWK_HOST_LABEL` | `backend/internal/mcpserver/hostlabel.go:71` | Runner supply | host label of the dispatcher |
| `FISHHAWK_IMPLEMENT_SIGNAL_SANDBOX` | `runner/cmd/fishhawk-runner/implementsandbox.go:99` | Runner supply | implement signal-sandbox posture |
| `FISHHAWK_LINEAGE_SEED_FROM_HEAD` | `runner/cmd/fishhawk-runner/worktree.go:383` | Runner supply | operator switch: seed worktree lineage from HEAD |
| `FISHHAWK_MCP_ALLOWED_ROOTS` | `backend/cmd/fishhawk-mcp/host_dispatch.go:149` | Runner supply | checkout roots the local MCP process accepts |
| `FISHHAWK_MCP_SHIM_STATE_DIR` | `backend/cmd/fishhawk-mcp-shim/state.go:99` | Runner supply | MCP shim state directory |
| `FISHHAWK_ORPHAN_SWEEP` | `runner/cmd/fishhawk-runner/orphansweep.go:87` | Runner supply | operator switch: orphan sweep on or off |
| `FISHHAWK_RUNNER_BIN` | `backend/internal/mcpserver/run_stage.go:1324`, `cli/cmd/fishhawk/runner.go:142` | Runner supply | runner binary the MCP process and the `fishhawk` CLI spawn |
| `FISHHAWK_STAGE_PORT_POOL` | `runner/cmd/fishhawk-runner/acceptancestageenv.go:78` | Runner supply | port pool for per-stage acceptance environments |

## Server configuration

Rows marked `seed (D5)` are the single-account seeds Appendix A names. Its
`FISHHAWKD_ACCEPTANCE_SPEC_PROVISIONER_REPOS` seed has no Go reader at
`e1754a9c6`, so it has no row. The ops monitor's host probes observe a
colocated runner host and apply only when the resolved deployment is `local`.

| Name | Reader | Owner | Controls |
|---|---|---|---|
| `FISHHAWKD_ADDR` | `backend/cmd/fishhawkd/serve.go:1916` | Server configuration | listen address (flag `--addr`) |
| `FISHHAWKD_ALERT_REPLAY_WINDOW` | `backend/cmd/fishhawkd/serve.go:2169` | Server configuration | timestamp tolerance of the alert ingress (flag `--alert-replay-window`) |
| `FISHHAWKD_ALERT_SOURCES_FILE` | `backend/cmd/fishhawkd/serve.go:2166` | Server configuration, seed (D5) | alert sources the alert ingress accepts (flag `--alert-sources-file`) |
| `FISHHAWKD_ANTHROPIC_API_KEY` | `backend/cmd/fishhawkd/serve.go:2273` | Server configuration | Anthropic API key for plan-review agent invocations (flag `--anthropic-api-key`) |
| `FISHHAWKD_ANTIGRAVITY_BINARY` | `backend/cmd/fishhawkd/serve.go:2366` | Server configuration | executable name or path for the Antigravity reviewer CLI (flag `--antigravity-reviewer-binary`) |
| `FISHHAWKD_ANTIGRAVITY_MODEL` | `backend/cmd/fishhawkd/serve.go:2369` | Server configuration | model the Antigravity reviewer runs, passed to `agy --model` (flag `--antigravity-reviewer-model`) |
| `FISHHAWKD_ANTIGRAVITY_REASONING_EFFORT` | `backend/cmd/fishhawkd/serve.go:2372` | Server configuration | reasoning effort passed to the Antigravity reviewer via `agy --effort` (flag `--antigravity-reviewer-effort`) |
| `FISHHAWKD_AUTO_START_RUNNER_KIND` | `backend/cmd/fishhawkd/serve.go:2163` | Server configuration, seed (D5) | runner_kind both auto-start paths mint runs with (flag `--auto-start-runner-kind`) |
| `FISHHAWKD_CODEX_BINARY` | `backend/cmd/fishhawkd/serve.go:2291` | Server configuration | executable name or path for the Codex reviewer CLI (flag `--codex-reviewer-binary`) |
| `FISHHAWKD_CODEX_MODEL` | `backend/cmd/fishhawkd/serve.go:2294` | Server configuration | model the Codex reviewer runs, passed to `codex exec --model`, and recorded for its invocations (flag `--codex-reviewer-model`) |
| `FISHHAWKD_CODEX_REASONING_EFFORT` | `backend/cmd/fishhawkd/serve.go:2297` | Server configuration | reasoning effort passed to the Codex reviewer (flag `--codex-reviewer-effort`) |
| `FISHHAWKD_DATABASE_URL` | `backend/cmd/fishhawkd/account.go:38` | Server configuration | postgres URL (flag `--db`) |
| `FISHHAWKD_DEFAULT_HOST_CAPACITY` | `backend/cmd/fishhawkd/serve.go:2345` | Server configuration | host capacity when no fresh heartbeat declares one (flag `--default-host-capacity`) |
| `FISHHAWKD_DEFAULT_HOST_GROUP_LIMITS` | `backend/cmd/fishhawkd/serve.go:2623` | Server configuration | host group limits when no fresh heartbeat declares them |
| `FISHHAWKD_DEFAULT_HOST_IMPLEMENT_LIMIT` | `backend/cmd/fishhawkd/serve.go:2354` | Server configuration | host implement limit when no fresh heartbeat declares one (flag `--default-host-implement-limit`) |
| `FISHHAWKD_ENABLE_ANTIGRAVITY_REVIEWER` | `backend/cmd/fishhawkd/serve.go:2363` | Server configuration | opt-in Antigravity plan review (flag `--enable-antigravity-reviewer`) |
| `FISHHAWKD_ENABLE_CAMPAIGN_DRIVER` | `backend/cmd/fishhawkd/serve.go:2139` | Server configuration | start the campaign-driver ticker (flag `--enable-campaign-driver`) |
| `FISHHAWKD_ENABLE_CHILD_COMPLETION_SWEEPER` | `backend/cmd/fishhawkd/serve.go:2133` | Server configuration | start the child-completion sweeper (flag `--enable-child-completion-sweeper`) |
| `FISHHAWKD_ENABLE_CODEX_REVIEWER` | `backend/cmd/fishhawkd/serve.go:2288` | Server configuration | opt-in Codex plan review (flag `--enable-codex-reviewer`) |
| `FISHHAWKD_ENABLE_DEPLOY_RECONCILER` | `backend/cmd/fishhawkd/serve.go:2115` | Server configuration | start the deploy reconciler (flag `--enable-deploy-reconciler`) |
| `FISHHAWKD_ENABLE_DISPATCH_WATCHDOG` | `backend/cmd/fishhawkd/serve.go:2075` | Server configuration | start the dispatch watchdog ticker (flag `--enable-dispatch-watchdog`) |
| `FISHHAWKD_ENABLE_INVARIANT_MONITOR` | `backend/cmd/fishhawkd/serve.go:2187` | Server configuration | start the self-consistency invariant monitor (flag `--enable-invariant-monitor`) |
| `FISHHAWKD_ENABLE_LOCAL_CLAUDE_REVIEWER` | `backend/cmd/fishhawkd/serve.go:2279` | Server configuration | opt-in local-mode plan review (flag `--enable-local-claude-reviewer`) |
| `FISHHAWKD_ENABLE_MERGE_OUTCOME_OBSERVER` | `backend/cmd/fishhawkd/serve.go:2121` | Server configuration | start the merge-outcome CI observer (flag `--enable-merge-outcome-observer`) |
| `FISHHAWKD_ENABLE_MERGE_RECONCILER` | `backend/cmd/fishhawkd/serve.go:2109` | Server configuration | start the merge-status reconciler (flag `--enable-merge-reconciler`) |
| `FISHHAWKD_ENABLE_OPS_MONITOR` | `backend/cmd/fishhawkd/serve.go:2193` | Server configuration | start the host and process health monitor (flag `--enable-ops-monitor`) |
| `FISHHAWKD_ENABLE_REACTION_POLLER` | `backend/cmd/fishhawkd/serve.go:2097` | Server configuration | start the reaction-polling worker (flag `--enable-reaction-poller`) |
| `FISHHAWKD_ENABLE_SCHEDULER` | `backend/cmd/fishhawkd/serve.go:2151` | Server configuration | start the workflow scheduler (flag `--enable-scheduler`) |
| `FISHHAWKD_ENABLE_SLA_TIMER` | `backend/cmd/fishhawkd/serve.go:2066` | Server configuration | start the approval SLA timeout ticker (flag `--enable-sla-timer`) |
| `FISHHAWKD_ENABLE_STALL_WATCH` | `backend/cmd/fishhawkd/serve.go:2085` | Server configuration | start the stall watch ticker (flag `--enable-stall-watch`) |
| `FISHHAWKD_EXTERNAL_URL` | `backend/cmd/fishhawkd/serve.go:2270` | Server configuration | operator-facing root URL used in links (flag `--external-url`) |
| `FISHHAWKD_GEMINI_API_KEY` | `backend/cmd/fishhawkd/serve.go:2375` | Server configuration | Gemini API key forwarded as GEMINI_API_KEY to the Antigravity reviewer subprocess (flag `--gemini-api-key`) |
| `FISHHAWKD_GITHUB_API_URL` | `backend/cmd/fishhawkd/serve.go:1991` | Server configuration | GitHub REST + App API base URL (flag `--github-api-url`) |
| `FISHHAWKD_GITHUB_APP_ID` | `backend/cmd/fishhawkd/serve.go:1976` | Server configuration | GitHub App numeric ID (flag `--github-app-id`) |
| `FISHHAWKD_GITHUB_APP_PRIVATE_KEY_FILE` | `backend/cmd/fishhawkd/serve.go:1979` | Server configuration | path to the GitHub App's PEM-encoded RSA private key (flag `--github-app-private-key-file`) |
| `FISHHAWKD_GITHUB_INSTALLATION_HOST_ALLOWLIST` | `backend/cmd/fishhawkd/serve.go:2000` | Server configuration | optional comma-separated allowlist of hosts the per-installation (flag `--github-installation-host-allowlist`) |
| `FISHHAWKD_GITHUB_UPLOAD_URL` | `backend/cmd/fishhawkd/serve.go:1994` | Server configuration | GitHub release-asset upload host (flag `--github-upload-url`) |
| `FISHHAWKD_GITHUB_WEBHOOK_SECRET` | `backend/cmd/fishhawkd/serve.go:1941` | Server configuration | shared secret GitHub uses to HMAC-sign webhook deliveries (flag `--github-webhook-secret`) |
| `FISHHAWKD_GITLAB_BASE_URL` | `backend/cmd/fishhawkd/serve.go:2047` | Server configuration | GitLab instance base URL (flag `--gitlab-base-url`) |
| `FISHHAWKD_GITLAB_DEVICE_CLIENT_ID` | `backend/cmd/fishhawkd/serve.go:2246` | Server configuration | client_id of a NON-Confidential GitLab application for the RFC 8628 device flow (flag `--gitlab-device-client-id`) |
| `FISHHAWKD_GITLAB_INSTALLATION_HOST_ALLOWLIST` | `backend/cmd/fishhawkd/serve.go:2057` | Server configuration | optional comma-separated allowlist of hosts the per-installation GitLab (flag `--gitlab-installation-host-allowlist`) |
| `FISHHAWKD_GITLAB_OAUTH_CALLBACK_URL` | `backend/cmd/fishhawkd/serve.go:2234` | Server configuration | public URL of /v0/auth/gitlab/callback (flag `--gitlab-oauth-callback-url`) |
| `FISHHAWKD_GITLAB_OAUTH_CLIENT_ID` | `backend/cmd/fishhawkd/serve.go:2228` | Server configuration | GitLab OAuth application client_id for sign-in (flag `--gitlab-oauth-client-id`) |
| `FISHHAWKD_GITLAB_OAUTH_CLIENT_SECRET` | `backend/cmd/fishhawkd/serve.go:2231` | Server configuration | GitLab OAuth application client_secret (flag `--gitlab-oauth-client-secret`) |
| `FISHHAWKD_GITLAB_TOKEN` | `backend/cmd/fishhawkd/serve.go:2050` | Server configuration | GitLab access token for PRIVATE-TOKEN auth (flag `--gitlab-token`) |
| `FISHHAWKD_GITLAB_WEBHOOK_SECRET` | `backend/cmd/fishhawkd/serve.go:1944` | Server configuration | secret token GitLab sends VERBATIM in X-Gitlab-Token (flag `--gitlab-webhook-secret`) |
| `FISHHAWKD_HANDOFF_SECRET` | `backend/cmd/fishhawkd/serve.go:2265` | Server configuration | HMAC-SHA256 key this cell shares with the directory plane to verify signed handoffs (flag `--handoff-secret`) |
| `FISHHAWKD_HOME_REGION` | `backend/cmd/fishhawkd/serve.go:2259` | Server configuration | the region THIS cell serves (flag `--home-region`) |
| `FISHHAWKD_IMPLEMENT_MODEL_DEFAULT` | `backend/cmd/fishhawkd/serve.go:2407` | Server configuration | deployment default implement model (flag `--implement-model-default`) |
| `FISHHAWKD_ISSUE_SET_RESOLUTION_BUDGET` | `backend/cmd/fishhawkd/serve.go:2334` | Server configuration | time budget of issue-set dependency resolution (flag `--issue-set-resolution-budget`) |
| `FISHHAWKD_JIRA_API_TOKEN` | `backend/cmd/fishhawkd/serve.go:2044` | Server configuration | Jira API token for HTTP Basic auth (flag `--jira-api-token`) |
| `FISHHAWKD_JIRA_BASE_URL` | `backend/cmd/fishhawkd/serve.go:2038` | Server configuration | Jira Cloud instance base URL (flag `--jira-base-url`) |
| `FISHHAWKD_JIRA_EMAIL` | `backend/cmd/fishhawkd/serve.go:2041` | Server configuration | Jira account email for HTTP Basic auth (flag `--jira-email`) |
| `FISHHAWKD_LOCAL_CLAUDE_BINARY` | `backend/cmd/fishhawkd/serve.go:2282` | Server configuration | executable name or path for the local-mode `claude` CLI (flag `--local-claude-binary`) |
| `FISHHAWKD_LOCAL_CLAUDE_MODEL` | `backend/cmd/fishhawkd/serve.go:2285` | Server configuration | model the local-mode `claude` CLI uses for plan review (flag `--local-claude-model`) |
| `FISHHAWKD_MAX_PARALLEL_CHILDREN` | `backend/cmd/fishhawkd/serve.go:2401` | Server configuration | default cap on concurrently dispatched child runs (flag `--max-parallel-children`) |
| `FISHHAWKD_MCP_ALLOWED_ROOTS` | `backend/cmd/fishhawkd/serve.go:1904` | Server configuration | checkout roots the `/mcp` route accepts (flag `--mcp-allowed-roots`) |
| `FISHHAWKD_MCP_RESPONSE_BUDGET_BYTES` | `backend/internal/mcpserver/bound.go:101` | Server configuration | byte budget of bounded MCP responses |
| `FISHHAWKD_MCP_ROUTE` | `backend/cmd/fishhawkd/serve.go:1920` | Server configuration | whether to serve the bearer-authenticated MCP surface at /mcp (flag `--mcp-route`) |
| `FISHHAWKD_MCP_RUN_STATUS_BUDGET_BYTES` | `backend/internal/mcpserver/bound.go:101` | Server configuration | byte budget of the MCP run-status response |
| `FISHHAWKD_MERGE_CANDIDATE_TRANSFER` | `backend/cmd/fishhawkd/serve.go:2172` | Server configuration | ADR-096 merge-candidate verdict transfer across an independent clean base advance (flag `--merge-candidate-transfer`) |
| `FISHHAWKD_MERGE_QUEUE_APPROVAL_WAIT` | `backend/cmd/fishhawkd/serve.go:2175` | Server configuration | ADR-112 R3 head-of-line approval wait (flag `--merge-queue-approval-wait`) |
| `FISHHAWKD_MERGE_QUEUE_GATE_WAIT` | `backend/cmd/fishhawkd/serve.go:2178` | Server configuration | ADR-112 A3.2 merge-gate window (flag `--merge-queue-gate-wait`) |
| `FISHHAWKD_MERGE_WINDOW_OPEN_BOUND` | `backend/cmd/fishhawkd/serve.go:2184` | Server configuration | ADR-156 operator merge window open bound (flag `--merge-window-open-bound`) |
| `FISHHAWKD_MERGE_WINDOW_WAIT_BOUND` | `backend/cmd/fishhawkd/serve.go:2181` | Server configuration | ADR-156 operator merge window wait bound (flag `--merge-window-wait-bound`) |
| `FISHHAWKD_MODELS_REFRESH_INTERVAL` | `backend/cmd/fishhawkd/serve.go:2455` | Server configuration | model-list refresh interval (flag `--models-refresh-interval`) |
| `FISHHAWKD_MODELS_STALENESS_THRESHOLD` | `backend/cmd/fishhawkd/serve.go:2460` | Server configuration | model-list staleness threshold (flag `--models-staleness-threshold`) |
| `FISHHAWKD_MODEL_API_KEY` | `backend/cmd/fishhawkd/serve.go:2308` | Server configuration | API key presented to --model-base-url (flag `--model-api-key`) |
| `FISHHAWKD_MODEL_BASE_URL` | `backend/cmd/fishhawkd/serve.go:2303` | Server configuration | region-scoped inference endpoint for the Anthropic SDK reviewer (flag `--model-base-url`) |
| `FISHHAWKD_NOTIFY_EMAIL_FROM` | `backend/internal/pushnotify/email.go:49` | Server configuration, seed (D5) | email notification sender |
| `FISHHAWKD_NOTIFY_EMAIL_PASSWORD` | `backend/internal/pushnotify/email.go:49` | Server configuration, seed (D5) | email notification SMTP password |
| `FISHHAWKD_NOTIFY_EMAIL_SMTP_ADDR` | `backend/internal/pushnotify/email.go:49` | Server configuration, seed (D5) | email notification SMTP address |
| `FISHHAWKD_NOTIFY_EMAIL_STARTTLS` | `backend/internal/pushnotify/email.go:49` | Server configuration, seed (D5) | email notification STARTTLS |
| `FISHHAWKD_NOTIFY_EMAIL_TO` | `backend/internal/pushnotify/email.go:49` | Server configuration, seed (D5) | email notification recipient |
| `FISHHAWKD_NOTIFY_EMAIL_USERNAME` | `backend/internal/pushnotify/email.go:49` | Server configuration, seed (D5) | email notification SMTP user |
| `FISHHAWKD_NOTIFY_SLACK_WEBHOOK_URL` | `backend/internal/pushnotify/slack.go:24` | Server configuration, seed (D5) | Slack notification webhook |
| `FISHHAWKD_NOTIFY_WEBHOOK_SECRET` | `backend/internal/pushnotify/webhook.go:53` | Server configuration, seed (D5) | webhook notification signing secret |
| `FISHHAWKD_NOTIFY_WEBHOOK_URL` | `backend/internal/pushnotify/webhook.go:52` | Server configuration, seed (D5) | webhook notification URL |
| `FISHHAWKD_OAUTH_ACCESS_TOKEN_TTL` | `backend/cmd/fishhawkd/serve.go:1933` | Server configuration | access-token lifetime for the OAuth AS (flag `--oauth-access-token-ttl`) |
| `FISHHAWKD_OAUTH_AUTHORIZE_URL` | `backend/cmd/fishhawkd/serve.go:2003` | Server configuration | GitHub OAuth authorize URL (flag `--oauth-authorize-url`) |
| `FISHHAWKD_OAUTH_CALLBACK_URL` | `backend/cmd/fishhawkd/serve.go:2217` | Server configuration | public URL of /v0/auth/github/callback (flag `--oauth-callback-url`) |
| `FISHHAWKD_OAUTH_CIMD_GLOBAL_RATE_BURST` | `backend/cmd/fishhawkd/serve.go:219` | Server configuration | GLOBAL burst for the OAuth CIMD limiter (flag `--oauth-cimd-global-rate-burst`) |
| `FISHHAWKD_OAUTH_CIMD_GLOBAL_RATE_INTERVAL` | `backend/cmd/fishhawkd/serve.go:221` | Server configuration | GLOBAL refill interval for the OAuth CIMD limiter (flag `--oauth-cimd-global-rate-interval`) |
| `FISHHAWKD_OAUTH_CIMD_RATE_BURST` | `backend/cmd/fishhawkd/serve.go:215` | Server configuration | per-source burst for the OAuth CIMD outbound-fetch limiter (flag `--oauth-cimd-rate-burst`) |
| `FISHHAWKD_OAUTH_CIMD_RATE_INTERVAL` | `backend/cmd/fishhawkd/serve.go:217` | Server configuration | per-source refill interval for the OAuth CIMD limiter (flag `--oauth-cimd-rate-interval`) |
| `FISHHAWKD_OAUTH_CLIENT_ID` | `backend/cmd/fishhawkd/serve.go:2211` | Server configuration | GitHub OAuth App client_id for the /v0/auth/* sign-in flow (flag `--oauth-client-id`) |
| `FISHHAWKD_OAUTH_CLIENT_SECRET` | `backend/cmd/fishhawkd/serve.go:2214` | Server configuration | GitHub OAuth App client_secret (flag `--oauth-client-secret`) |
| `FISHHAWKD_OAUTH_CODE_TTL` | `backend/cmd/fishhawkd/serve.go:1931` | Server configuration | authorization-code lifetime for the OAuth AS (flag `--oauth-code-ttl`) |
| `FISHHAWKD_OAUTH_ISSUER` | `backend/cmd/fishhawkd/serve.go:1926` | Server configuration | issuer of the OAuth 2.1 authorization server (flag `--oauth-issuer`) |
| `FISHHAWKD_OAUTH_ORGS_URL` | `backend/cmd/fishhawkd/serve.go:2012` | Server configuration | GitHub OAuth user-orgs URL (flag `--oauth-orgs-url`) |
| `FISHHAWKD_OAUTH_REDIRECT_AFTER_LOGIN` | `backend/cmd/fishhawkd/serve.go:2220` | Server configuration | URL the callback handler redirects to on successful sign-in (flag `--oauth-redirect-after-login`) |
| `FISHHAWKD_OAUTH_REFRESH_TOKEN_TTL` | `backend/cmd/fishhawkd/serve.go:1935` | Server configuration | refresh-token lifetime for the OAuth AS (flag `--oauth-refresh-token-ttl`) |
| `FISHHAWKD_OAUTH_REQUIRE_LOOPBACK` | `backend/cmd/fishhawkd/serve.go:228` | Server configuration | code-enforced loopback gate for the OAuth AS (flag `--oauth-require-loopback`) |
| `FISHHAWKD_OAUTH_RESOURCE` | `backend/cmd/fishhawkd/serve.go:1929` | Server configuration | RFC 8707 resource identifier the AS mints token audiences for (flag `--oauth-resource`) |
| `FISHHAWKD_OAUTH_TOKEN_URL` | `backend/cmd/fishhawkd/serve.go:2006` | Server configuration | GitHub OAuth token URL (flag `--oauth-token-url`) |
| `FISHHAWKD_OAUTH_USER_URL` | `backend/cmd/fishhawkd/serve.go:2009` | Server configuration | GitHub OAuth user-profile URL (flag `--oauth-user-url`) |
| `FISHHAWKD_OIDC_AUDIENCE` | `backend/cmd/fishhawkd/serve.go:2205` | Server configuration | GitHub Actions OIDC audience the signing-key endpoint requires (flag `--oidc-audience`) |
| `FISHHAWKD_OIDC_JWKS_URL` | `backend/cmd/fishhawkd/serve.go:2208` | Server configuration | override the JWKS URL (flag `--oidc-jwks-url`) |
| `FISHHAWKD_OPENAI_API_KEY` | `backend/cmd/fishhawkd/serve.go:2300` | Server configuration | OpenAI API key forwarded as OPENAI_API_KEY to the Codex reviewer subprocess (flag `--openai-api-key`) |
| `FISHHAWKD_OPERATOR_MIN_PERMISSION` | `backend/cmd/fishhawkd/serve.go:2254` | Server configuration, seed (D5) | minimum permission on the operator repository (flag `--operator-min-permission`) |
| `FISHHAWKD_OPERATOR_REPO` | `backend/cmd/fishhawkd/serve.go:2249` | Server configuration, seed (D5) | repository whose permission gates OAuth token minting (flag `--oauth-operator-repo`) |
| `FISHHAWKD_OPS_MONITOR_AMENDMENT_LOOKBACK` | `backend/cmd/fishhawkd/ops_monitor.go:143` | Server configuration | how far back the amendment probe scans (flag `--ops-monitor-amendment-lookback`) |
| `FISHHAWKD_OPS_MONITOR_AMENDMENT_WARN_LEAD` | `backend/cmd/fishhawkd/ops_monitor.go:139` | Server configuration | the amendment_window probe fires once a pending amendment's age exceeds the window minus this lead (flag `--ops-monitor-amendment-warn-lead`) |
| `FISHHAWKD_OPS_MONITOR_AMENDMENT_WINDOW` | `backend/cmd/fishhawkd/ops_monitor.go:135` | Server configuration | scope-amendment decision window the amendment_window probe measures against (flag `--ops-monitor-amendment-window`) |
| `FISHHAWKD_OPS_MONITOR_CONTAINERS_MAX` | `backend/cmd/fishhawkd/ops_monitor.go:167` | Server configuration | gate-container count threshold of the workload probe (flag `--ops-monitor-containers-max`) |
| `FISHHAWKD_OPS_MONITOR_CONTAINERS_MEM_PCT` | `backend/cmd/fishhawkd/ops_monitor.go:171` | Server configuration | gate-container memory threshold of the workload probe (flag `--ops-monitor-containers-mem-pct`) |
| `FISHHAWKD_OPS_MONITOR_CRITICAL_SWAP_PCT` | `backend/cmd/fishhawkd/ops_monitor.go:159` | Server configuration | critical swap threshold of the memory probe (flag `--ops-monitor-critical-swap-pct`) |
| `FISHHAWKD_OPS_MONITOR_DEPLOYMENT` | `backend/cmd/fishhawkd/ops_monitor.go:105` | Server configuration | where fishhawkd runs relative to its runners (flag `--ops-monitor-deployment`) |
| `FISHHAWKD_OPS_MONITOR_DISK_MIN_FREE_GB` | `backend/cmd/fishhawkd/ops_monitor.go:118` | Server configuration | disk probe floor in GiB of free space (flag `--ops-monitor-disk-min-free-gb`) |
| `FISHHAWKD_OPS_MONITOR_DISK_PATH` | `backend/cmd/fishhawkd/ops_monitor.go:115` | Server configuration | path whose free space the disk probe measures (colocated runner host) (flag `--ops-monitor-disk-path`) |
| `FISHHAWKD_OPS_MONITOR_DISPATCH_HOLD` | `backend/cmd/fishhawkd/ops_monitor.go:182` | Server configuration | interim dispatch hold under memory pressure (flag `--ops-monitor-dispatch-hold`) |
| `FISHHAWKD_OPS_MONITOR_GOCACHE_DIR` | `backend/cmd/fishhawkd/ops_monitor.go:121` | Server configuration | Go build cache the gocache probe samples (colocated runner host) (flag `--ops-monitor-gocache-dir`) |
| `FISHHAWKD_OPS_MONITOR_GOCACHE_MAX_GB` | `backend/cmd/fishhawkd/ops_monitor.go:125` | Server configuration | gocache probe ceiling in GiB for the sampled cache estimate (flag `--ops-monitor-gocache-max-gb`) |
| `FISHHAWKD_OPS_MONITOR_HOLDER_MIN_PCT` | `backend/cmd/fishhawkd/ops_monitor.go:163` | Server configuration | memory share that names a process as a contributor (flag `--ops-monitor-holder-min-pct`) |
| `FISHHAWKD_OPS_MONITOR_HOST_LABEL` | `backend/cmd/fishhawkd/ops_monitor.go:189` | Server configuration | host label whose memory the probe measures (colocated runner host) (flag `--ops-monitor-host-label`) |
| `FISHHAWKD_OPS_MONITOR_INTERVAL` | `backend/cmd/fishhawkd/ops_monitor.go:102` | Server configuration | ops monitor sweep interval (flag `--ops-monitor-interval`) |
| `FISHHAWKD_OPS_MONITOR_LOAD_FACTOR` | `backend/cmd/fishhawkd/ops_monitor.go:128` | Server configuration | load threshold as a factor of the core count (flag `--ops-monitor-load-factor`) |
| `FISHHAWKD_OPS_MONITOR_MEM_AVAILABLE_MIN_PCT` | `backend/cmd/fishhawkd/ops_monitor.go:155` | Server configuration | available-memory threshold of the memory probe (flag `--ops-monitor-mem-available-min-pct`) |
| `FISHHAWKD_OPS_MONITOR_NOTIFY_ISSUE` | `backend/cmd/fishhawkd/ops_monitor.go:131` | Server configuration, seed (D5) | issue the ops monitor comments on (flag `--ops-monitor-notify-issue`) |
| `FISHHAWKD_OPS_MONITOR_QUIET_WINDOW` | `backend/cmd/fishhawkd/ops_monitor.go:112` | Server configuration | repeat-notification suppression window (flag `--ops-monitor-quiet-window`) |
| `FISHHAWKD_OPS_MONITOR_SWAP_ENTER_PCT` | `backend/cmd/fishhawkd/ops_monitor.go:147` | Server configuration | swap threshold that trips memory pressure (flag `--ops-monitor-swap-enter-pct`) |
| `FISHHAWKD_OPS_MONITOR_SWAP_EXIT_PCT` | `backend/cmd/fishhawkd/ops_monitor.go:151` | Server configuration | swap threshold that clears memory pressure (flag `--ops-monitor-swap-exit-pct`) |
| `FISHHAWKD_PLAN_REVIEW_MAX_RETRIES` | `backend/cmd/fishhawkd/serve.go:2318` | Server configuration | reviewer retry budget (flag `--plan-review-max-retries`) |
| `FISHHAWKD_PLAN_REVIEW_MAX_TOKENS` | `backend/cmd/fishhawkd/serve.go:2315` | Server configuration | maximum tokens for plan-review agent responses (flag `--plan-review-max-tokens`) |
| `FISHHAWKD_PLAN_REVIEW_MODEL` | `backend/cmd/fishhawkd/serve.go:2276` | Server configuration | Anthropic model to use for plan-review agent invocations (flag `--plan-review-model`) |
| `FISHHAWKD_PLAN_REVIEW_TIMEOUT` | `backend/cmd/fishhawkd/serve.go:2324` | Server configuration | floor of the review time budget (flag `--plan-review-timeout`) |
| `FISHHAWKD_PRECEDENT_DIVERGENCE_CLASSES` | `backend/cmd/fishhawkd/serve.go:1479` | Server configuration | precedent-divergence classes |
| `FISHHAWKD_PRECEDENT_DIVERGENCE_ENABLED` | `backend/cmd/fishhawkd/serve.go:1447` | Server configuration | precedent-divergence detector enable |
| `FISHHAWKD_PRECEDENT_DIVERGENCE_MIN_AGREEMENT` | `backend/cmd/fishhawkd/serve.go:1463` | Server configuration | precedent-divergence agreement floor |
| `FISHHAWKD_PRECEDENT_DIVERGENCE_MIN_DECISIONS` | `backend/cmd/fishhawkd/serve.go:1455` | Server configuration | precedent-divergence decision floor |
| `FISHHAWKD_PRECEDENT_DIVERGENCE_WINDOW` | `backend/cmd/fishhawkd/serve.go:1471` | Server configuration | precedent-divergence window |
| `FISHHAWKD_PROJECTS_TOKEN` | `backend/cmd/fishhawkd/serve.go:1982` | Server configuration | optional user PAT/UAT with the `project` scope (flag `--projects-token`) |
| `FISHHAWKD_REPO_ACL_TTL` | `backend/cmd/fishhawkd/serve.go:2072` | Server configuration | freshness window for a mirrored per-identity forge repo permission (flag `--repo-acl-ttl`) |
| `FISHHAWKD_REVIEWER_ENV_PASSTHROUGH` | `backend/cmd/fishhawkd/serve.go:2390` | Server configuration | environment names passed to review adapters (flag `--reviewer-env-passthrough`) |
| `FISHHAWKD_REVIEW_BUDGET_CAP` | `backend/cmd/fishhawkd/serve.go:2373` | Server configuration | hard ceiling on the size-aware review budget (flag `--review-budget-cap`) |
| `FISHHAWKD_REVIEW_BUDGET_PER_KB` | `backend/cmd/fishhawkd/serve.go:2329` | Server configuration | per-KB allowance added to the review-budget floor per kilobyte of prompt (flag `--review-budget-per-kb`) |
| `FISHHAWKD_REVIEW_GROUNDING` | `backend/cmd/fishhawkd/serve.go:2377` | Server configuration | ground plan-/implement-review agents against an exported read-only source tree (flag `--review-grounding`) |
| `FISHHAWKD_REVIEW_RESOLUTION` | `backend/cmd/fishhawkd/serve.go:2130` | Server configuration | deployment-level review-gate resolution provider (flag `--review-resolution`) |
| `FISHHAWKD_S3_BUCKET` | `backend/cmd/fishhawkd/serve.go:1946` | Server configuration | S3 bucket for trace bundle storage (flag `--s3-bucket`) |
| `FISHHAWKD_S3_ENDPOINT` | `backend/cmd/fishhawkd/serve.go:1974` | Server configuration | override the S3 endpoint (flag `--s3-endpoint`) |
| `FISHHAWKD_S3_REGION` | `backend/cmd/fishhawkd/serve.go:1972` | Server configuration | AWS region for the trace bundle bucket (flag `--s3-region`) |
| `FISHHAWKD_SCHEDULER_REPOS` | `backend/cmd/fishhawkd/serve.go:2157` | Server configuration, seed (D5) | repositories whose specs the scheduler reads (flag `--scheduler-repos`) |
| `FISHHAWKD_SCHEDULER_RUNNER_KIND` | `backend/cmd/fishhawkd/serve.go:2160` | Server configuration, seed (D5) | runner_kind every scheduled run is created with (flag `--scheduler-runner-kind`) |
| `FISHHAWKD_SINGLE_TENANT_ACCOUNT_KEY` | `backend/cmd/fishhawkd/serve.go:2023` | Server configuration | key of the one implicit single-tenant account (flag `--single-tenant-account-key`) |
| `FISHHAWKD_SINGLE_TENANT_AUTO_JOIN_ROLE` | `backend/cmd/fishhawkd/serve.go:2029` | Server configuration | role granted to members auto-joining the single-tenant account (flag `--single-tenant-auto-join-role`) |
| `FISHHAWKD_SINGLE_TENANT_DISPLAY_NAME` | `backend/cmd/fishhawkd/serve.go:2032` | Server configuration | cosmetic display name for the single-tenant account (flag `--single-tenant-display-name`) |
| `FISHHAWKD_SINGLE_TENANT_GRANULARITY` | `backend/cmd/fishhawkd/serve.go:2026` | Server configuration | tier the single-tenant account key names (flag `--single-tenant-granularity`) |
| `FISHHAWKD_SINGLE_TENANT_PROVIDER` | `backend/cmd/fishhawkd/serve.go:2035` | Server configuration | forge the single-tenant account key belongs to (flag `--single-tenant-provider`) |
| `FISHHAWKD_START_NONCE` | `backend/cmd/fishhawkd/serve.go:1917` | Server configuration | per-start opaque identity token echoed by GET /healthz as start_nonce (flag `--start-nonce`) |
| `FISHHAWKD_WATCH_ALL_STOP_MAX_EXPIRY` | `backend/internal/server/watch_all_stop_bound_flag.go:42` | Server configuration | ADR-151 D5 watch all stop engage expiry bound (flag `--watch-all-stop-max-expiry`, default 24h); a request beyond it is refused, never clamped (Captain D23 A); an empty value is unset |
| `FISHHAWKD_WEB_DIR` | `backend/cmd/fishhawkd/serve.go:2337` | Server configuration | directory with the built Web UI (flag `--web-dir`) |

### One-shot workspace membership flags (#6656)

Under ADR-161 D1 the deployment's database operator owns these
`fishhawkd member` inputs (server configuration). They have no new environment
twins and do not change the environment-only sweep totals.

| Flags | Reader | Purpose |
|---|---|---|
| `--provider`, `--account-key`, `--member-ref`, `--grant-id`, `--revision` | `backend/cmd/fishhawkd/member.go` | Workspace filters and exact grant selection |
| `--role`, `--forge-host`, `--forge-user-id`, `--unbound` | `backend/cmd/fishhawkd/member.go` | Invitation role, independently verified holder or explicit unbound mode |
| `--new-member-ref`, `--renew`, `--replace`, `--acknowledge-login-only` | `backend/cmd/fishhawkd/member.go` | Rename, renewal, replacement or acknowledgement of removal without proof |

`--db` reuses `FISHHAWKD_DATABASE_URL`. Mirror effective `serve` overrides in
the existing GitHub API, upload and OAuth endpoint variables or GitLab base URL
for the [offline commands](deploy/self-hosted.md#managing-workspace-grants).

## Client configuration

The `--adr-ratify` flag has no environment variable and is outside the environment-name counts.

The bare `fishhawk` options in `cli/cmd/fishhawk/overview.go` are client
configuration outside the environment-name counts. `--short` and `--json`
select the output format, `--watch` repeats the check and `--repo` filters the
results. The overview reuses `--backend-url`, `--token` and `--timeout`, with
a 10-second default for `--timeout`.

The `fishhawk inbox` flags in `cli/cmd/fishhawk/inbox.go` are client
configuration outside the environment-name counts. `--repo` qualifies a
reply or filters the list, `--state` filters the list and `--text`, `--reason`,
`--note` and `--yes` control the reply. All three commands reuse the common
`--backend-url`, `--token` and `--timeout` flags.

| Name | Reader | Owner | Controls |
|---|---|---|---|
| `FISHHAWK_API_TOKEN` | `backend/cmd/fishhawk-mcp/main.go:361`, `runner/cmd/fishhawk-runner/specialistjob.go:203` | Client configuration | bearer credential `fishhawk-mcp` presents, and a runner specialist job's fallback bearer |
| `FISHHAWK_BACKEND_URL` | `backend/cmd/fishhawk-distill-corpus/main.go:115`, `backend/cmd/fishhawk-mcp/main.go:360`, `cli/cmd/fishhawk/run.go:65` | Client configuration | backend a client talks to |
| `FISHHAWK_TOKEN` | `backend/cmd/fishhawk-distill-corpus/main.go:116`, `cli/cmd/fishhawk/run.go:68` | Client configuration | bearer credential for `fishhawk-distill-corpus` and the `fishhawk` CLI |
| `FISHHAWK_OAUTH_CLIENT_ID` | `cli/cmd/fishhawk/token.go:183` | Client configuration | OAuth client id for `fishhawk token login` |
| `fishhawk token login --adr-ratify` | `cli/cmd/fishhawk/token.go` | Client configuration | Request only `adr:ratify` during device login and store it separately for the selected provider and backend. Off by default. |

## Secret

| Name | Reader | Owner | Controls |
|---|---|---|---|
| `FISHHAWK_GITLAB_TOKEN` | `runner/cmd/fishhawk-runner/main.go:10476` | Secret | host-wide GitLab push credential of the runner |
| `FISHHAWK_RUNNER_ATTEST_TOKEN` | `runner/cmd/fishhawk-runner/specialistjob.go:201` | Secret | runner credential holding `attest:specialist-jobs` |
| `FISHHAWK_GITHUB_TOKEN` | `cli/cmd/fishhawk/doctor_verify.go:483` (mention) | Secret | GitHub credential name kept out of child environments (deny-lists only) |
| `FISHHAWKD_ANTHROPIC_AUTH_TOKEN` | `backend/internal/agenteval/planreviewdiag.go:300` | Secret | Anthropic OAuth bearer of the live agenteval harnesses; non-test Go reads it only to redact its value |

## Plumbing, test hooks and development toggles

| Name | Reader | Owner | Controls |
|---|---|---|---|
| `FISHHAWK_DIFF_BASE` | `runner/cmd/fishhawk-runner/mergecandidateverify.go:334` (writes) | Plumbing | diff base a merge-candidate pass injects |
| `FISHHAWK_GATE_CONTAINER` | `backend/internal/pgtest/pgtest.go:385` | Plumbing | marker the runner pins inside a gate container |
| `FISHHAWK_GATE_IMAGE_REF` | `runner/internal/gateiso/container.go:630` (writes) | Plumbing | resolved gate image reference passed to the gate |
| `FISHHAWK_PARENT_RUN_ID` | `backend/internal/runnerbackend/gitlabci.go:111` (writes) | Plumbing | parent run id passed to CI pipelines |
| `FISHHAWK_PREVIEW_SHA` | `runner/cmd/fishhawk-runner/previewprobe.go:550` (writes) | Plumbing | head SHA passed to a preview provisioner |
| `FISHHAWK_PREVIEW_TARGET_HOST` | `runner/cmd/fishhawk-runner/previewprobe.go:551` (writes) | Plumbing | target host passed to a preview provisioner |
| `FISHHAWK_REPO` | `backend/internal/server/deploy_trigger.go:174` (writes) | Plumbing | repository passed to the deploy workflow |
| `FISHHAWK_ROLLBACK` | `backend/internal/server/deploy_trigger.go:185` (writes) | Plumbing | rollback flag passed to the deploy workflow |
| `FISHHAWK_ROLLBACK_HANDLE` | `backend/internal/server/deploy_rollback.go:431` (writes) | Plumbing | rollback handle passed to the deploy workflow |
| `FISHHAWK_RUN_AGENT` | `runner/internal/agent/agent.go:520` (writes) | Plumbing | run-agent marker stamped on agent children |
| `FISHHAWK_RUN_ID` | `backend/internal/mcpserver/file_issue.go:216` | Plumbing | run identity passed to children |
| `FISHHAWK_SKIP_INTEGRATION` | `backend/internal/pgtest/pgtest.go:374` | Test hook | skip Postgres integration tests |
| `FISHHAWK_SLICE_REACH_HELPER_B64` | `runner/cmd/fishhawk-runner/slicereachcontainer.go:101` (writes) | Plumbing | slice-reach helper payload |
| `FISHHAWK_SLICE_REACH_NONCE` | `runner/cmd/fishhawk-runner/slicereachhelper/main.go:123` | Plumbing | slice-reach result nonce |
| `FISHHAWK_STAGE` | `backend/internal/runnerbackend/gitlabci.go:105` (writes) | Plumbing | stage name passed to CI pipelines |
| `FISHHAWK_STAGE_ID` | `backend/internal/runnerbackend/gitlabci.go:103` (writes) | Plumbing | stage identity passed to children |
| `FISHHAWK_STAGE_NAMESPACE` | `runner/internal/stageenv/stageenv.go:263` (writes) | Plumbing | per-stage namespace |
| `FISHHAWK_STAGE_PORT_BASE` | `runner/internal/stageenv/stageenv.go:262` (writes) | Plumbing | per-stage port base |
| `FISHHAWK_TEST_P` | `runner/internal/gateiso/resources.go:240` (writes) | Plumbing | derived `go test -p` value for the gate |
| `FISHHAWK_TEST_PG_URL` | `backend/internal/pgtest/pgtest.go:378` | Test hook | external test Postgres URL |
| `FISHHAWK_TEST_TIME_SCALE` | `backend/internal/timescale/timescale.go:63` | Test hook | test clock scale |
| `FISHHAWK_VERIFY_ABSORB_NONCE` | `runner/cmd/fishhawk-runner/main.go:6703` (writes) | Plumbing | per-gate attest nonce |
| `FISHHAWK_VERIFY_LOCK_OWNER` | `runner/cmd/fishhawk-runner/verifyscope.go:183` (writes) | Plumbing | verify lock owner identity |
| `FISHHAWK_VERIFY_LOCK_PATH` | `runner/cmd/fishhawk-runner/verifyscope.go:206` (writes) | Plumbing | verify lock path |
| `FISHHAWK_VERIFY_PACKAGES` | `runner/cmd/fishhawk-runner/verifyscope.go:171` (writes) | Plumbing | scoped verify package list |
| `FISHHAWK_WORKFLOW_ID` | `backend/internal/runnerbackend/gitlabci.go:104` (writes) | Plumbing | workflow id passed to CI pipelines |
| `FISHHAWK_AGENTEVAL_DIAG_DIR` | `backend/internal/agenteval/planreviewdiag.go:272` | Test hook | agenteval harness input |
| `FISHHAWK_AGENTEVAL_PLANREVIEW_ARMS` | `backend/internal/agenteval/planreviewevidence.go:735` | Test hook | agenteval harness input |
| `FISHHAWK_AGENTEVAL_PLANREVIEW_CASES` | `backend/internal/agenteval/planreviewdiag.go:171` | Test hook | agenteval harness input |
| `FISHHAWK_AGENTEVAL_PLANREVIEW_PIN_REASON` | `backend/internal/agenteval/planreviewevidence.go:888` (mention) | Test hook | agenteval harness input |
| `FISHHAWK_AGENTEVAL_PLANREVIEW_RECORD` | `backend/internal/agenteval/planreviewevidence.go:1009` (mention) | Test hook | agenteval harness input |
| `FISHHAWK_AGENTEVAL_PLANREVIEW_TRIALS` | `backend/internal/agenteval/planreviewdiag.go:185` | Test hook | agenteval harness input |
| `FISHHAWKD_DEV_FIXTURES` | `backend/cmd/fishhawkd/serve.go:1949` | Development toggle | loopback-only seeded-fixture routes (flag `--dev-fixtures`) |
| `FISHHAWKD_DEV_STUB_FORGE` | `backend/cmd/fishhawkd/serve.go:1958` | Development toggle | in-process stub forge (flag `--dev-stub-forge`) |
| `FISHHAWKD_DEV_TRACE_STORE` | `backend/cmd/fishhawkd/serve.go:1966` | Development toggle | in-memory trace store (flag `--dev-trace-store`) |

## Corrections from ADR-161 review

- `FISHHAWK_ORPHAN_SWEEP`, `FISHHAWK_FIXUP_RESUME` and
  `FISHHAWK_LINEAGE_SEED_FROM_HEAD` are runner supply: operator switches, not
  plumbing.
- `FISHHAWK_API_TOKEN`, `FISHHAWK_BACKEND_URL`, `FISHHAWK_TOKEN` and
  `FISHHAWK_OAUTH_CLIENT_ID` are client configuration.
- `FISHHAWK_AGENT_ENV_<NAME>` is a transport family. Model authentication and
  proxies are supply. A repository toolchain setting such as `GOFLAGS` is
  demand and waits on Direction (e).
- A non-empty `FISHHAWKD_CAMPAIGN_DRIVER_WORKFLOW_REF` is repository demand
  (A1). Empty stays the default-branch default.

## Excluded fragments

Swept strings that name no variable a Go reader reads or writes.

- `FISHHAWKD_ENABLE`: glob `FISHHAWKD_ENABLE_*` in comments.
- `FISHHAWKD_GITHUB`: glob in a comment.
- `FISHHAWKD_GITLAB`: glob in comments.
- `FISHHAWKD_GITLAB_OAUTH`: glob in comments.
- `FISHHAWKD_HANDOFF`: glob in a comment.
- `FISHHAWKD_JIRA`: glob in comments.
- `FISHHAWKD_NOTIFY`: glob in comments.
- `FISHHAWKD_NOTIFY_EMAIL`: glob in an error message.
- `FISHHAWKD_OAUTH`: glob in comments.
- `FISHHAWKD_OPS_MONITOR`: glob in a comment.
- `FISHHAWKD_PRECEDENT_DIVERGENCE`: glob in an error message and comments.
- `FISHHAWKD_SINGLE_TENANT`: glob in comments.
- `FISHHAWK_ACCEPTANCE_ENV_FOO`: example in a comment.
- `FISHHAWK_ACCEPTANCE_PREVIEW`: glob in comments; members are A1 rows.
- `FISHHAWK_ACCEPTANCE_PROVISIONER_NONE`: example in comments.
- `FISHHAWK_ACCEPTANCE_PROVISIONER_X_TEARDOWN_CMD`: example in a validation message.
- `FISHHAWK_AGENT_ENV_FOO`: example in a comment.
- `FISHHAWK_GATE`: glob in comments.
- `FISHHAWK_GOCACHE_MAX_GB`: shell-only (`scripts/dev`) name in a flag usage string.
- `FISHHAWK_MAX_PARALLEL_CHILDREN`: misnamed comment; the read variable is `FISHHAWKD_MAX_PARALLEL_CHILDREN`.
- `FISHHAWK_SKIP_PATCH_COVERAGE`: shell-only (`scripts/test`) name in a comment.
- `FISHHAWK_SLICE_REACH_RESULT`: output line marker, not a variable.
- `FISHHAWK_TEST`: glob in a comment.
- `FISHHAWK_VERIFY_LOCK_WAIT_SECONDS`: shell-only (`scripts/test`) name in a comment.
