# fishhawk/runner

The GitHub Action that runs an agent under a Fishhawk workflow stage and ships the signed trace bundle back to the backend. Customers reference the action as:

    uses: kuhlman-labs/fishhawk/runner@runner/v0.1.0

This directory is its own Go module (`github.com/kuhlman-labs/fishhawk/runner`) so it can be tagged independently of the backend and the CLI — the customer-facing version pin is on the runner alone. See [ADR-014 (#78)](https://github.com/kuhlman-labs/fishhawk/issues/78) for the multi-module rationale.

Tag prefix `runner/v…` follows the Go module convention for non-root modules in a monorepo. Self-execution in this repo uses `./runner` (the local path) rather than a tag; external customers pin a release.

> **Not usable yet.** The runner sends no OIDC token when it asks for its signing key, so a GitHub Actions runner gets no key from the backend, with or without OIDC verification configured, and the stage stops before the agent starts. Use the local runner (`--runner-kind local`).

## Layout

- `action.yml` — composite action manifest. Defines inputs, sets up the Go toolchain, invokes the binary.
- `cmd/fishhawk-runner/` — the binary entrypoint. Flag parsing in `flags.go`, dispatch in `main.go`.
- `internal/agent/` — the agent abstraction (`Invoker`, `Invocation`, `Result`, `Event`).
- `internal/agent/claudecode/` — adapter for Anthropic's Claude Code CLI.
- `internal/agent/codex/` — adapter for OpenAI's Codex CLI.
- `internal/agent/antigravity/` — adapter for Google's Antigravity CLI (`agy`, ADR-162).
- `internal/bundle/` — `*.jsonl.gz` trace bundle pack/unpack per ADR-007 (#71).
- `internal/plan/` — plan-artifact validator against `standard_v1` (E1.5 schema; embedded copy under `schemas/`).
- `internal/constraint/` — workflow-spec constraint evaluator (`forbidden_paths`, `allowed_paths`, `max_files_changed`, `required_outcomes`).
- `internal/gitdiff/` — thin shim around `git diff --cached --name-status -z <base>` producing a `constraint.Diff`. Compares <base>'s tree to the index, so the caller must stage everything with `git add -A` first (the runner's `computeAndEmitDiff` does this). Pre-#296 the form was `<base>...HEAD` and silently produced empty diffs when the agent's edits weren't committed yet. `RunPatch` (#585) additionally captures the full unified-diff hunk text (`git diff --cached <base>`, no `--name-status`) for content-level implement-review; the patch is size-capped at 256 KiB with a truncation marker and rides in the `git_diff` event's optional `patch` field (redacted with the rest of the event). It is additive trace content only — the policy engine reads the name-status list, never the patch — and a patch-compute failure degrades gracefully without failing the diff.
- `internal/demandsource/` — classifies a migrated repository demand field as `spec` / `host_fallback` / `default` and logs `config_deprecated_source` once per variable (ADR-161 D6, #5996). See § "Demand sources".
- `internal/upload/` — HTTP client for the backend's signing-key + trace endpoints; signs the bundle and POSTs.
- `internal/version/` — build-version package; set via `-ldflags` at release time.

## Status

E5.1 (#52) shipped the scaffold. E5.2 (#29) wired the Claude Code invocation harness. E5.3 (#30) added trace bundling. E5.4 (#31) added plan validation. E5.5 (#53) added constraint enforcement. E5.6 (#32) added signed trace shipping: with `--upload-trace` and `--stage-id`, the runner calls `POST /v0/runs/{run_id}/signing-key` to obtain an Ed25519 key, signs `sha256(bundle)`, and POSTs to `POST /v0/runs/{run_id}/trace`. Upload failures map to category-C (infrastructure) per MVP_SPEC §6 — and never override an earlier category-A or category-B failure.

- E5.7 (#54) — versioned, signed releases of `fishhawk/runner` with SBOM

## Inputs (action.yml)

| Input | Required | Description |
|---|---|---|
| `run-id` | yes | Workflow run identifier (UUID, supplied by backend dispatch). |
| `backend-url` | yes | Fishhawk backend URL the runner ships its trace bundle to. |
| `workflow` | yes | Workflow ID matching a key under `workflows:` in `.fishhawk/workflows.yaml`. |
| `stage` | yes | Stage ID within the workflow (e.g. `plan`, `implement`, `review`). |
| `agent` | no | Coding-agent provider to invoke (`claude-code`\|`codex`\|`antigravity`). Defaults to `claude-code`, preserving the historical Claude-only behavior. `codex` spawns the Codex CLI in non-interactive `exec` mode (`internal/agent/codex/`); `antigravity` spawns the Antigravity CLI (`agy`) in `stream-json` print mode (`internal/agent/antigravity/`); any other value fails the stage category-A before the agent is invoked. The selected id is stamped into the trace bundle manifest's `agent` field. |
| `prompt-file` | no | Path to a file containing the constructed prompt. When unset the runner exits 0 without invoking the agent — useful for exercising the dispatch path before E5.2+ are wired upstream. |
| `working-dir` | no | The **repo root the run derives its working tree from**; defaults to the runner's CWD. On the `--fetch-prompt` path the runner provisions a per-run **lineage git worktree** under this repo's shared gitdir (`<git-common-dir>/fishhawk-worktrees/run-<root>`) and relocates the agent's effective working directory into it, so concurrent runs on one local host no longer share a single tree (E22.X / #1137). The worktree lives under `.git`, invisible to `git status`; solo runs get their own worktree, all children of one decomposition parent share one. A fresh worktree is seeded from the declared base ref's fetched tip, not this checkout's HEAD (see "Lineage worktree seeding" below, #3973). See `docs/ARCHITECTURE.md` §4. |
| `max-tokens` | no | Hard cap on agent tokens (input + output); 0 means no cap. |
| `timeout` | no | Wall-clock cap on the agent invocation, e.g. `15m`. Default 15m. |
| `bundle-out` | no | Path to write the gzipped trace bundle. When set the runner produces an ADR-007 `*.jsonl.gz` artifact instead of JSONL on stdout. |
| `plan-out` | no | Path the agent writes its plan artifact to. When set, the runner validates the file against `standard_v1` after a successful agent invocation; a malformed plan demotes the run to category-B failure. With `upload-trace=true` the runner also POSTs the plan to `/v0/runs/{run_id}/plan` so the backend creates an `artifacts` row visible in the UI's plan review surface. **Keyed per run/stage (#4067):** when `run-id` and `stage-id` are both set, the legacy fixed path `/tmp/fishhawk-plan.json` is rewritten to `/tmp/fishhawk-plan-<run_id>-<stage_id>.json` (one `plan_out_keyed` log line) — the path the backend's plan-stage prompt names — so `.github/workflows/fishhawk.yml`, the onboarding templates and the GitLab command, which still pass the fixed path, are keyed without editing them; a custom path is used as given. Concurrent plan stages whose prompts name the keyed path therefore never read, adopt structured output into, or upload each other's file. **Bounded deprecation fallback** (backend/runner skew): the runner moves the legacy file onto the keyed path only when (1) the fetched prompt does NOT name the keyed path, (2) the keyed file is absent and the legacy path is a regular file (no symlink) that is new or changed (identity, mtime or size) since the runner looked just before the agent started (#4362), and (3) an atomic `rename` claims it, so at most one runner consumes it (`plan_artifact_legacy_path`; `plan_artifact_legacy_stale` / `plan_artifact_legacy_unclaimable` otherwise, and the plan is then missing unless structured output supplies it). The `/tmp` file is a transient handoff, not a readback surface: read an uploaded plan via `GET /v0/stages/{plan_stage}/artifacts` → `GET /v0/artifacts/{id}`. Contract and tests: `cmd/fishhawk-runner/planout.go`. |
| `constraints-file` | no | Path to a JSON file with the stage's constraints (`forbidden_paths`, `allowed_paths`, `max_files_changed`, `required_outcomes`, `ci_green`). The built-in agent-instruction-path constraint (`agent_instruction_paths`, #3942) is default-on for implement stages whenever `--fetch-prompt` resolves the stage type, including GitHub Actions customers using `constraints-file` (opt out with `{"agent_instruction_paths": {"enforce": false}}`; see [`internal/constraint/README.md`](internal/constraint/README.md)). |
| `check-base-ref` | no | Git ref to diff against for constraint evaluation. Constraints run only when both `constraints-file` and `check-base-ref` are set. |
| `upload-trace` | no | After the agent succeeds, issue a signing key from `backend-url` and POST the bundle to `/v0/runs/{run_id}/trace`. The runner ships **both** variants per stage: `raw` (compliance-gated; verbatim EXCEPT the credential values bound into an acceptance agent, which are scrubbed from both variants — see "Known-value redaction" below) and `redacted` (default-readable; produced by `redaction.RedactDefault`). |
| `stage-id` | no | Stage UUID for trace upload (distinct from `stage` which is the workflow-spec stage name). Required with `upload-trace`. |
| `anthropic-api-key` | no | API key forwarded to Claude Code as `ANTHROPIC_API_KEY` when `agent=claude-code`. Populated from a GitHub Secret. |
| `openai-api-key` | no | API key forwarded to the Codex CLI as `OPENAI_API_KEY` when `agent=codex`. Populated from a GitHub Secret. Unused for other providers. |
| `gemini-api-key` | no | API key forwarded to the Antigravity CLI (`agy`) as `GEMINI_API_KEY` when `agent=antigravity`. Populated from a GitHub Secret. Unused for other providers. |

The agent API key is sourced per provider from the host environment: `claude-code` reads `ANTHROPIC_API_KEY`, `codex` reads `OPENAI_API_KEY`, and `antigravity` reads `GEMINI_API_KEY` (or falls back to host Google Account login on local runners when unset). Customers populate these from their GitHub Secrets. v0.x will replace this with a Fishhawk-issued ephemeral key (MVP_SPEC §5.3).

The composite action installs the CLI matching the selected `agent` — `@anthropic-ai/claude-code@2.1.325` (the `claude` binary) via Node 26 for `claude-code`, `@openai/codex@0.169.0` (the `codex` binary) via Node 26 for `codex`, or the pinned `1.5.25` release archive (verified by SHA-512, installed to `~/.local/bin/agy`) for `antigravity`. Hosted Actions runners don't ship with any of these CLIs, and each adapter invokes its binary by name. All three executable versions are pinned in `action.yml`.

For implement stages the runner additionally commits the agent's edits, pushes a fresh branch, opens a PR, and ships a `pull_request` artifact to the backend. **Push and PR creation use the Fishhawk App's installation token** (fetched from `POST /v0/runs/{run_id}/installation-token` per #197) — installing the App is the only repo-side dependency. The workflow's `GITHUB_TOKEN` doesn't need elevated permissions, and the customer doesn't need to enable "Allow Actions to create and approve pull requests" in repo settings. Branch name is `fishhawk/run-<short>/stage-<short>`. A clean working tree (agent decided no changes were needed) skips push + PR cleanly without failing the stage; the trace records an `implement_no_changes` event so the approver can see why.

The compile/test/verify gates run *committed agent-authored code* (`go vet`, `go test`, and the spec `executor.verify.command`). For the implement stage the spec `executor.verify.command` runs `scripts/test verify` (golangci-lint per module THEN the test loop, no coverage), so formatting/lint defects fail the stage's verify in-loop rather than red-lining the PR in CI after the agent is terminal (#1064). Because `sanitizedGateEnv` passes PATH through, golangci-lint on the runner's PATH is reachable; `scripts/test verify` fails closed with an actionable error if it is absent, never silently skipping lint. Those subprocesses run with the runner's credentials stripped from their env (ADR-029 #650 item 4, `sanitizedGateEnv`): the GitHub App installation token, agent API keys, and MCP backend token are NOT visible to agent code — only PATH/HOME/system essentials and the Go toolchain vars are passed through. The Go rung is an explicit NAME set (`gateEnvAllowGo`) plus `CGO_*`/`LC_*`, NOT a bare `GO*` prefix — that prefix also admitted `GOOGLE_API_KEY`/`GOOGLE_APPLICATION_CREDENTIALS`, which a `GOOGLE_` deny prefix now drops belt-and-suspenders (#2504). The gate env also pins `GIT_CONFIG_GLOBAL`/`GIT_CONFIG_SYSTEM` to `/dev/null` (`gateEnvGitConfigPins`, #912/#3102) so a gate child's temp-repo `git commit` cannot inherit the operator's global `commit.gpgsign` and fail when its signing agent is down. See [`cmd/fishhawk-runner/README.md`](cmd/fishhawk-runner/README.md) "Gate-env allow-list". Runner-owned Git uses the separate policy below. Clone preparation and build-source reads also pin both config files to `/dev/null`.

## Lineage worktree seeding ([E83.29 / #3973](https://github.com/kuhlman-labs/fishhawk/issues/3973))

A FRESH lineage worktree (plan or implement stage, same call site) is seeded from the freshly fetched tip of the run's **declared base ref** — `main` for a top-level run, the consolidated or wave base for a decomposition child — not from the HEAD of the shared, mutable operator checkout. Provisioning never moves a reused worktree (`lineage_worktree_reused`); the pre-agent advances do — a standalone implement stage (#3454) and a plan dispatch of a run holding a durable `plan_revised` constraint (`plan_revision`, #4867) fast-forward it to the declared base. #1866 closed whenever the declared base is fetchable; the `lineage_seed_fallback` line names the hosts where it is not. That line (`reason`, `base_ref`, `detail`) marks a seed from the operator HEAD, still behind the #1866 `verifySeedAncestry` guard (`working_dir_diverged_from_base` on a proven divergence), for one of: `operator_opt_in` (`FISHHAWK_LINEAGE_SEED_FROM_HEAD=1` in the runner's env — the only way to seed from unpushed local commits while the base is fetchable), `remote_unconfigured`, `base_query_failed` (offline host), `base_ref_absent` (never-pushed or undeclared base) and `fetch_failed` (including a fetched tip that is not a local commit). The query and fetch use ambient auth; the fetch updates `refs/remotes/origin/<base>` but never moves the operator's HEAD or tree. Every fresh provision logs `lineage_worktree_seeded {root, base_ref, seed_sha, source: declared_base|operator_head}`. Long-form, including the stage-lifetime base pin: [`cmd/fishhawk-runner/README.md`](cmd/fishhawk-runner/README.md) (#3973 section).

## Pre-checkout App-token flow (E5.X / #201)

The canonical `fishhawk.yml` workflow opens with three steps before the runner:

1. **Inline OIDC exchange** (or `kuhlman-labs/fishhawk/auth@auth/vX.Y.Z` for customers using the published action) — fetches an OIDC ID token bound to the workflow run via the `ACTIONS_ID_TOKEN_REQUEST_*` env vars, exchanges it at the backend's installation-token endpoint, masks the result with `::add-mask::`, and writes it to `$GITHUB_OUTPUT`.
2. **`actions/checkout@v6` with `token: ${{ steps.fishhawk-auth.outputs.token }}`** — sets up the local `http.<host>.extraheader` with the App's token, so the initial clone authenticates as the App.
3. **`./runner`** — the runner always mints a fresh App token at push-time via the backend's installation-token endpoint (`auth_method=ed25519`, signed by the per-run signing key), so a long-running implement stage doesn't outlive the auth pre-step's ~1-hour-TTL token. The fresh token is applied **per-invocation as process-scoped git config** — `http.<host>.extraheader` set via `GIT_CONFIG_COUNT`/`GIT_CONFIG_KEY_n`/`GIT_CONFIG_VALUE_n` environment entries passed only to the remote-touching git commands (fetch, ls-remote, push) — and is **never written to any config file**, so no cleanup is needed on any exit path (including SIGKILL). A leading empty-valued entry resets any persisted/ambient extraheader so the fresh token is not sent as a duplicate `Authorization` header. This fixes #1933, where the former `git config --local --replace-all` write leaked the ~1h-TTL token into the operator's shared `$GIT_COMMON_DIR/config` and broke subsequent operator HTTPS git operations with a 401 after the token expired. `gitops.CommitAndPush.PushToken` is the field that flows the token through.

The **same env-scoped reset+token entries also authenticate the pre-invoke base-establishment operations** (#1951): the fix-up base-checkout fetch (`gitops.CheckoutRemoteBranch`), the decomposed-child base fetch (`gitops.CheckoutRemoteBranchDetached`), the wave-base `git ls-remote` existence guard (`gitops.RemoteHasBranch`), and the acceptance-tree merge-candidate object fetch. Each mints a fresh token before the operation (via the same installation-token endpoint, `mintBaseAuthToken`) and resolves the named remote's URL to build the entries (`gitops.AuthEnvForRemote`), so a stale persisted `http.<host>.extraheader` on the shared operator config can no longer ride along and break the fetch (the run-0ae81e43 `fixup_base_checkout` failure). When no token can be minted — no App installation and no `gh` fallback — or the remote is non-http(s), each of these degrades to **ambient auth** (a `base_auth_token_unavailable` event is logged and the operation proceeds), so the hosted Actions flow, where `actions/checkout`'s live extraheader is the intended credential, is preserved; the reset is never emitted without a token, so ambient auth is never neutralized on the degrade path.

**A credential rejection on the fix-up base fetch fails with its own reason, `fixup_base_git_auth` (#5212).** `fixupCheckoutFailReason` maps a `checkoutFixupBase` error whose git stderr carries a remote auth rejection (`gitops.IsRemoteAuthRejected`, the same marker set the push-path refresh-and-retry reads: `Authentication failed for`, `could not read Username`, `Invalid username or token`, `returned error: 401`) to `fixup_base_git_auth`; a worktree conflict keeps `fixup_base_worktree_conflict`, and every other failure (a 403 included) keeps `fixup_base_checkout`. The classifier only knows the remote rejected a credential, not which one, so the dispatch log says which path ran: the most recent `installation_token_received` / `base_auth_token_unavailable` event before the `runner_failed` line. `installation_token_received` means a token was minted for this dispatch, and its `source` names it (`backend` = the forge App installation, `gh_cli` = the host's `gh` login, `gitlab_env` = the configured GitLab token); `base_auth_token_unavailable`, or a non-http(s) remote, means the fetch used the host's ambient git credentials. The MCP recovery marker matches the token by equality (`backend/internal/mcpserver/fixup_recovery_surface.go`) and renders that remedy; the exact emitted line is pinned by the shared golden `testdata/wire/runner_failed_fixup_git_auth.json`.

GitHub Actions does not reach this sequence yet. Without OIDC verification on the backend, step 1 is refused; with it, step 1 succeeds only if the token's `workflow` claim equals the run's workflow id, and the runner then still stops without a signing key. A local run has no step 1 and records only the Ed25519 events. Once Actions runners get a key, the audit ledger ends up with three `installation_token_issued` events per implement stage: the OIDC one at workflow start (used by `actions/checkout`), the Ed25519 one minted at the top of the push path (used by the pre-verify base fetch), and a second Ed25519 one re-minted AFTER the committed-tree verify and immediately before the lease `ls-remote` + `git push` + PR creation (#3443 — the verify can hold the first token for 25-30 minutes, longer than the ~5 minutes of life the backend cache guarantees at mint). Contract: [`cmd/fishhawk-runner/README.md`](cmd/fishhawk-runner/README.md) "Post-verify push-token refresh".

The workflow needs `permissions: id-token: write, contents: read`. Installing the App is the only repo-side dependency.

### Runner Git environment (#6704)

`gitops.NewCommand` constructs Git commands for the working checkout, linked
worktrees, recovery, acceptance, coverage and gate preparation. Each child gets
a fresh environment. The allow-list in `internal/gitops/gitenv.go` retains
system essentials, locale and XDG settings, signing and display services,
SSH (including `SSH_SK_PROVIDER`), `XAUTHORITY`, `KRB5CCNAME`, `KRB5_CONFIG`,
selected Git transport and LFS settings, proxies, TLS and certificate settings,
and operator Git configuration. It excludes repository redirects, trace
settings and runner, forge, cloud and model tokens. Operations supply identity,
a private index or retry locale explicitly.

The runner preserves `GIT_CONFIG_COUNT` and its active indexed
`GIT_CONFIG_KEY_n`/`GIT_CONFIG_VALUE_n` entries, including a container's
`safe.directory`. It appends maintenance pins once. For an authenticated
HTTP operation it then appends an empty same-host extraheader and the fresh
header, reindexing the standalone `ConfigEnv` entries. Inherited
`GIT_CONFIG_PARAMETERS` is excluded because Git can apply it later and
override both the maintenance pins and fresh header. The fresh header stays
off argv and disk and out of independent local commands, including the commit.

| Operation | Command settings |
| --- | --- |
| Ordinary plumbing, staging, scratch commits, worktree operations, checkout, reset, stash, apply, fetch and remote reads | Eight `-c` settings before the subcommand. `core.hooksPath=/dev/null`, `core.fsmonitor=false`, `core.editor=true`, `sequence.editor=true`, `core.pager=cat`, `commit.gpgsign=false`, `core.commentChar=#` and `log.showSignature=false`. |
| Signer configuration read and signed `commit-tree` probe | Omit the signing override and pin the signature programs. Hooks remain disabled. |
| Final `CommitAndPush` commit | Omit hook and signing overrides so hooks, signing and sign-off work together. Pin the signature programs. |
| Ordinary push, including retries | Omit the hook override so pre-push can upload Git LFS objects. The hook can see the push's command settings, including a fresh header. Pin the signature programs. |
| Conflict resolution helpers, acceptance commit and `PushCommittedBranch` including destination checks | All nine `HardeningArgs` pairs, adding the `credential.helper=` reset even without a token. Pin the signature programs. |

The program that signs with the operator's key is the operator's choice, not
the repository's. Pinned calls first read `gpg.program`,
`gpg.openpgp.program`, `gpg.x509.program`, `gpg.ssh.program` and
`gpg.ssh.defaultKeyCommand` from system, global and `GIT_CONFIG_*` settings
and pass all five with `-c`. A program the operator doesn't name is Git's
default program, and an unset key command stays empty. Values in the
repository's or worktree's config, including files they include, have no
effect. A signer named only there stops working: name it in the global config.
Before a committed verify gate the runner logs the ignored setting's name. If
the read fails, the command doesn't start. `gpg.format`, `user.signingkey` and
`commit.gpgsign` still follow the repository.

A failed command's error can include output from hooks and helpers. The runner
replaces the fresh header, its base64 part and the token in it. A value that
was changed before printing and a bare token under eight characters aren't
covered.

All other calls retain credential helpers, including token-backed pushes,
second-host lookups from hooks, `checkout-index`, `apply --3way` and partial
clone object reads. A helper that expects `GH_TOKEN` or another unlisted
variable needs its own stored sign-in. The final commit and ordinary push
also receive the gate-approved toolchain environment (exact Go names, `CC`,
`CXX`, `CGO_*` and sanitized Go URLs), without the gate's config-file pins.
Adding a gate allow-list entry widens both hook environments. Hooks get no
other inherited variables, for example `JAVA_HOME` or `HUSKY`.

The staged patch and both snapshot conflict captures use `--no-color`,
`--no-ext-diff` and `--no-textconv` on `diff` or `stash show -p`. Required
filters and submodule changes remain visible to the workflow. This limits
exposure without providing confinement (ADR-028, ADR-149). Operator config,
`HOME`, SSH agents, helpers, hooks, signers, filters and merge drivers can still
grant access or run programs. `GIT_SSL_NO_VERIFY` still disables TLS validation.

`TestRunnerGitUsesConstructor` checks production sources alongside the dynamic
spawn inventory. Three host Git sites have separate contracts. `cfGitApply`
uses a fresh `GIT_DIR` and sanitized gate environment after untrusted execution
(#4360). `provisionCheckoutGit` strips Git redirection and config injection
before checking checkout identity. `hostJobGitRun` operates in untainted
specialist scratch clones with `jobGit` guards, identity, config pins and
`HardeningArgs`. Container worktree preflight runs as gate argv.

`TestRunnerGitRemoteTransport` needs Git with `git-http-backend`,
`git-remote-https`, `git-receive-pack` and `git-upload-pack`, a POSIX `/bin/sh`
and IPv4 loopback sockets. It checks CONNECT, fixture CA trust and rejection, on-wire headers,
stored credentials, pre-push and an SSH shim. A skip leaves proxy and CA
support unproven until the fixture passes on a host or gate before merge.

### Non-interactive git (`gitops.NonInteractiveEnv`, E45.80 / #3613)

`gitops.NewCommand` applies both pins last, after inherited and per-command settings, including on the lazy acceptance-tree fetch with or without an auth provider.

**The two pins are not of equal weight.**

- `GIT_TERMINAL_PROMPT=0` is **load-bearing**: it carries the guarantee. git refuses to read a credential from the terminal and fails with `could not read Username for '<url>': terminal prompts disabled`.
- `GIT_ASKPASS=/bin/false` is **defence in depth**: it suppresses the askpass path before the terminal prompt is reached. A host or image WITHOUT `/bin/false` is still safe — git's exec of the missing helper fails and it falls back to the terminal prompt, which `GIT_TERMINAL_PROMPT=0` then refuses. (An EMPTY `GIT_ASKPASS` would fall through to the next askpass source rather than suppress it, which is why the pin names a program.)

**The incident it closes (run f199dcf1 / stage b62aec66).** A remote-touching git op met a credential challenge it could not satisfy and opened a terminal prompt. git read the controlling terminal from a BACKGROUND process group, so the kernel delivered `SIGTTIN` to the WHOLE group — the runner included. The runner stopped in state `T` executing no instructions: it could not report, retry, or observe its own deadline, and the backend showed `running` for 57 minutes behind a stopped process. That is also why the runner-side reap-failure channel (#3598) structurally cannot cover this class — a stopped process reports nothing — and why the fix removes the PROMPT rather than adding a runner-side timeout.

**Two honest residuals.** An `ssh://` passphrase prompt is NOT covered: pinning `GIT_SSH_COMMAND` would override an operator's own. A credential HELPER that opens its own GUI or tty is not covered by `GIT_TERMINAL_PROMPT` either.

**Tests.** `TestRunOutEnv_PinsNonInteractive` checks the effective pins for nil and populated caller environments and `probeOut`, with zero or one inherited config entry. `TestRunOutEnv_NoCredential_FailsFastNotPrompt` and `TestProvisionAcceptanceTree_CredentialChallengeFailsFast` are done-means tests — each drives a REAL git op against a 401 credential-challenging `httptest` listener with no usable credential and asserts git's `terminal prompts disabled` wording — and are explicitly NOT counterfactual vehicles: with the pin deleted on a tty-bearing host git prompts, the test's process group takes `SIGTTIN` and `go test` STOPS rather than fails, which is the defect itself.

### Concurrency-safe git (ADR-115 D2, [#4648](https://github.com/kuhlman-labs/fishhawk/issues/4648))

Linked worktrees share `$GIT_COMMON_DIR`: its `config`, its refs and their lockfiles, and its object store. Several stages run concurrently in sibling worktrees of one repository, so the runner's own git follows five rules.

- **Identity per command, never `git config`.** `CommitAndPush` no longer runs `git config user.name/user.email`. In a linked worktree that wrote the SHARED `$GIT_COMMON_DIR/config`, which every sibling and the operator read. The commit carries `gitops.IdentityEnv` (`GIT_AUTHOR_*`/`GIT_COMMITTER_*`, which beat `user.*`). The specialist-job git runner (`hostJobGitRun`) carries the fan-in identity the same way, and `mergeSlices` no longer writes config. The conflict-resolution merge commit takes `-c user.name=… -c user.email=…` from the request, which `runConflictResolutionStage` fills from the stage's App identity (fallback `gitops.DefaultAuthorName/Email`). Before this change that commit silently used the identity `CommitAndPush` had leaked into the shared config.
- **Maintenance off.** `run()` installs `maintenance.auto=false` and `gc.auto=0` in command-scope config after the `version` check and before `specialist-job` dispatch. `NewCommand` preserves those trailing pins or adds them when invoked independently. They beat local config without writing files. `hostJobGitRun` supplies its own pins. A malformed inherited `GIT_CONFIG_COUNT` fails startup with `runner_failed` reason `config` and prevents command construction from reaching the factory.
- **Bounded lock-contention retry.** `gitops.RetryLockContention` retries ONLY git's lockfile message (`gitops.IsLockContention`: `.lock': File exists`). It allows 8 attempts, backing off 50 ms and doubling to a 1 s cap, which adds at most 3.55 s of sleep per call on top of git's own per-attempt lock wait. A CAS mismatch (`is at X but expected Y`) and every other error fail on the first attempt, as before. It wraps gitops' fetches, `update-ref` and `checkout -B`, the snapshot refs, the checkpoint refs (`checkpointGit` in `cmd/fishhawk-runner/childpushresume.go`) and every lineage worktree-admin op (`worktreeAdminGit`, which keeps its separate commondir-transient loop). Every retried invocation runs under `gitops.LockRetryLocaleEnv` (`LC_ALL=C`, `LANG=C`) so the message is the untranslated text the classifier matches. Those paths pin the locale themselves; they do not rely on `authedRemoteOp`. Push is not wrapped: a rejection there is remote-side, already classified by `ErrPushFailed`.
- **No shared stash stack.** `refs/stash` is shared by every worktree, so a sibling's `stash push` could make the runner pop the wrong entry. A pre-commit snapshot is now a stash-SHAPED commit: W with parents HEAD, I (a private-index commit whose copy of the real index carries the real index's mtime, so git's racy-clean check still re-hashes a same-tick edit, [#5234](https://github.com/kuhlman-labs/fishhawk/issues/5234)) and U (untracked files only, from `ls-files --others --exclude-standard`, so ignored files are excluded). It is stored at `refs/fishhawk/stash/<key>` and restored by SHA with `git stash apply <sha>`, which is the same merge machinery and conflict contract as the old pop. `CommitAndPush` keys it by the stage id (`CommitAndPushArgs.SnapshotKey`). It drops the ref on success and RETAINS it on a restore conflict, naming the SHA in `BaseRebaseConflictError.SnapshotSHA`. `openPRAndShipArtifact` sweeps the stage's ref when it returns (`dropStageSnapshot`: `stage_snapshot_dropped` / `stage_snapshot_drop_failed`, log-only). The sweep runs AFTER the #4079 base-fetch arm has pinned the snapshot at `refs/fishhawk/checkpoints/<run>/<stage>-stash`. `CleanDriftPaths` and `RestoreHeadPreserving` use per-call keys.
- **Private fetch refs ([#4835](https://github.com/kuhlman-labs/fishhawk/issues/4835)).** A fetch whose destination is the shared `refs/remotes/<remote>/<branch>` reads that ref's old value and stores the new one only if it is unchanged, so any other fetch of the same branch (an operator's, a sibling run's) landing in between fails it with `cannot lock ref ... is at X but expected Y`. `gitops.fetchRemoteBranchTip` is the chokepoint for the runner's branch-tip fetches (`FetchBaseTip`, `CheckoutRemoteBranch`, `CheckoutRemoteBranchDetached`, and through them the merge-candidate, conflict-pass, verify-resume, diff-base, fix-up and child-base fetches). It now runs `git fetch --no-tags --refmap= <remote> +refs/heads/<branch>:refs/fishhawk/fetch/tip-<hex>` into a per-call private ref (the key comes from `perCallSnapshotKey`, so sibling worktrees never share it), reads the tip from that ref, publishes it with `git update-ref <tracking-ref> <sha>` (no old value, so nothing to lose a race on) and deletes the private ref in a deferred drop that survives a cancelled context (30 s bound, error ignored). `--refmap=` is load-bearing: a fetch of a configured remote also updates the matching tracking ref opportunistically, with a compare against the value it read (git-fetch(1), CONFIGURED REMOTE-TRACKING BRANCHES), so a private destination alone does not remove the race. `--no-tags` stops auto-followed tags from being another shared write. Only the fetch carries the run token's auth env; the rev-parse, the publish and the delete are local. The bounded retry above is unchanged: it still refuses to retry a CAS mismatch because this path no longer has one. **Compatibility contract.** On return the tracking ref holds the fetched tip, so by-name readers see what they always saw, and the returned SHA is bound to the private ref's value. The publish is last-writer-wins, so a concurrent fetch can move the tracking ref between the publish and a later by-name read. That window existed before this change and is not closed here. Not every consumer uses the returned SHA: the conflict pass discards it and merges `mergeRef` (`refs/remotes/<baseRemote>/<baseBranch>`, set in `establishConflictResolutionTree`) by name. Pinning those consumers to the fetched SHA is deferred to [#5039](https://github.com/kuhlman-labs/fishhawk/issues/5039). The materialized gate clone copies the object directory wholesale, so a tip with no clonable ref still resolves in it. **By-SHA commit fetch (ADR-150 D3, #5647).** `gitops.EnsureCommit` makes a merge-train diff base present: it refuses anything but a full lowercase object id before any git runs, probes `cat-file -e <sha>^{commit}`, and only when absent runs `git -c protocol.version=2 fetch --quiet --no-tags --no-write-fetch-head <remote> <sha>` with the same per-invocation `AuthEnvForRemote` auth as `FetchBaseTip` (ambient fallback). It writes no ref and no FETCH_HEAD.

**Residuals.** (a) A conflict-retained snapshot's edits stay recoverable after the sweep only by the SHA named in the error and log, until git prunes unreachable objects (`gc.pruneExpire`, default 2 weeks). Before this change they stayed on `refs/stash` indefinitely. (b) Resolved by [#4786](https://github.com/kuhlman-labs/fishhawk/issues/4786). The fix-up landing control's stash baseline (`fixupStashList`, `cmd/fishhawk-runner/fixupland.go`) still reads the SHARED `refs/stash`, and `CommitAndPush` no longer writes there, so a net-new entry comes from the agent or from a concurrent session in another worktree. Probe 1 now attributes a net-new entry to the pass only when the entry's first parent descends from the pass's lineage, so a stash made in the main checkout or a sibling run's worktree no longer false-fires it. It is logged as `fixup_stash_foreign_ignored` instead. The attribution rule and its remaining residuals are under "Fix-up landing controls". (c) The self-hosting bootstrap (E64.5): until the runner binary is rebuilt from a tree carrying this change, stages still run the old semantics. An identity already leaked into a checkout's `.git/config` stays until an operator removes it.

**Tests.** `internal/gitops`: `gitenv_test.go`, `snapshot_test.go`, `concurrency_test.go` (two concurrent `CommitAndPush` calls in sibling worktrees: own identity, own edits, `.git/config` byte-identical, operator `refs/stash` untouched), plus the #4835 tracking-ref race injected on any git through `uploadpack.packObjectsHook` (`TestFetchRemoteBranchTip_SurvivesTrackingRefRace`, `TestFetchBaseTip_WritesOnlyTheTrackingRef`, `TestFetchBaseTip_PublishFailureIsReturned`, `TestFetchRemoteBranchTip_CancelLeavesNoPrivateRef`). `cmd/fishhawk-runner`: `gitsafety_test.go` (the install seam, the malformed-count refusal, the real install reaching an inherited-env child in a fixture whose repo-local config turns maintenance ON, `SnapshotKey` = stage id), `childpushresume_test.go` (checkpoint-ref lock retry, with the child's `LC_ALL`/`LANG` read through a PATH `git` wrapper; the stage-end sweep), `worktree_test.go` (worktree-admin lock retry), `specialistjob_scan_test.go` (fan-in identity without a config write; `hostJobGitRun` pins), `conflictresolve_test.go` (the merge commit uses the request identity with no local identity), `mergecandidateverify_test.go` (`TestMergeCandidateVerify_SurvivesTrackingRefRace` drives the real fetch, pass and clone gate through the same race), and `internal/gateiso` `clone_test.go` (`TestMaterializeClone_ResolvesHeadWithNoClonableRef`).

### URL-push tracking-ref guard (`gitops.urlPushNoTrackingArgs`, #4767)

A runner push targets the authenticated URL, not the remote name, and the code leans on a URL push leaving `refs/remotes/<r>/<b>` alone: the `UpdateTrackingRef` contract (#770), the tracking-ref lease read in `CommitAndPush`'s `ForceWithLease` branch (a present ref binds the lease, an absent one routes through `ls-remote`), and `remoteBranchExists` (`git show-ref refs/remotes/origin/<branch>`, `cmd/fishhawk-runner/main.go`). **git 2.56.0** (RelNotes: "the fetch refspec of a uniquely matching configured remote is now used to find and update the remote-tracking branch"; topic tip `93775e35b7ed`) breaks that: `transport_push` always calls `repo_remote_for_push_tracking`, skipped only for `--dry-run` and `recurse-submodules=only`, so a URL push writes the ref whenever exactly one configured remote has that push URL (origin's `url` or `pushurl` equals the push URL, the usual case). There is NO `push.*`/`remote.*` key that disables it. Three `gitops` tests failed deterministically on a 2.56 runner, and the same ref appeared in production wherever origin's URL equals the push URL.

**The guard.** Both URL pushes (`CommitAndPush` and `PushCommittedBranch`, the only two in non-test code) carry `-c remote.fishhawk-url-push-untracked.pushurl=<url>` ahead of the `push` subcommand. That is a SECOND configured remote with the same push URL, so the match is never unique and git keeps the anonymous URL remote, which has no fetch refspec; when the guard remote is the ONLY match (an SSH origin and an HTTPS push) it is chosen but also has no fetch refspec. Either way no tracking ref is written, and there is no window in which a stray ref is visible in the refs namespace the run worktrees and sibling runs share. It is a no-op on git <= 2.55. `ls-remote`, URL `fetch` and `verifyPushDestination` need no guard (a URL fetch and `ls-remote` create no `refs/remotes` entry on 2.56); `cli/cmd/fishhawk/autopr.go` pushes by remote NAME, so its tracking update is intended.

**`UpdateTrackingRef` contract.** Before git 2.56, a URL push left no tracking ref and `UpdateTrackingRef: true` was the only writer. From 2.56 on, the guard keeps `UpdateTrackingRef: false` identical to the pre-2.56 behaviour (no ref) and keeps the explicit post-push `update-ref` the ONLY writer under `true`. Test code that simulates a runner's earlier URL push must route it through `urlPushNoTrackingArgs` too, or it writes the ref on 2.56.

**Residuals.** (1) The name `fishhawk-url-push-untracked` is reserved: a repository that already defines a remote of that name gets the URL appended to that remote's `pushurl` list for the one command. Documented, not guarded. (2) The mechanism rests on git's push-URL uniqueness rule, not on a documented switch, so a future git that changes the rule defeats it; `TestURLPush_LeavesNoTrackingRef_OnInstalledGit` reddens on whatever git is installed when that happens. (3) Stray refs a pre-fix run on git 2.56 already wrote are not cleaned up.

**Tests.** `TestURLPush_CarriesNoTrackingGuard` (`internal/gitops/urlpushtracking_test.go`) records the real push argv through the `Pusher.Cmd` seam and asserts the guard pair appears exactly once before `push`; it reddens on ANY git, so it is the per-call-site counterfactual vehicle. `TestURLPush_LeavesNoTrackingRef_OnInstalledGit` asserts the outcome on the installed git (push landed, tracking ref absent, `refs/remotes` snapshot unchanged) across origin-`url`-equals-push-URL, origin-`pushurl`-equals-push-URL and origin-`url`-differs layouts; it logs whether the installed git writes the ref for an unguarded push (`true` means that run discriminates the guard) and reddens on git >= 2.56 only. To reproduce on a host with git < 2.56, run the package in a container with git from Alpine edge: `docker run --rm -v "$PWD/runner":/src/runner:ro -v "$(cd runner && go env GOMODCACHE)":/gomod:ro -e GOMODCACHE=/gomod -e GOWORK=off -e GOFLAGS='-trimpath -buildvcs=false' -e GOPROXY=off -e GOTOOLCHAIN=local -w /src/runner golang:1.26.9-alpine sh -c 'apk add -q --repository=https://dl-cdn.alpinelinux.org/alpine/edge/main git && apk add -q gcc musl-dev && export HOME=/tmp GOCACHE=/tmp/gocache GIT_CONFIG_SYSTEM=/dev/null && git --version && CGO_ENABLED=1 go test -count=1 -race ./internal/gitops/'`. The gate image's git does not float; see [`deploy/gate-image/README.md`](../deploy/gate-image/README.md) § Image contract.

## Choosing the coding agent (Claude Code, Codex, or Antigravity)

The runner can drive any of three coding-agent providers, selected by the `agent` action input (see the [Inputs](#inputs-actionyml) table above) or the `--agent` flag. The provider story (#839 runner provider selection, #840 the Codex adapter, #841 the Actions wiring, ADR-162 / #6090 Antigravity support):

| `agent` | Adapter | API key env var | GitHub secret |
|---|---|---|---|
| `claude-code` (default) | `internal/agent/claudecode/` | `ANTHROPIC_API_KEY` | `ANTHROPIC_API_KEY` |
| `codex` | `internal/agent/codex/` | `OPENAI_API_KEY` | `OPENAI_API_KEY` |
| `antigravity` | `internal/agent/antigravity/` | `GEMINI_API_KEY` (optional on local host login) | `GEMINI_API_KEY` |

- **Default and fallback.** Omitting `agent` selects `claude-code`, so existing workflows are unchanged. Any value other than `claude-code`, `codex`, or `antigravity` fails the stage **category-A before the agent is invoked** (`selectInvoker` returns `errUnknownAgent` in `cmd/fishhawk-runner/agentselect.go`) — a typo can't silently fall through to the wrong provider.
- **Local host dispatch ([#5095](https://github.com/kuhlman-labs/fishhawk/issues/5095)).** `fishhawk_run_stage`, `fishhawk_dispatch_stage`, `fishhawk_drive_run`, `fishhawk_run_children` and `fishhawk runner start` read the stage row's `executor.ref`, which admission snapshots from the cached workflow, and pass it as `--agent`. An unsupported value refuses before any spawn. A stage with no agent executor or an empty ref (a legacy row) omits the flag and keeps the default above. Invoking `fishhawk-runner --agent <provider>` directly stays the override. Those paths' refusal points are in `backend/internal/mcpserver/README.md` § "Executor agent" and `cli/README.md` § "Stage provider".
- **Provider key wiring.** Pass `agent: codex` plus `openai-api-key: ${{ secrets.OPENAI_API_KEY }}`, or `agent: antigravity` plus `gemini-api-key: ${{ secrets.GEMINI_API_KEY }}` to the action. The composite action threads each input into its matching environment variable (`ANTHROPIC_API_KEY`, `OPENAI_API_KEY`, or `GEMINI_API_KEY`) only when that provider is selected (`runner/action.yml`), collapsing the other two to `''`. For `antigravity`, the adapter forwards `GEMINI_API_KEY` together with `--settings '{"modelProvider":"gemini"}'`; on local runs where `GEMINI_API_KEY` is unset, it omits `--settings` and uses the host Google Account login.
- **Trace attribution.** The selected provider id is stamped into the trace bundle manifest's `agent` field, so a post-hoc reviewer can see which agent produced the run. The backend copies it to the `trace_uploaded` audit entry's `agent` key, only when the value is exactly `claude-code`, `codex`, or `antigravity`; an absent, unreadable, oversized or unrecognized value omits the key and the upload is accepted as usual. This is manifest-reported provider metadata, not independent proof of which binary ran. Read it with the stage's `executor.ref` and the `runner_started` provenance below: a direct `--agent` override shows up as an audited `agent` that differs from the `executor.ref`.
- **Provenance on startup (#1741).** The `runner_started` log line records `agent_kind` (the selected provider), `agent_binary` (the resolved CLI executable), and `agent_version` (that binary's probed `--version` line, or `unknown` when the binary has no working `--version`), so the exact agent build behind a run is recoverable from the logs alone.
- **Reasoning effort (#3896).** A stage whose spec executor declares `reasoning_effort` (`low|medium|high|xhigh|max`) arrives on the fetched prompt as `reasoning_effort` + `reasoning_effort_source` for ANY agent stage (plan, implement incl. fix-up, acceptance). `fetchPromptToFile` threads it out as one tuple element and `run()` sets `agent.Invocation.ReasoningEffort` with no stage-type gate — the backend already resolved the DISPATCHED stage's effort (every derived re-invoke copies `inv` by value and inherits it); a non-empty value also logs a `reasoning_effort_resolved` event. The adapters map it to the CLI: claudecode and antigravity `--effort <e>`, codex `-c model_reasoning_effort=<e>`; empty adds no flag, byte-identical to today. An older CLI without the flag fails at startup with a usage error — pin `executor.agent_version` to guard it. The wire names are pinned by the shared golden `testdata/wire/reasoning_effort_prompt.json` (backend emit + `TestRun_ReasoningEffortPinnedToSpawn` consume).

### Pinning the agent CLI binary (`FISHHAWK_AGENT_BIN` / `FISHHAWK_CODEX_BIN` / `FISHHAWK_ANTIGRAVITY_BIN`, #1741)

By default each adapter resolves its CLI by name against `PATH` (`claude` for `claude-code`, `codex` for `codex`, `agy` for `antigravity`). To pin a **known-good** build without touching a global symlink, set an operator environment variable on the host that runs the runner:

| `agent` | Override env var | Overrides |
|---|---|---|
| `claude-code` | `FISHHAWK_AGENT_BIN` | the `claude` binary |
| `codex` | `FISHHAWK_CODEX_BIN` | the `codex` binary |
| `antigravity` | `FISHHAWK_ANTIGRAVITY_BIN` | the `agy` binary |

The value may be an absolute path or a name resolvable on `PATH`. A whitespace-only value is treated as unset, so an empty export never shadows the adapter default. The resolved binary is both probed for its version (recorded as `agent_version`) and invoked as the agent — the log and the invocation can never disagree.

> **Recommended: disable agent-CLI auto-update on runner hosts.** A CLI that silently auto-updates can introduce a breaking change mid-flight — exactly the #1741 incident, where Claude CLI `2.1.205` tightened `--json-schema` validation and took every plan stage down. Pin a vetted version (uninstall/reinstall a specific version, or point `FISHHAWK_AGENT_BIN` / `FISHHAWK_CODEX_BIN` at a pinned build) and turn off the CLI's self-update on operator hosts so upgrades are deliberate and reviewable. The `agent_version` on `runner_started` lets you confirm which build actually ran.

### Fix-up session resume (`FISHHAWK_FIXUP_RESUME`, [E83.56 / #4089](https://github.com/kuhlman-labs/fishhawk/issues/4089))

On the local channel, with the host's opt-in, a fix-up pass with the `claude-code` agent MAY resume the implement agent's Claude Code session (`claude --resume <id>`) and send only the fetched fix-up prompt as the next turn. The runner records each successful implement session in `<git-common-dir>/fishhawk-worktrees/run-<root>.agent-sessions.json`, beside the lineage worktree, and the worktree sweep removes it. Every case that cannot resume falls back to a full fresh fix-up and logs a `fixup_session_resume` line naming the reason. Examples: a changed `FISHHAWK_AGENT_BIN` or model, a moved checkout, or a session the CLI no longer has. A non-`local` runner kind (`github_actions`, `gitlab_ci`) falls back `unsupported_channel`.

**Opt-in (ADR-119 D2).** Resume runs only with `FISHHAWK_FIXUP_RESUME=on` in the environment that spawns the runner (for the local loop, the fishhawk MCP server env). Unset, empty, `off` or any other value spawns fresh, with reason `disabled`. The record keeps resume off on every host until ADR-119 D3 (#5351) and D5 (#5353) land, so today even `=on` falls back `disabled`, with a `detail` saying resume is unavailable.

The cost caveat is that `tokens_used` excludes prompt-cache reads and writes, which a resumed transcript incurs. The decision table, the event names and that caveat are in `cmd/fishhawk-runner/README.md` § "Fix-up session resume".

### Local verification with a fake Codex binary

You can exercise the codex dispatch path without the real OpenAI CLI or an API key by putting an executable named `codex` early on `PATH` that emits a canned `codex exec --json` event stream. The codex adapter parses newline-delimited JSON events; a minimal happy-path transcript (mirroring the helper in `internal/agent/codex/codex_test.go`) is:

```sh
mkdir -p /tmp/fakebin
cat > /tmp/fakebin/codex <<'EOF'
#!/usr/bin/env bash
echo '{"type":"thread.started","thread_id":"t-1"}'
echo '{"type":"turn.started"}'
echo '{"type":"item.completed","item":{"id":"item_0","type":"agent_message","text":"hello"}}'
echo '{"type":"turn.completed","usage":{"input_tokens":42,"cached_input_tokens":10,"output_tokens":50,"reasoning_output_tokens":8}}'
EOF
chmod +x /tmp/fakebin/codex

echo "Summarize the README" > /tmp/prompt.txt
PATH="/tmp/fakebin:$PATH" go run ./cmd/fishhawk-runner \
  --run-id 11111111-2222-3333-4444-555555555555 \
  --backend-url http://localhost:8080 \
  --workflow feature_change \
  --stage plan \
  --agent codex \
  --prompt-file /tmp/prompt.txt \
  --bundle-out /tmp/trace.jsonl.gz
```

The fake binary stands in for the real `codex` so the adapter's event-parse, token-accounting, and bundle paths run end-to-end against a deterministic transcript.

### Hosted Actions verification

To verify against the real OpenAI CLI on a hosted Actions runner:

1. Add the repo secret `OPENAI_API_KEY`.
2. Pass `agent: codex` and `openai-api-key: ${{ secrets.OPENAI_API_KEY }}` to the action.

The composite action's `Install Codex CLI` step installs the pinned `@openai/codex@0.169.0` (a specific immutable version per AGENTS.md's run-time-tool pinning rule — never a floating tag) via Node 26 and invokes the `codex` binary by name. For Antigravity, add the repo secret `GEMINI_API_KEY` and pass `agent: antigravity` plus `gemini-api-key: ${{ secrets.GEMINI_API_KEY }}`; the `Install Antigravity CLI` step downloads the pinned `1.5.25` release archive, verifies its SHA-512 checksum, installs `~/.local/bin/agy`, and checks `agy --version`.

### Migration note

Existing Claude Code users need no changes: `agent` defaults to `claude-code` and behavior is byte-identical to before provider selection landed. Opting into Codex or Antigravity is a per-stage (or `defaults.executor`) `executor.agent: codex` / `executor.agent: antigravity` in `.fishhawk/workflows.yaml` plus the matching provider secret (`OPENAI_API_KEY` / `GEMINI_API_KEY`) wired through `openai-api-key` / `gemini-api-key` — nothing else changes.

## Build and test

From the repo root (workspace-aware):

    go build ./runner/...
    go test -race -timeout 20m ./runner/...

Or from this directory directly:

    go build ./...
    go test -timeout 20m ./...

The `-timeout 20m` is deliberate: `cmd/fishhawk-runner` alone takes ~10 minutes under `-race` on a loaded host (#4168 observed ~604s), and a bare `go test` panics that package at Go's default 10m `-test.timeout`. `scripts/test`'s loops pass `FISHHAWK_TEST_TIMEOUT` (default `20m`) for exactly this reason (#3475). `scripts/test single` is a raw passthrough, so a whole-package `single` run needs its own `-timeout` while a `-run`-narrowed one does not.

### Agent builds use `-trimpath` (#4180)

Every agent the runner spawns (plan, implement, review, the verify-fix and base-rebase re-invokes, the conflict-resolution pass) gets `-trimpath` merged into its `GOFLAGS` by `agentenv.Env`, so N lineage worktrees at one base share Go build-cache entries instead of each adding its own (#3901). Consequences for debugging an agent-built binary: recorded file names are module-path-relative (`go help build`, `-trimpath`), so a panic trace shows `github.com/kuhlman-labs/fishhawk/...` paths, and delve cannot find sources on its own. Either rebuild with `GOFLAGS=-trimpath=false` (the opt-out, honored as-is), or point delve at the checkout: `config substitute-path github.com/kuhlman-labs/fishhawk <checkout>` ([delve docs](https://github.com/go-delve/delve/blob/master/Documentation/cli/substitutepath.md)). For a scratch worktree you create yourself (operator or overseer), the runner is not in the loop: see `scripts/README.md` § "Go build-cache bound". Contract and merge rules: `cmd/fishhawk-runner/README.md` § "Agent-env allow-list".

To mirror the implement-stage verify gate locally, run the repo-root wrapper (`scripts/test lint` for golangci-lint per module, `scripts/test verify` for lint + tests). `scripts/test verify` now takes a per-repository lock, and an agent-shell invocation meeting a live holder is REFUSED immediately rather than queued — run `scripts/test single -run TestX ./your/package/...` instead of retrying it. See "Scoped verify" below.

`internal/gitops`'s tests push into `t.TempDir()` bare origins, so this package carries the same git auto-maintenance pin as `cmd/fishhawk-runner` (#3503, extended here by #3507): `internal/gitops/gitmaint_test.go` adds a `TestMain` that writes a one-key `[maintenance]\n\tauto = false\n` gitconfig into its own temp dir and exports `GIT_CONFIG_GLOBAL` at it before `m.Run()`, plus a `TestHarnessDisablesAutoMaintenanceOnLocalPush` that pushes a real commit into a real bare origin under `GIT_TRACE2_EVENT` and fails if the trace shows a spawned `maintenance` child. Deleting the `TestMain` `os.Setenv` line turns it RED under `GIT_CONFIG_GLOBAL=/dev/null go test -run TestHarnessDisablesAutoMaintenanceOnLocalPush ./internal/gitops/...` (the `scripts/test` posture). This package has an extra wrinkle the sibling packages don't: `commit_test.go`'s `gitNoPromptEnv` sets `GIT_CONFIG_GLOBAL` per-test for the #3443 wire-fixture tests, and one of those pushes into a `t.TempDir()` bare origin too — so `gitNoPromptEnv` is repointed at the `TestMain` pin file (falling back to `/dev/null` only if that file was never written) rather than hardcoding `/dev/null`, and `TestHarnessDisablesAutoMaintenanceOnLocalPush`'s `after_gitNoPromptEnv` subtest pins that coupling.

## Scoped verify: the touched-package pre-pass and the one full gate ([E68.39 / #3315](https://github.com/kuhlman-labs/fishhawk/issues/3315))

A long implement stage spends most of its wall clock in `runVerifyFixLoop`, and every iteration used to pay a FULL `scripts/test verify` — the whole `go test -race ./...` loop across every module, whether or not the change touched them. Since #3315 the loop is split into a fast **scoped** form and one authoritative **full** form.

**What the runner injects.** `verifyscope.go` owns the shell/Go contract as package consts, so the Go side has one source of truth:

| Variable | Value | Meaning to `scripts/test verify` |
|---|---|---|
| `FISHHAWK_VERIFY_PACKAGES` | comma-joined repo-relative package dirs | restrict the `go test -race` loop to these packages; skip every module owning none |
| `FISHHAWK_VERIFY_LOCK_OWNER` | `runner` | this is the runner's own gate: **wait** for a live agent-shell holder of the verify lock rather than racing it, and never be displaced by one |

`verifyScopePackages` derives the package set from the stage's scope files: `.go` files only, mapped to their directory (a root-level file → `.`), deduplicated and sorted. It returns the **EMPTY** set — which means *no scoping*, and therefore the FULL form — on every path it cannot present faithfully: any scope path (Go or not) carrying a comma, tab or newline, and any absolute or root-escaping path. Every one of those branches **widens**; none narrows. The shell layer widens independently on a package it cannot bucket into a `go.work` module, so the two layers fail safe in the same direction.

Both values are injected **after** sanitization, through `runBoundedGateArgv`'s variadic `extraEnv` (`verifyScopeEnv` / `verifyLockOwnerEnv`, drop-then-append so an injected entry replaces rather than duplicates a survivor). Neither name is on any gate-env allow-list, so an **ambient** value is already stripped by `sanitizedGateEnv`'s default-deny layer, and both are additionally on `gateEnvDeny` as redundant defence against a future allow-rule re-widening. `extraEnv` is variadic deliberately: every pre-existing call site compiles unchanged, so no second exec path was introduced.

**The loop shape.** Per iteration:

1. stage scope-only, throwaway-commit, resolve the SHA (unchanged);
2. verify that SHA with the **SCOPED** form when a package set was derived and the pre-pass applies — the fast pre-pass, **not** the authority. Under the default (`auto`, #5693 below) the pre-pass applies only to a **verify-fix iteration**, after a fix agent re-invoke: the **first** iteration — and every in-place re-run of it — runs the **FULL** form once instead, as the deciding verify, and step 3 is skipped;
3. the moment the scoped form **passes**, immediately re-verify the **SAME committed SHA** with the **FULL** form, before the `reset --soft`, and adopt its outcome and output.

**First-iteration skip ([#5693](https://github.com/kuhlman-labs/fishhawk/issues/5693)).** The scoped pre-pass pays off on iterations 2..N of a fix loop; on the first iteration it rarely catches anything (about one early scoped catch in 35 measured implements), yet a passing first iteration still paid scoped (~737 s) plus full (~1,172 s). The workflow spec field `executor.verify.scoped_prepass` ([#6000](https://github.com/kuhlman-labs/fishhawk/issues/6000), ADR-161 D6) selects when the pre-pass runs on an ordinary iteration with a non-empty package set; `FISHHAWK_GATE_SCOPED_PREPASS` is its deprecated host fallback:

| Value | Pre-pass runs on |
|---|---|
| `auto` (default; also the empty value) | verify-fix iterations only — after a fix agent re-invoke, the #4036 flake re-run included. The first iteration and its in-place `iter--; continue` re-runs (skipped-gate, lock, temp-fail, infra and auto-format absorbs) run the full form once |
| `always` | every iteration (the pre-#5693 shape) — the no-deploy operational rollback |
| `never` | no iteration: every iteration runs the full form once |

**Where the mode comes from ([#6000](https://github.com/kuhlman-labs/fishhawk/issues/6000)).** On a verify-gated implement stage, `run()` resolves the mode right after the prompt fetch, before any worktree, lock or agent (`resolveScopedPrepass`, through the stage's `demandsource.Recorder`; § "Demand sources"):

1. the served `verify_scoped_prepass` (the stage's resolved `executor.verify.scoped_prepass`) wins: demand source `spec`, level `stage` (a value inherited through `defaults` or `extends` also reports `stage`, because the backend serves the resolved executor);
2. else a non-empty `FISHHAWK_GATE_SCOPED_PREPASS`: demand source `host_fallback`, with one `config_deprecated_source` log line naming the variable and the field, never the value;
3. else `auto`: demand source `default`.

No `--verify-*` flag overrides it. A spec-silent stage therefore runs exactly the host value it ran before #6000. A served value that is not `auto`, `always` or `never` refuses the stage: `runner_failed` `reason=config` names the field, the served value, the accepted members and the remedy (correct the spec value, or upgrade the runner if the member is newer). Nothing is recorded or logged, and there is no fallback to the host value or `auto`. A future enum member therefore needs a runner-first rollout. A stage that is not a verify-gated implement stage never resolves the field and keeps the startup host value; the fix loop is the only reader.

Any other host value (including a wrong-case member) is a startup config error — `runner_failed` `reason=config`, exit 2 — like the other `FISHHAWK_GATE_*` variables, even when the spec will declare the field (the spec is unknown until the prompt fetch). The fail-fast is an operator design decision taken at #5693's plan approval, not an issue requirement. A directly-run full form is the deciding verify: it carries the fresh #4229 absorb nonce, so an outside-only failure at exhaustion stays absorbable. Each skip logs one `verify_scoped_prepass_skipped` line (`iteration`, `mode`). The slice gate, the empty-package-set path, the #4229 absorb re-run, the single-shot gate and the #960 strict re-verify are unchanged. The host fallback is read by the runner process; host-dispatch passthrough to dispatcher-spawned runners is tracked in [#5696](https://github.com/kuhlman-labs/fishhawk/issues/5696), so until then a spec-silent stage on such a runner uses the `auto` default. A spec value reaches every runner through the prompt, so #5696 matters only for the fallback.

Consequences, all deliberate:

- the **#960 verified tree is the FULL form's** — captured only after the full run passed — so the tree that gets pushed is the fully-verified one — with the ONE #4229 exception below. A green-scoped / red-full iteration returns *no* verified tree at all (a decomposition child's eligible implement gate is the other exception: see "Slice gate" below);
- a green-scoped / red-full pair is an **ordinary iteration failure**: with budget remaining the agent is re-invoked with the FULL output; with the budget exhausted the stage demotes to category A exactly as before #3315. A break in a package the scope did not name is still caught **before push**, never deferred to CI;
- both absorbs (the #972/#2645 infra-flake retry, the #3316 auto-format absorb) evaluate whichever form produced the failure, because the outcome and output have been replaced;
- an **EMPTY** package set skips the pre-pass entirely, so a non-Go change pays exactly one full verify per iteration — what it paid before;
- a tolerant infra `skipped` outcome does **not** trigger the full re-verify: it is not a pass, and re-running the full form over gate plumbing that just failed buys nothing.

The #960 strict pre-push re-verify is **always full-form** and never carries the packages variable. `runVerifyGateCommitted` (the `max_iterations == 0` single-shot gate) is full-form everywhere except on a decomposition child's eligible implement gate (see "Slice gate" below).

**The one exception: outside-only flake absorption ([#4229](https://github.com/kuhlman-labs/fishhawk/issues/4229)).** By maintainer ruling, a tree whose FULL verify failed at the fix budget's terminal failure ONLY in packages outside the change (outside the plan scope AND the diff's changed packages), with `scripts/test`'s nonce-gated attest reporting passing patch coverage and test-class module failures, becomes the verified tree after ONE passing scoped re-run of those packages. That tree has NOT passed the full test loop; every touched package passed in the failed full run, and the full ADR-090 merge-candidate verify still runs before merge. Contract, refusal reasons and residuals: `cmd/fishhawk-runner/README.md` § "Outside-only flake absorption at exhaustion".

**Cost, honestly.** An iteration whose scoped form passes pays scoped + full instead of one full, and because the scoped form keeps lint, the doc-line budget, schema-sync, the gate harnesses and both site gates unchanged, those legs are paid twice. The trade is deliberate: iterations 2..N of a fix loop — which is where the long stages come from — pay only the scoped cost when the scoped form fails. Since #5693 the first iteration pays one full form under `auto`: a change that passes saves the scoped run, and a change that fails first pays the full form (rather than the scoped one) before its fix re-invoke. Measured intervals are in the #3315 PR notes. The natural follow-up, deliberately not done here, is letting the scoped form skip the legs the full form will repeat; that would remove the agent's fastest lint feedback.

**Every verify log line names its form.** One iteration can emit two `verify_run` events, so `verify_form_outcome` (`{"form":"scoped"|"full","outcome":…}`) plus the once-per-loop `verify_scope_resolved` line make a green/red pair legible instead of contradictory. `verify_scope_resolved`'s `form` still names the package set's form (`scoped` for a non-empty set) even when the #5693 skip runs the full form; `verify_scoped_prepass_skipped` records each skip, and the `verify_form_outcome` that follows names `full`. `gate_container_timing` carries no form field and is unchanged: read the deciding form from the adjacent `verify_form_outcome` line. Under `auto` a first-iteration gate emits one timing line, not two.

**The lock is a contention guard, not an adversarial control.** The agent's own shell environment is not the runner's, so an agent can set either variable in its own shell. What it cannot do is narrow the **authoritative** gate: the runner invokes that one itself with the packages variable unset. The shell half of the contract — the `--packages` flag, the lock's kind encoding, the wait budget and every degrade — is documented in `scripts/README.md`.

## Slice gate: one scoped verify per decomposition child ([E110.56 / #5498](https://github.com/kuhlman-labs/fishhawk/issues/5498))

A decomposed run used to pay the #3315 scoped pre-pass plus the mandatory full re-verify in every child, then a full merge-candidate pass at fan-in. The slice gate lets a decomposition child's implement gate run ONE scoped verify over the slice's **reverse-import reach**. The parent's fan-in merge-candidate pass stays the single full verify and the merge precondition (ADR-090 D3/D5; ADR-096 D4 as kept by ADR-098). That pass always verifies with a nil (full) package scope, and its `merge_candidate_verified` rows carry `gate_shape: "full"` with `gate_shape_source: "contracted"`.

**Where it applies.** Only a decomposition child's **non-fix-up implement** stage (`sliceGateApplies`): its verify-fix loop verifies and its single-shot gate verify. These paths stay byte-unchanged and emit no `verify_slice_gate` event:

- the #960 pre-push strict re-verify and its in-place re-runs, which stay full on a child;
- the #4229 absorb re-run, which keeps its outside-package scope;
- every child fix-up;
- the merge-candidate pass, diff coverage and counterfactuals.

The hook context is call-local to the one deciding verify call, so no other caller can inherit it.

**Inputs.** The server serves `slice_gate` on `/prompt` and `/prompt-render` for a child implement stage only. `full_gate_paths` is the union of the workflow spec path and the declared `verdict_transfer` `global_surface`, `doc_check_inputs` and `opaque_paths`; `inert_paths` is `inert_paths`. An `unavailable_reason` reports a surface the server cannot serve. An absent key means not offered, and the gate is full.

**Phase 1 (`planSliceGate`, `slicegate.go`).** Rules apply in order, each over the whole scope, and the first match decides:

1. the key is absent → `slice_gate_not_offered`;
2. an unavailable reason passes through: `surface_undeclared`, `invalid_surface:<entry>`, `surface_incomplete` or `surface_unreadable`;
3. an empty scope (the `git add -A` fallback) → `empty_scope`;
4. a scope path that is empty or absolute, that carries a comma, tab, newline, CR, NUL or backslash, or that is not in clean form (a `..` or `.` segment, a doubled slash) → `undecodable_path`;
5. a trailing-slash directory prefix or any glob metacharacter `* ? [ ] { }` → `non_concrete_scope_entry:<entry>`;
6. `go.work`, `go.work.sum`, `go.mod` or `go.sum` at any depth → `go_module_file:<path>`;
7. a root-anchored doublestar match on `full_gate_paths` → `global_surface:<path>`. Matching uses the same `doublestar.Match` semantics as `backend/internal/basedelta`, pinned from both modules by `testdata/wire/slice_gate_prompt.json`.

Anything else is eligible.

**Isolation (ADR-063; ADR-090 A3.7, amended on [#5524](https://github.com/kuhlman-labs/fishhawk/issues/5524)).** The hook reads the gate-isolation selection once, through the same memoized `gateIsolation.selection` the gate exec reads, before any load (`sliceGateLoaderFor`). A hosted profile widens first, whatever the path. Under a non-hosted profile there are two routes:

- a host path, `clone` (which includes the unconfigured host exec) or `clone-sandbox`, gets the host reach load below;
- the `container` path gets the container reach load, which runs inside the gate image.

A hosted profile, a refused selection or any other value widens to `gate_isolation_not_host:<hosted|refused|path|unknown>`, and neither load runs. The routes are an allowlist, so a new path fails closed.

**Host reach load (`slicereach.go`).** The loader starts its `sliceReachLoadTimeout` bound (2 minutes) before it touches the clone. The bound covers every metadata read, the walk and the `go list`. It is not charged to the #4023 gate budget and is not clipped by it: the load runs after materialization and before the verify phase starts. The steps are:

- Before any metadata read, the loader refuses a symlinked or non-regular `go.work`, `go.work.sum`, `go.mod` or `go.sum` at the root, at each `use` directory and at each filesystem `replace` target. It uses the predicate the container module seed uses (`gateiso.RequireRegularModuleMetadata`). Each read is size-capped and ctx-bounded.
- It refuses a `use` or `replace` that resolves outside the clone.
- It walks every `.go` file with an imports-only parse that ignores build constraints, refusing a symlinked or non-regular file.
- It runs one `go list -e -json` whose env appends these pins last: `GOWORK`, `GOPROXY=off`, `GOTOOLCHAIN=local`, `GOFLAGS=`, `CGO_ENABLED=0`, `GONOPROXY=`, `GOPRIVATE=`, `GONOSUMDB=`, `GONOSUMCHECK=`, `GOINSECURE=`, `GOENV=off`, `GOCACHEPROG=` and `GOSUMDB=off`. With those pins, a module that is not already cached is never fetched, and the load widens instead. `GOSUMDB=off` matters in workspace mode: there a missing `go.sum` or `go.work.sum` line is not a hard error, so the go command checks even a cached module against the checksum database, and under `GOPROXY=off` it dials that database directly.

The edges are the union of the `go list` and walk imports, tests included.

**Container reach load (`slicereachcontainer.go`, #5524).** On the container path the same load runs inside the gate image, and the host runs no `go list` and no parse over agent-authored files:

- **Helper.** `cmd/fishhawk-runner/slicereachhelper/main.go` is a stdlib-only port of `slicereach.go`, so it compiles offline in any Go image. It re-implements the Lstat predicate and keeps the containment checks, walk, imports-only parse, `go list` argv, env pins and its own 2-minute bound. It reads `go.work` and `go.mod` through `go work edit -json` and `go mod edit -json`. The runner embeds it and passes it base64-encoded (no newlines) in `FISHHAWK_SLICE_REACH_HELPER_B64`, with a fresh nonce in `FISHHAWK_SLICE_REACH_NONCE`.
- **Exec.** The fixed argv is `sh -c` over `set -eu; d=$(mktemp -d); printf "%s" "$FISHHAWK_SLICE_REACH_HELPER_B64" | base64 -d > "$d/main.go"; cd "$d"; exec env GOWORK=off GOFLAGS= CGO_ENABLED=0 GOENV=off GOCACHE="$d/gocache" go run ./main.go /work`. The helper builds in its own fresh `GOCACHE`, never the gate's shared cache volume, so a build-cache entry an earlier gate exec planted cannot stand in for it; the cost is a cold helper compile per exec, about 2 seconds in the gate image. It enters `runGateInContainer` directly, never the host exec switch, and calls no `markSeamReached`, because it is not a gate verdict. It has the verify's mounts, `--network=none`, sanitized env and launch marker, and provisions no gate service (`withoutGateServices`).
- **One seed per tree.** The reach exec runs ADR-063's container module seed. Once that seed succeeds, the exec hands the seeded caches to the next container exec on the same clone, the deciding verify, which runs no seed of its own (`withSeedHandoff`). It hands them on whatever the exec's outcome, a launch failure or a timeout included. Only a seed that fails or refuses hands nothing on, and the verify then seeds as before. That seed is the only host-side module-metadata step. A declared `gate_container` also runs its existing host-side image resolution on the reach exec, as on every container exec (the committed-Dockerfile reads and screen, and a build on a cold tag). That resolution is not handed on: the verify repeats the reads and the screen and finds the built tag.
- **Result.** The helper's last write is one `FISHHAWK_SLICE_REACH_RESULT <nonce> <json>` line, and it exits 0 for a graph and for a refusal. The host requires exactly one line carrying this exec's nonce, with at most 32 MiB of JSON, no unknown field and no trailing data. A reason passes only from the fixed vocabulary (`reach_unsupported_workspace[:…]`, `reach_load_failed:…`, `reach_dir_outside_clone:…`), with no control character and no graph. A graph must be non-empty. Every key, edge and emittable dir must be a node and either `.` or a clean, relative slash path with no `..` segment and no control character.
- **Bound.** `sliceReachContainerTimeout` (4 minutes) is the reach exec's own timeout and nothing else's. The credential probe, image resolution, pull or build, the passwd read, the cache-volume prepare and the seed keep their own existing bounds. None of them is charged to the #4023 gate budget.

**Phase 2 (`sliceGateResolveReach`).** This step maps the scope onto that graph:

- A `.go` path seeds its own package dir.
- Any other path seeds every ancestor dir that is a package. With none, a path matching `inert_paths` contributes nothing. This is a deliberate departure from ADR-124 D3, which says an inert entry never removes a path from graph reach. The slice gate also has no ADR-098 D2 data-read edges and no shared-artifact rule.
- The reach is the reverse-import fixed point of the seeds, restricted to the dirs `go list` reported.

**Reuse.** The hook caches one result per (tree SHA, scope digest). In-place re-runs (temp-fail, lock contention, infra flake, skipped gate, the #4036 flake re-run) reuse it without reloading. After the #3316 auto-format absorb, `carry()` reuses the result once for the reformatted tree. The cache serves both routes. With it, the worst-case added wall time is one load per distinct committed tree: the host bound, or the container exec bound plus that exec's pre-exec steps.

**Closed reason vocabulary.** Every widening is the full form, with one of these fixed tokens and never file bytes, parser text or go-command output:

| Source | Reasons |
|---|---|
| phase 1 | `slice_gate_not_offered`, the served `unavailable_reason`, `empty_scope`, `undecodable_path`, `non_concrete_scope_entry:<entry>`, `go_module_file:<path>`, `global_surface:<path>` |
| isolation | `gate_isolation_not_host:<selection>` |
| container | `reach_container_unavailable:` + a non-executed disposition (`refused`, `unavailable`, `checkout_refused`, `launch_failed` for a runtime exit 125/126/127 before the script starts), `not_container_path` (the loader's own selection re-check) or `lint_cache_dir`; `reach_container_exit:<code>` (a non-zero exit, logged as `slice_reach_container_failed` with the output tail, which never enters the reason; a parent ctx cancelled mid-exec reports `-1`); `reach_container_output_unparseable`; an exec timeout is `reach_load_failed:load_timeout` |
| workspace | `reach_unsupported_workspace`, `reach_unsupported_workspace:metadata_not_regular:<root\|use\|replace>`, `reach_dir_outside_clone:<importpath>` |
| load | `reach_load_failed:` + one of `load_timeout`, `metadata_too_large:<path>`, `gomod_unreadable:<path>`, `unparsable_go_file:<path>`, `walk_failed:<path>`, `import_not_package:<importpath>`, `go_list_exit`, `go_list_malformed_json`, `go_list_stdout_cap`, `package_error:<importpath>`, `no_module:<importpath>`, `no_packages`, `unwalked_package_dir:<importpath>` |
| mapping | `unmapped_go_path:<path>`, `unclassified_path:<path>`, `no_reach_packages`, `reach_is_everything`, `reach_too_large` (joined value over 64 KiB), `undecodable_path` (a package dir with a comma, tab, newline or CR) |

Every reason is bounded to 256 bytes.

**Evidence.** Each hooked gate decision appends a `verify_slice_gate` event. The event carries the shape (`slice_scoped` or `full`), the reason, at most 50 package dirs, the package count and the iteration. On the loop path, `verify_summary` also gains `gate_shape`, `gate_shape_reason` and `gate_packages_count`. Those fields are trace-only: `gate_evidence`'s `verify_summary` digest does not carry them, so the implement review sees the shape only through the scoped-shape detail sentence. The single-shot path emits no `verify_summary`, so there `gate_shape` reaches no `gate_evidence` digest at all, and the `verify_slice_gate` event is the only record.

**Residuals.** The fan-in full pass backstops each of these. They cost a later, slower failure routed as a parent fix-up, never a merge escape.

- Tests that read other packages' source as data are invisible to the import graph. Examples are the wire-contract parity scans and the audit-category emission scan.
- Declared-inert docs that Go tests read as data contribute no reach. A repository that wants them to force full declares them in `global_surface` or `doc_check_inputs` instead.
- On a host path, a host-excluded dir (for example one whose only file has a build tag the host never sets) is traversed but not emitted. The walk closes the import-graph half of the GOOS/tag gap, not the execution half. On the container path the helper's `go list` runs in the verify's own image, so the gap does not arise.
- Patch coverage is skipped in the scoped form and enforced only at fan-in.
- Only the load timeout bounds two file classes the Lstat checks miss. The first is `vendor/` and nested-module metadata that the predicate does not cover. The second is the non-`.go` source files (`.c`, `.s`, `.h` and similar) that `go list` opens in each listed package dir to read build-constraint headers. The walk Lstats only `.go` files, so a FIFO or symlink with one of those extensions reaches the go subprocess. The worst case is a `reach_load_failed:load_timeout` that widens to full once per tree.

**When the saving holds.** On a host path the saving depends on a warm host module cache; a cold one widens through `package_error`. A hosted selection widens through `gate_isolation_not_host`. On the container path each distinct tree pays one extra container exec before its verify. A tree that cannot yield a reach pays image resolution and a container start before it widens: one with no root `go.mod` or `go.work`, or an image without `go`, `sh`, `mktemp` or `base64`. A cheap pre-check for those trees is a possible follow-up; none is added. In the post-merge split of `slice_scoped` from `full` by reason, a high share of `package_error`, `gate_isolation_not_host` or `reach_container_*` is the signal that the slice gate is not paying for itself.

The verify-fix loop arm (the skipped full re-verify, the nonce rule and the outside-relation outcomes) is documented in `cmd/fishhawk-runner/README.md` § "Committed-tree verify-fix loop (#651)".

## Gate isolation (ADR-063 / [E51.1 / #2134](https://github.com/kuhlman-labs/fishhawk/issues/2134))

Every spec-supplied gate command — the committed-tree verify gates, the
`diff_coverage` measurement and the auto-format absorb — reaches the runner's
ONE gate-exec seam, `runBoundedGateArgv`, and since #2134 that seam is also
where the execution PATH is chosen. The pure pieces live in
[`runner/internal/gateiso`](internal/gateiso/README.md) (the long-form
contract); `cmd/fishhawk-runner/gateisolation.go` is the runner-side glue.

**Runner host requirements (operator checklist).** The `container` path needs
a SAFE local container runtime (docker over a local unix socket, or rootless
podman with its socket service) AND a gate image (`FISHHAWK_GATE_IMAGE` or a
declared `gate_container`). Without both, `auto` takes the fallback at reduced
isolation, `clone-sandbox` on Linux or `clone`; macOS has no unprivileged
no-network sandbox, so there `auto` without an image selects `clone` (full host
network and host-filesystem read). Never hand a gate the host Docker socket:
do not mount `/var/run/docker.sock` into a runner or gate container
(docker-outside-of-docker classifies UNSAFE). Declare
`FISHHAWK_DEPLOYMENT_PROFILE` on every runner host (`self-hosted` | `hosted`;
unset is `local`); `hosted` refuses every non-container path instead of falling
back. The per-path table and the per-feature limits are in
[`docs/deploy/self-hosted.md`](../docs/deploy/self-hosted.md) § "Runner gate
isolation (ADR-063)"; the hosted half is in
[`docs/deploy/hosted-regional.md`](../docs/deploy/hosted-regional.md) § "Runner
gate isolation under hosted".

**Eleven startup variables.** `FISHHAWK_GATE_ISOLATION` (`auto` default |
`container` | `clone-sandbox` | `clone`), `FISHHAWK_GATE_IMAGE` (empty default
— the container path is unavailable without it, so a default runner's
behaviour is unchanged except for the clone materialization below; for this
repository the recommended value is the digest-pinned in-repo `fishhawk-gate`
image, `deploy/gate-image/README.md` (E51.17 / #3966); a project can instead
declare its gate image in the spec through workflow-v2 `gate_container`
(E51.3 / #2136, below), which beats this variable — **set it for this repository ONLY together with
`FISHHAWK_GATE_SERVICES=postgres`, and only after the operator walk below is
green**: without the service, `auto` prefers the container path, where
`pgtest` fails closed with no database and every verify is red),
`FISHHAWK_GATE_SERVICES` (empty default; `postgres` is the only member — the
services the container path provisions beside each gate exec,
[#2137](https://github.com/kuhlman-labs/fishhawk/issues/2137); ignored with a
`gate_services_ignored` log line on every other path; the future spec mapping
is the reserved workflow-v2 `gate_container.services` key),
`FISHHAWK_GATE_POSTGRES_IMAGE` (default `postgres:16.16-alpine`; pin it by
DIGEST),
`FISHHAWK_DEPLOYMENT_PROFILE` (`local` default | `self-hosted` | `hosted`),
`FISHHAWK_GATE_IMAGE_ALLOWLIST` (empty default; the operator image allowlist a
declared `gate_container` image and every base of a declared build must pass)
`FISHHAWK_GATE_BUILD` (`allow` | `deny`; empty = the profile default,
`hosted` deny), `FISHHAWK_GATE_CACHE` (`process` default | `off`; the
container path's build-cache posture, E51.18 /
[#3967](https://github.com/kuhlman-labs/fishhawk/issues/3967), below),
`FISHHAWK_GATE_DOCKER_CONFIG` (empty default = a runner-owned credential-free
docker config; an absolute path names an operator-prepared docker config dir
for private registries, validated at startup and never removed, E51.26 /
[#4046](https://github.com/kuhlman-labs/fishhawk/issues/4046), below), and
`FISHHAWK_GATE_MEMORY` / `FISHHAWK_GATE_CPUS` (empty default = unbounded; the
container path's per-container `--memory` / `--cpus` bound on each gate
container and each Postgres service, a CPU bound also lowering the gate's
`GOMAXPROCS` / `FISHHAWK_TEST_P` defaults; ignored with a `gate_bounds_ignored`
line elsewhere, E114.9 /
[#5663](https://github.com/kuhlman-labs/fishhawk/issues/5663),
`internal/gateiso/README.md` § "Resource bounds (#5663)"), and
`FISHHAWK_TEST_OVERLAP` (`0` | `1`, empty default = `0`: verify gates run
the sequential loop unless the operator opts in with `1` in `.env` plus a
stack reload, while standalone `scripts/test` overlaps by default;
`scripts/test`'s module-lane switch, #5819: the runner validates it at
startup and pins its value into EVERY gate on every path, after the caller's
extras, so neither an ambient value nor a caller extra decides it; the host
dispatcher carries it from `.env` and a change takes effect at the next stack
reload;
`scripts/README.md` § "Module lanes (#5819)"). A
bad value (an unknown `FISHHAWK_GATE_SERVICES` member, allowlist entry, `FISHHAWK_GATE_CACHE` value, defective `FISHHAWK_GATE_DOCKER_CONFIG`, a malformed, below-floor or above-host `FISHHAWK_GATE_MEMORY` / `FISHHAWK_GATE_CPUS`, or a `FISHHAWK_TEST_OVERLAP` other than `0` / `1` included), or `hosted`
with an explicit fallback mode, fails the runner with
`runner_failed reason=config` before it contacts the backend; a valid config
logs `gate_isolation_configured` (including `credentials`: `anonymous` |
`operator_config`), and the first gate exec logs
`gate_isolation_selected` with the whole selection (path, inputs, the classified
runtime endpoint, the reason, and on the container path the credential
posture).

**Evidence (#2135).** When a gate reaches the exec seam
(`runBoundedGateArgvDisposed`, a refusal included) the runner marks the
selection RECORDED, and the pre-pack `composeGateEvidence` call folds it into
`gate_evidence` as a flat, pre-redacted `gate_isolation` member carrying the
precise `path` and its `class` (`container | fallback | refused`), the selection
inputs, the detected runtime (endpoint raw value and socket path excluded) and
`container_unavailable`. On the container path it also carries `credentials`
(`anonymous` | `operator_config`, E51.26 / #4046), the posture every runtime
CLI call of the stage ran under; it is absent on every other path. The member
comes only from the runner's own record,
never from a stream event; it is absent when no gate reached the seam (plan
stages, the working-tree verify gate), leaving the payload byte-identical.
Contract: `internal/gateiso/README.md` § "Evidence (#2135)".

**Declared gate image (E51.3 / [#2136](https://github.com/kuhlman-labs/fishhawk/issues/2136)).**
A workflow-v2 `gate_container` (`{image}` or `{dockerfile, context}`, stage
beats workflow) arrives on the fetched prompt and `run()` declares it before
any gate. Precedence: stage > workflow > `FISHHAWK_GATE_IMAGE` > the
clone-sandbox / clone fallback. `EvaluateImagePolicy` applies the per-profile
rules (a tag-only ref warns in `local` / `self-hosted` and is refused in
`hosted`; `hosted` refuses every declared image or build while the allowlist
is empty; builds are denied by default in `hosted`). The container path then
pulls the image (10-minute bound, under the runner-pinned docker config:
credential-free by default, `FISHHAWK_GATE_DOCKER_CONFIG` for a private image) and
runs it by `name@<registry digest>`, or builds the COMMITTED context at the
gate's head SHA with `--network=none` after a static, deny-by-default
Dockerfile guard, cached by a git-derived content digest. A policy, source or
Dockerfile refusal is `gateRefused`; a pull, inspect, digest or build failure
is `gateUnavailable` — both category C, neither reaches the fix agent, and
neither falls back to `FISHHAWK_GATE_IMAGE`. A declaration the selected path
cannot honour runs the host fallback in `local` / `self-hosted` with a
`gate_container_unhonored` log line and a `declared_unhonored` evidence marker;
`hosted` refuses. The `gate_isolation` evidence gains the image source, the
final deciding gate's digest / image id / build context digest, and
`distinct_images_count`. Contract: `internal/gateiso/README.md` § "Declared
gate image".

**The four paths.** `container` (a safe LOCAL docker/podman daemon + an image:
`--network=none --cap-drop=ALL --security-opt=no-new-privileges --entrypoint ''`,
every invocation — run and `rm -f` — bound to the validated socket with
`--host`/`--url unix://<socket>` so a later context switch cannot redirect it,
four bind mounts only — the checkout and three EMPTY per-exec caches (under
`FISHHAWK_GATE_CACHE=process` the build and lint caches are instead the runner
process's named cache volume, below), the
module cache seeded host-side under the sanitized env with `GOTOOLCHAIN=local`
and refused when the checkout's module metadata reaches outside the checkout —
the sanitized gate env via `-e` with `FISHHAWK_GATE_CONTAINER=1` pinned, a
runner-generated read-only `/etc/passwd` naming the caller uid, `rm -f` after a
timeout); `clone-sandbox` (Linux
`unshare -rn`, probed not assumed); `clone` (host exec — the pre-#2134
behaviour); `refused` (the gate never runs). `auto` prefers container, then
sandbox, then clone; `hosted` refuses every non-container path. A refusal is
**category C** — never absorbed as an infra flake, never handed to the fix
agent (`verify_gate_refused`), and `runVerifyCommittedTree` reports `failed`,
never the tolerant `skipped`. So is a container pre-exec failure whose cause
is the HOST (visible-cache / lint-cache creation, the mount guard, the host
`GOMODCACHE` probe or `go mod download` on an offline host, endpoint binding,
any gate-service provisioning step):
`verify_gate_unavailable` / `errGateContainerUnavailable`, same treatment.
So is `launch_failed` (#5408, ADR-102 A1): the container runtime exited
125/126/127 before the committed-tree verify's launch-marker line, so the
command never started — category C, merge-candidate `not_executed` /
`verify_gate_launch_failed`, never the fix agent; see
`runner/internal/gateiso/README.md` § "Never-executed gates → category C".
All are classified on the OUT-OF-BAND `gateDisposition` the gate seam returns
beside the output (#3448) — never by matching the `gate isolation refused:`
text, which is untrusted verify output and survives only as the operator-facing
message. A seed refusal of the checkout's OWN metadata
(`gateiso.ErrSeedCheckout`) is tree-attributable and stays on the fix-agent
path. Any other seed failure is `gateUnavailable`, so category C
(`verify_gate_unavailable` / `errGateContainerUnavailable`) at both classifying
gates, for an open-PR stage and a decomposition child alike (#5810). A
transient module-proxy transport error (HTTP/2 stream `INTERNAL_ERROR`,
`connection reset by peer`, a proxy 5xx, or a network / TLS-handshake /
response-header timeout) is re-run at most twice with a 2s / 5s backoff inside
the one 5-minute seed budget, logging `gate_seed_retry`; a failure that
survives says `persisted through N attempts`. A deterministic seed error
(`ErrSeedCheckout`, an offline `no such host`, a proxy 4xx, the seed's own
deadline) is never retried. Where the workflow requires the
`verification_reported` outcome, the backend's trace-time policy
re-evaluation (`backend/internal/server/trace.go`, the
`verify_gate_no_verdict` arm) reads the `no_verdict` the runner declares on
that gate's `verify_run` and records the same category C before the runner's
own `/pull-request` failure report arrives, and that report keeps it (#5812).
A never-executed `skipped` gate (tmp-dir / clone) declares nothing and is
still filed category B (#5833). `runVerifyCommittedTree` has six production call sites; the four at the
two classifying gates read the disposition, and the #960 strict re-verify pair
reads it only for its timed-out, exit-code (73 / 75) and launch-failure arms. Long-form: `runner/internal/gateiso/README.md` § "Never-executed
gates → category C".

**OOM-killed gate → no verdict (ADR-102 Amendment A2, [#5807](https://github.com/kuhlman-labs/fishhawk/issues/5807)).**
Only on a memory-bounded runner (`FISHHAWK_GATE_MEMORY` set): the gate
container is retained after exit (no `--rm`, label
`org.fishhawk.gate-container=1`) and removed by the runner afterwards. A
launched, non-timed-out, non-zero exit is inspected for the runtime's own
`State.OOMKilled` on the gate container and on its Postgres service container
when one is provisioned. An affirmative `true` returns the `gateOOMKilled`
disposition plus a runner-authored trailer. `false`, a failed read or
unparsable output keeps the existing classification, and exit 0 is never
inspected. Unbounded runners keep the same argv and run no read. Like
`launch_failed`, it is read from the out-of-band disposition, never from the
output, and it takes precedence over exit 75 and 73. The verify-fix loop, the
single-shot gate, the #960 strict re-verify and reverify-resume end category C
with a reason beginning `verify gate OOM-killed:` that names
`FISHHAWK_GATE_MEMORY=<value>`. They never call the fix agent and never re-run
in place. The merge-candidate verify reports `not_executed` /
`verify_gate_oom_killed` and routes no fix-up. An OOM-killed #4229 scoped
flake-absorb re-run keeps the earlier full verify's category (A2.6). The
runner declares `no_verdict: oom_killed` on the OOM-attested committed-tree
`verify_run` (`noVerdictWire`), so the backend's `verify_gate_no_verdict` arm
records the stage row category C. That reason also names the
`FISHHAWK_GATE_MEMORY` remedy. One case stays B: an OOM-attested re-run that
shares its head or tree with an earlier executed red, under #5812's guard
(A2.6). The `diff_coverage` measurement reads the same disposition. An
OOM-attested coverage command records evidence outcome `not_measured` (never
`failed`) with a reason naming `FISHHAWK_GATE_MEMORY=<value>`.
`applyDiffCoverageNotMeasured` fails the stage category C ONLY while `res.OK`
is still true. A stage that already failed (category A from the fix loop, B
from the fatal arm or an earlier gate, or C) keeps its category and reason,
and only the evidence is recorded. The backend's `diff_coverage_not_measured`
trace arm routes a sole `diff_coverage` violation over a `not_measured`
record to category C, unless the verification signal is `failed`. Long-form:
`runner/internal/gateiso/README.md` § "OOM attestation (ADR-102 A2)".

**What changed for EVERY runner, image or not.** Both gate sites'
throwaway checkout is now an INDEPENDENT `--no-hardlinks` clone
(`materializeGateCheckout`) instead of a `git worktree add --detach`: a linked
worktree shares the primary's refs, objects and hooks, so a gate that ran
`git update-ref` or wrote a hook planted it in the operator's repository. The
clone has its own git common dir, so `scripts/test verify`'s per-repository
lock (#3315) would key there and contend with nothing; the runner injects
`FISHHAWK_VERIFY_LOCK_PATH` naming the PRIMARY's lock on every host path
(`verifyLockPathEnv`, after sanitization like the owner marker) and leaves it
out on the container path, where the primary is unreachable. The variable is
on `gateEnvDeny` and the CLI's `verifyEnvDeny`, so an ambient value never
reaches a gate. `acceptancetree.go` is NOT a gate site: the acceptance
merge-candidate checkout stays a linked worktree by design (its posture is
prompt-directed read-only + egress containment, ADR-050), and no spec-supplied
command runs in it.

**Safe runtime means the EFFECTIVE endpoint.** `gateiso.DetectRuntime`
requires `DOCKER_HOST` (if set) AND the active docker context's
`Endpoints.docker.Host` to BOTH be a local, dialable unix socket (podman:
`RemoteSocket.Exists && Rootless` plus a local-unix connection); `tcp`/`ssh`/
`npipe`, an unresolvable node, and a runner that is itself inside a container
(docker-outside-of-docker) are UNSAFE with a named reason. The mount guard
`EvalSymlinks` every bind-mount source and refuses `/run`, `/var/run`, a
symlink outside the permitted roots, any socket within a depth-8 walk, and the
detected daemon socket. The host `GOMODCACHE` is never mounted: each container
exec seeds a fresh empty module cache host-side through a `file://` proxy and
runs with `GOCACHE` and the lint cache in the runner process's cache volume
(`FISHHAWK_GATE_CACHE=process`, below) — or, under `FISHHAWK_GATE_CACHE=off`
or a degraded cache step, cold per-exec ones (the pre-#3967 cost of the
opt-in container path).

**Two documented, test-pinned residuals (approval condition 6).** The profile
is DECLARED, not detected — a hosted deployment that forgets
`FISHHAWK_DEPLOYMENT_PROFILE=hosted` gets fallback, not refusal; and the
socket walk is bounded to depth 8. Neither is to be widened silently.

**Dogfood consequence.** macOS has no unprivileged no-network sandbox, so with
no image configured `auto` selects `clone` — today's behaviour plus the clone
materialization and the lock-path injection. This repo's own
`scripts/test verify` needs a Postgres, which neither the `--network=none`
container nor the Linux sandbox's netns can reach on their own. On the
CONTAINER path the runner provisions one (below); the Linux sandbox path has
no service, so a Linux host that would otherwise select `clone-sandbox` runs
the container path or sets `FISHHAWK_GATE_ISOLATION=clone`.

**Gate services (ADR-063 #2137 addendum).** With
`FISHHAWK_GATE_SERVICES=postgres` and the container path selected, each
container exec gets its own Postgres service: a fresh labelled named volume
`fishhawk-gate-svc-<12 hex>`, the service started `--network=none
--cap-drop=ALL --security-opt=no-new-privileges --user postgres` with no
published port, no host path and PGDATA on a RAM-backed, uncapped tmpfs (a
stated residual), readiness (logs FIRST for
the init-complete line, then `pg_isready`), a bootstrap of the role
`fishhawk` (`LOGIN CREATEDB CREATEROLE BYPASSRLS NOSUPERUSER NOREPLICATION`,
#4050: the backend suite needs RLS bypass and probe-role creation;
`NOSUPERUSER` closes the escape route, PostgreSQL 16's `CREATEROLE` bound is
enforced by a bootstrap version guard that refuses a pre-16 image, and
`BYPASSRLS` affects row visibility only), the socket volume mounted
READ-ONLY at `/pgsock` with
`FISHHAWK_TEST_PG_URL=postgres://fishhawk:fishhawk@/fishhawk?host=/pgsock&sslmode=disable`
pinned last, and `rm -f -v` + `volume rm -f` on every exit. The superuser
credential never enters the gate container. Per-step bounds — `volume create`
1m, `run -d` 5m (a cold image pull), readiness 90s (15s per probe), bootstrap
1m — sit OUTSIDE the gate's own timeout; any provisioning failure is
`gateUnavailable` (category C, the gate never runs, never the fix agent).
Every container exec, services or not, also pins `FISHHAWK_GATE_CONTAINER=1`
and mounts a runner-generated read-only `/etc/passwd` (read from the image by
a `--network=none --cap-drop=ALL --security-opt=no-new-privileges`,
user-pinned helper, written fresh per exec; a failure degrades with
`gate_passwd_unavailable`). Long-form: `internal/gateiso/README.md` § "Gate
services (#2137)".

**Leaked gate services — manual cleanup.** A failed teardown logs
`gate_service_cleanup_failed`; a runner SIGKILLed mid-exec runs no teardown
at all. Every service container and volume carries the
`org.fishhawk.gate-service` label, so with no runner live:

```sh
docker rm -f -v $(docker ps -aq --filter label=org.fishhawk.gate-service)
docker volume rm $(docker volume ls -q --filter label=org.fishhawk.gate-service)
```

(`podman` takes the same arguments.)

**Gate cache volume (E51.18 / [#3967](https://github.com/kuhlman-labs/fishhawk/issues/3967)).**
Under `FISHHAWK_GATE_CACHE=process` (the default) the container path keeps
`GOCACHE` and the golangci-lint cache in ONE named volume per runner PROCESS —
`fishhawk-gate-cache-<run id>-<stage id>-<12 hex>`, labelled
`org.fishhawk.gate-cache`, mounted read-write at `/gatecache`
(`GOCACHE=/gatecache/gocache`, `GOLANGCI_LINT_CACHE=/gatecache/lintcache`) —
minted on the first container exec and reused by every later one of that
process (scoped verify, full verify, `diff_coverage`, fix iterations,
absorbs). A runner process serves one stage of one run (`run()` binds the
run/stage ids once via `bindOwner`), so no gate ever reads a cache another
run's gate wrote; an exec for a different run/stage mints its own. Before
EVERY exec the runner runs `volume create` (idempotent), a contained prepare
helper (subdirectories owned by the gate uid) and a write check under the
gate's own user pin; any failure DEGRADES that exec to the per-exec caches
with `gate_cache_volume_unavailable` naming the step — never a refusal, never
a verdict. The module cache stays per-exec and host-seeded. Each container
exec logs one `gate_container_timing` line (`cache`, `cache_ms`, `seed_ms`,
`service_ms`, `exec_ms`). The volume is removed at process exit
(`gate_cache_volume_removed`, or `gate_cache_volume_cleanup_failed`); a runner
SIGKILLed mid-stage leaves it behind, so with no runner live:

```sh
docker volume rm $(docker volume ls -q --filter label=org.fishhawk.gate-cache)
```

The local default is UNCHANGED (the container path stays opt-in via
`FISHHAWK_GATE_IMAGE`) until the opt-in three-way measurement
(`TestGateMeasure_ThreeWayFullVerify`) records numbers against the decision
rule. Boundary, residuals, measurement procedure and rule:
`internal/gateiso/README.md` § "Persistent cache volume".

**Runtime CLI credentials: a locked macOS screen no longer hangs a pull
(E51.26 / [#4046](https://github.com/kuhlman-labs/fishhawk/issues/4046)).**
The docker CLI resolves credentials for EVERY registry it talks to, an
anonymous public pull included, through the config's `credsStore` /
`credHelpers`. Docker Desktop's default `~/.docker/config.json` carries
`"credsStore": "desktop"`, and `docker-credential-desktop get` →
`docker-credential-osxkeychain` blocks in `SecItemCopyMatching` for as long as
the macOS SCREEN is LOCKED (operator spike 2026-10-06, from the unified log:
the helper blocked minutes after the lock and answered in 0.1s after the
unlock, while a `credsStore`-free pull succeeded with the screen still locked).
Before #4046 the runner inherited that config, so an unattended laptop's
pulls hung silently until each step's bound. Now every post-selection runtime
call (pull, inspect, build, passwd read, cache volume steps, service
lifecycle, gate `run`, kill, cleanup) runs with `DOCKER_CONFIG` pinned by
`gateiso.Runtime.BindEndpointEnv` to a config the runner chose:

- **Default `anonymous`:** a runner-owned temp dir whose `config.json` holds
  only `{"auths":{"fishhawk.invalid":{}}}` plus the `cliPluginsExtraDirs`
  carried forward so `docker buildx` still resolves — no `credsStore`, no
  `credHelpers`. The one auths entry is a credential-free placeholder, and it
  is what keeps the keychain out: with an EMPTY auths map the docker CLI
  auto-detects the platform default helper (`docker-credential-osxkeychain`
  on darwin, `-pass` / `-secretservice` on linux) when it is on `PATH` and
  consults it even for an anonymous public pull. With the placeholder no
  helper and no keychain is touched, so only a public image pulls. The dir is
  removed at runner exit, after the cache volumes. The operator's interactive
  config is never used for credentials (it is read only for its
  `cliPluginsExtraDirs` key).
- **Opt-in `operator_config`:** `FISHHAWK_GATE_DOCKER_CONFIG=<dir>` names an
  operator-prepared config for a private gate, service or build-base image
  (e.g. `credHelpers` scoped to one registry, or a token that needs no
  keychain). Before pulling, the runner probes each helper that config would
  invoke for an image this exec pulls, under a 20s bound; a blocked helper
  fails the exec `gateUnavailable` (category C) with
  `container_credentials_blocked: credential helper docker-credential-<name>
  did not answer within <bound> for <server> (a locked keychain/screen, or a
  slow network-backed helper)` instead of a silent 10-minute pull timeout. A
  probe cut short by the stage's own cancellation is reported as cancelled,
  never as blocked.

Under the anonymous posture a declared-image pull failure appends the
`FISHHAWK_GATE_DOCKER_CONFIG` remedy to its reason. Runtime DETECTION
(`docker context show` / `inspect`, `version`) runs before selection with the
inherited env and invokes no credential helper; podman may still call a
helper configured in `registries.conf` `credential-helpers`, a system setting
outside `REGISTRY_AUTH_FILE`. The per-step bounds stay as the backstop (a
screen lock that begins mid-pull under an opt-in helper): the declared-image
pull 10m (`gateUnavailable`), the passwd read 5m and the cache prepare helper
5m (each DEGRADES), the service `run -d` 5m (`gateUnavailable`); a
`FISHHAWK_GATE_IMAGE` pull inside the gate run is bounded only by the gate's
own `executor.verify.timeout`.

**Pulls OUTSIDE the runner keep the old hazard.** A hand-run pull and
`scripts/test lint|verify --in-gate-image` run under YOUR docker config and
hang on a locked screen with no bound (the docker-gated e2e fixtures no
longer do: since #4337 they pull under a minted credential-free config
through a bounded, process-group-killing exec). Their
remedy, for anonymous public pulls only: unlock the screen, or point
`DOCKER_CONFIG` at a fresh `{"auths":{"fishhawk.invalid":{}}}` config (no
`credsStore`, no `credHelpers`, no credential in `auths` — the one empty
placeholder entry is required, because an empty `{"auths":{}}` lets the CLI
auto-detect `docker-credential-osxkeychain` and call it anyway) and set
`DOCKER_HOST=unix://$HOME/.docker/run/docker.sock` with it — a fresh config
dir has no `currentContext` or `contexts/`, so the CLI would otherwise fall
back to the `default` context (`DOCKER_HOST`, else `/var/run/docker.sock`) and
the endpoint would change silently. The runner needs neither: it pins both
itself. Contract: `internal/gateiso/README.md` § "Runtime CLI credentials";
operator walkthrough: [`docs/deploy/self-hosted.md`](../docs/deploy/self-hosted.md)
§ "Docker Desktop: a locked screen and the credential helper".

**Operator walk before enabling it for this repository (approval conditions 5
and 6 of #2137).** The implement gate proves the pieces, not the full
in-container verify. First run the opt-in fixture (n) against a locally built
gate image —
`FISHHAWK_GATE_SELFHOST_IMAGE=fishhawk-gate:local scripts/test single -run TestGateContainer_SelfHostPgtestSuite ./runner/cmd/fishhawk-runner/`
(build: `docker buildx build --load --build-context frontend=./frontend -t fishhawk-gate:local deploy/gate-image`)
— which drives pgx + golang-migrate (the real `pgtest` external branch) over
the mounted socket, and record its PASS line. Then run one full
container-path verify through the runner and collect POSITIVE evidence, not
just exit 0: the `gate_service_provisioned` / `gate_service_removed` log pair,
and pgtest-backed `--- PASS` lines (or a non-zero test count) for
`backend/internal/pgtest` and at least one pgtest consumer package in the
in-container output, with no `--- SKIP` from a pgtest-backed test — a silent
skip must not pass as green. What was checked in `scripts/test verify` for
this: its docker helpers (lease, sweep, reap) all open with
`command -v docker || return`, so with no docker CLI in the gate they no-op
rather than fail or skip the loop; it never sets `FISHHAWK_SKIP_INTEGRATION`;
and the gate container's env allow-list (`TZ`/`LANG`/`TERM`, `LC_*`, `CGO_*`,
an explicit `GO*` tuning set) cannot carry a host `FISHHAWK_SKIP_INTEGRATION` in.
`directory/internal/store` honours the same `FISHHAWK_TEST_PG_URL` /
`FISHHAWK_GATE_CONTAINER` routing as `pgtest` (#4047), so it is no longer a
known in-container failure.

**End-to-end fixtures.** `cmd/fishhawk-runner/gateisolation_e2e_test.go`
drives the real wiring against a real runtime and the pinned
`docker.io/alpine/git:v2.47.2` (`.git` unreachability, no network, host fs
unreadable, no daemon socket + planted-socket refusal, env allow-list, timeout
kill, ownership, the cache-symlink invariant, the Postgres gate service
reached and contained (m), and the opt-in in-image `pgtest` suite (n); plus
clone independence with its
`git worktree add` discrimination sibling, the Linux sandbox, and hosted
refusal end to end). Docker-gated fixtures skip with the detected reason where
no runtime is safe, and the package `TestMain` sentinel — gated on an
INDEPENDENT runtime probe, not `DetectRuntime` (approval condition 3) — fails
the binary when a runtime is present but no docker-gated fixture ran. On a
docker host, run them with `scripts/test single -run 'TestGate' ./cmd/fishhawk-runner/`.

## Demand sources (ADR-161 D6 / [#5996](https://github.com/kuhlman-labs/fishhawk/issues/5996))

`run()` constructs one `demandsource.Recorder` per stage process, from the log
sink and `os.Getenv`, beside the gate-isolation setup. Each migrated field's
call site resolves through it and has a matching
`backend/internal/configsource` registry entry. Contract:
[`internal/demandsource/README.md`](internal/demandsource/README.md).

| Field | Variable | Call site | Resolved on |
|---|---|---|---|
| `stages[].executor.verify.scoped_prepass` | `FISHHAWK_GATE_SCOPED_PREPASS` | `resolveScopedPrepass` (`cmd/fishhawk-runner/verifyscope.go`, [#6000](https://github.com/kuhlman-labs/fishhawk/issues/6000)) | verify-gated implement stages, after the prompt fetch (§ "Scoped verify") |

The other D6 migrations (#5998-#6003) add their own rows.

**Log line.** A `host_fallback` resolution this runner can honour writes one
line per variable per stage, naming the variable and the spec field and never
the value:

```json
{"event":"config_deprecated_source","variable":"FISHHAWK_GATE_IMAGE","field":"stages[].gate_container","source":"host_fallback"}
```

It is a log line, never an audit category. A runner that cannot honour the
field (ADR-160 D4) does not log. A spec-declared field the runner cannot honour
is refused (`ErrDeclaredFieldUnhonoured`) unless the call site set
`AllowUnhonoredFallback`, which only a field with a decided fallback sets
(`FISHHAWK_GATE_IMAGE` under ADR-063); the opted-in fallback is marked
`declared_unhonored`.

**Evidence.** The pre-pack `composeGateEvidence` call takes the recorder's
`Resolutions()` as the runner-owned `runnerDemandSources` record and writes
`gate_evidence.demand_sources`: one `{field, source, level?, variable?,
declared_unhonored?}` entry per resolved field, capped at 32. `level` is set
only on `spec` and `variable` only on `host_fallback`; no value is carried. As
with `gate_isolation`, the member comes only from the runner's record and never
from a stream event, and an empty record leaves the payload byte-identical.

A non-empty record is evidence-bearing on its own. A gate-less stage (plan,
acceptance) that resolves a demand therefore emits `gate_evidence` carrying
only `scope_facts` and `demand_sources`, which moves that stage's review prompt
off the no-evidence path (the backend then holds non-nil gate evidence, so the
ADR-059 no-evidence correctness lens no longer renders), as an isolation-only
or counterfactual-only record already does. The `scoped_prepass` call site is
not gate-less: it resolves only on verify-gated implement stages, so a
gate-less stage records nothing for it, keeps the no-evidence lens, and the
backend records `unreported` for the field (expected there; it does not mean
an older runner). The first migration with a gate-less call site owns pinning
that render.

A verify-gated implement pass whose gate never runs (for example, the agent
fails first) resolved the field before the agent ran. Its `gate_evidence` is
`scope_facts` plus `demand_sources` only, with no `verify_runs` and no
`gate_isolation`, so the backend records the applied source, not `unreported`
(`TestRun_ScopedPrepassGateNeverRuns`).

The json tags match `backend/internal/bundle.DemandSourceEvidence`, paired
ModeExact in `backend/internal/wirecontract` (`demand_source_evidence`) and
pinned from both modules by `testdata/wire/demand_sources_evidence.json`. The
backend normalizes the reported entries fail-closed when it records them.

**Tests** (`cmd/fishhawk-runner/gateevidence_test.go`):
`TestDemandSourcesEvidence_MatchesSharedGolden` composes a real recorder's five
resolutions byte-equal to the golden, with no host value in the payload and
exactly one log line; `TestComposeGateEvidence_DemandSourcesMember`,
`TestComposeGateEvidence_DemandSourcesNotFoldedFromStream` and
`TestComposeGateEvidence_DemandSourcesCapped` pin the evidence-bearing record,
the stream exclusion and the cap. The `scoped_prepass` call site is pinned
in `cmd/fishhawk-runner/verifyscope_test.go` (`TestResolveScopedPrepass*`, one
row per source plus the refusal; `TestScopedPrepassDemand_MatchesSharedFixture`
against `testdata/wire/scoped_prepass_demand.json`) and through `run()` in
`main_test.go` (`TestRun_ScopedPrepass*`: spec over host, host `always` and
`never` when the spec is silent, the `auto` default, the refusal, a gate that
never runs, gate-less and plan stages, and the served golden through the real
upload client).

## Run-bound MCP token refresh ([E68.38 / #3255](https://github.com/kuhlman-labs/fishhawk/issues/3255))

The runner asks for a run-bound `fhm_` bearer before spawning the agent.
Plan, review and deploy keep the ordinary signed empty request before agent
selection. Acceptance receives no bearer and ships evidence by signature
alone (ADR-050 decision 2).

**Implement checkout and reporting (ADR-165 D1, #6241).** After preparing
the lineage worktree, including any standalone base advance or child branch
checkout, the runner captures HEAD once. A fix-up does this after checking
the fetched branch tip and before deterministic apply. Even the first gate
can report progress if no agent runs. Reset and agent fallback reuse the
same setup.

The runner signs the stage UUID, the prompt's exact `stage_attempt` and
that starting commit as `base_sha`. The base is runner-reported. A signature
proves possession of the run key and protects the request bytes. It cannot
attest the checkout, identify a process or establish that evidence is true.
Only fresh, eligible issuance can grant the REST-only `write:plan-defects`.
Existing tokens retain their ordinary access. The server checks the current
attempt again at submission. A new dispatch needs its own grant.

**Downgrade.** Missing or unusable binding coordinates select the ordinary
request directly. Otherwise the optional request gets half the remaining
mint budget (at most 7.5 seconds) with no redirects or automatic replay.
If it fails and the key and deadline permit, the runner logs
`mcp_token_binding_fallback` and independently signs one zero-byte request.
HTTP 400 or 409 retires the binding even if fallback fails. Other failures
allow the original tuple again only at a scheduled refresh. The runner
never fetches a successor attempt. Even a 201 from an older server can
provide only ordinary access. Progress and amendments remain available
with the corresponding ordinary grants.

Bootstrap supplies no ambient operator credential or session. Account checks
can deny both requests. A denied signing key stops prompt bootstrap. Failed
initial minting leaves the agent without a bearer or refresh source and
progress becomes local only. A backend without OIDC verification issues
signing keys to any process on its own machine and refuses other callers
(`403 signing_key_local_only`), so use its plain loopback URL. Any proxy or
port forward on that machine that adds no forwarding header is not detected,
whether it rewrites `Host` or passes the client's through: block the route there.
Another key holder could file the stage's only report.

**Refresh and re-entry.** The default bearer TTL is 60 minutes. The progress
tee (heartbeat and phase), amendment watcher, settle polls, scope folds,
undecided check, migration-renumber requests and terminal failure reporter
read the same `mcpTokenSource` at use time. The first spawn takes the initial
bearer. Each later spawn, including resume fallback, self-retry, verify fixes,
infrastructure retries and rebase recovery, refreshes an existing bearer
in a private environment copy. Changes to HEAD or the signing key leave the
dispatch binding intact. A live process keeps its environment and may see
401 after expiry.

Within five minutes of bearer expiry, the source serializes renewal under
its mutex. One detached 15-second deadline covers key renewal and both mint
requests. The source renews its own copy of a missing or near-expiry
Ed25519 key first (default TTL 30 minutes). On success it logs
`mcp_token_refreshed`. On failure it logs `mcp_token_refresh_degraded`,
keeps the previous bearer and backs off for 30 seconds.

**Separate limits.** The ADR-023 retry POST signs an empty body independently.
It requires an opted-in A or C failure and remaining retry budget. A 422
leaves the failure intact without another invocation. Reporting consumes
no retry budget. Report limits are 65,536 bytes for the complete request
body and 12,000 UTF-8 bytes per decoded string before redaction. Until D2
(#6242, #6243, #6244), one committed report occupies the run and stage's
only slot, even after a lost response, a failed child or fix-up, a retry or
a new token. On 422 `plan_defect_budget_exhausted`, ask an authorized
operator to check the audit chain. There is no closure action yet.

## Terminal-egress retry budget ([E68.7 / #2897](https://github.com/kuhlman-labs/fishhawk/issues/2897))

`runner/internal/upload` has **three** retry budgets, not one: the blip budget,
the terminal-egress budget and the
[request-local push-report budget](#the-request-local-push-report-budget-adr-141--4870).

**The blip budget** (`DefaultMaxRetries = 3`, `DefaultBackoff = 500ms`, uncapped
doubling) is ~3.5s of sleep across 4 attempts. Examples include
`FetchPrompt`, `ShipAcceptanceTranscript` and `ShipPullRequest` for outcomes
other than the three push reports. `FetchMCPToken` makes one request per
mint leg as described above. `ReportStageProgress` also makes one attempt.
A lost progress tick is cosmetic:
the next tick supersedes it. `ShipAcceptanceTranscript` stays here deliberately:
it is best-effort, and on failure the verdict ships without the transcript ref.

**The terminal-egress budget** (`DefaultTerminalMaxRetries = 8`,
`DefaultTerminalBackoff = 1s`, `DefaultTerminalBackoffCap = 15s`) is the capped
doubling series 1,2,4,8,15,15,15,15 = **75s of sleep across 9 attempts**. It is
used by exactly four methods, the ones that SETTLE a stage's outcome:

| Method | Why it is terminal |
|---|---|
| `ShipTrace` | the stage-completion POST; a lost one leaves the stage `running` forever |
| `ShipPlan` | the plan stage's settling artifact — without it the gate has nothing to read |
| `ShipAcceptance` | the acceptance stage's settling verdict ([#4077](https://github.com/kuhlman-labs/fishhawk/issues/4077)) — without it the agent's settled outcome never reaches the backend; it rode the blip budget until #4077 |
| `ReportRunnerFailure` | the reap-failure channel, the ONLY backstop when the trace POST is itself what failed |

The motivation is a `scripts/dev reload` / `post-merge`: fishhawkd is down for
tens of seconds while five binaries rebuild and the migration runs, and the blip
budget cannot ride that out. The budget is **bounded on purpose** — #2897
explicitly rejects unbounded blocking — and 75s is comfortably longer than that
restart.

### One shared phase deadline, not stacked budgets

The four methods do **not** each get their own 75s. They share ONE
terminal-egress phase deadline, `DefaultTerminalEgressBudget = 90s`, armed by
whichever terminal call OPENS the phase (`terminalEgressPhaseDeadline`) and
joined by every terminal call after it until the phase is closed. Without that,
the budgets would STACK: a
persistent outage costs 75s in `ShipTrace` and then another 75s in the
`ReportRunnerFailure` fallback that `ShipTrace`'s failure triggers — ~150s of
blocking for **one** outage. Both calls ride out the SAME outage window seconds
apart, so one deadline is also the more faithful model.

**The combined worst case when the backend is genuinely gone is therefore ~90s
of blocking, once, at egress — not 2 x 75s.**

The phase is **split**, not extended: `DefaultTerminalEgressReserve = 15s` is a
tail withheld from the settling uploads and left for the last-word report.

- `settlingEgressContext` (ShipTrace, ShipPlan, ShipAcceptance) → phase
  deadline **minus** the reserve, so ~75s.
- `lastWordEgressContext` (ReportRunnerFailure) → the **full** phase deadline,
  so it spends whatever the settling call left plus the reserve.

Why the reserve exists: a bare shared deadline has a sharp edge. A `ShipTrace`
that spends the whole phase would hand the fallback an already-expired context,
so the one channel that stops the stage sitting `running` would get **zero real
attempts** — the stranding this change is about, reintroduced by the fix for it.
The reserve is clamped to half the budget, so an absurd override can never
starve a settling upload of all its time.

### The phase is scoped to the outage, not to the Client

Joining a shared instant is only safe while the outage that instant bounds is
still running. So the phase has a LIFECYCLE: `endTerminalEgressPhase` CLOSES it
(the stored deadline back to `0`) on the first terminal call that **succeeds**,
and the next terminal call opens a fresh one.

Success is the signal because it is the one outcome that proves the backend is
reachable — an upload that landed means there is no outage left to bound. Without
that close, the phase would be armed once per `Client` and joined forever, so a
terminal call made later than the settling window (phase minus reserve, ~75s)
after a **successful** one would receive an already-expired context and lose its
upload with **zero attempts against a healthy backend**: a plan stage whose
`ShipPlan` lands instantly at T followed by a `ShipTrace` at T+80s (a large
bundle to pack, or any intervening work) would deterministically lose its trace —
the exact stranding this change exists to prevent, reintroduced on a happy path.

A **failing** terminal call deliberately leaves the phase armed. That is what
makes the `ReportRunnerFailure` fallback a `ShipTrace` failure triggers share the
bound instead of stacking a second budget on it, so the combined ~90s worst case
above still holds.

**Residual, stated rather than papered over:** a terminal call that fails and is
NOT followed by a fallback in the same phase leaves the phase armed, so a much
later terminal call on the same `Client` could still be born expired. The
runner's own sequencing makes that unreachable — a failed settling upload is
always followed by the last-word report and then process exit — and closing it
by re-arming on expiry instead would forfeit the combined bound the approval
condition on #2897 asks for.

**What did NOT change:** which statuses are retryable. `ReportRunnerFailure`
still returns a 4xx after ONE attempt (400/403/409 are terminal answers, and
retrying a 409 `stage_attempt_superseded` would retry exactly what the anchor
refuses); `ShipTrace` still stops immediately on 401/404; `ShipPlan` still maps
400 `plan_invalid` to `ErrPlanInvalid` without retrying; `ShipAcceptance` still
returns 400 (`acceptance_invalid` → `ErrAcceptanceInvalid`), 401, 404 and 413
(`*AcceptanceBodyTooLargeError`) after ONE attempt. Only the attempt cap, the
backoff schedule, and the phase deadline changed.

**Per-Client overrides** (`TerminalMaxRetries`, `TerminalBackoff`,
`TerminalBackoffCap`, `TerminalEgressBudget`, `TerminalEgressReserve`) each mean
"the default" when zero, mirroring the `MaxRetries` / `Backoff` convention, so
tests shrink the sleeps without changing the attempt caps under test. Setting
them to today's pre-#2897 values restores the old behavior with no code revert.

**Tests** (`runner/internal/upload/upload_test.go`,
`upload_plan_test.go`): a restart-sized-outage test per terminal method (six
consecutive 503s — more than the blip budget's four attempts — then success, so
each fails against the pre-#2897 policy);
`TestTerminalRetryPolicy_DefaultBudgetExceedsRestartWindow` and
`TestTerminalEgressBudget_BoundsCombinedWorstCase`, sleep-free assertions on the
shipped constants so a quiet shrink goes red;
`TestTerminalEgress_ShipTraceAndReportRunnerFailureShareOneDeadline`, in which
both uploads face a persistent outage and the combined blocking stays under the
bound while the last-word report still gets a real attempt;
`TestSettlingEgressContext_ReserveClampedToHalfBudget`;
`TestTerminalEgressPhase_ReopensAfterASuccessfulUpload`, the phase-LIFECYCLE
control — every request succeeds, so the deadline is the only thing that can
fail the DELAYED second terminal call, and both subtests (a settling call past
the settling window, a last-word call past the whole phase) go red with
`context deadline exceeded` if the close is deleted;
`TestReportRunnerFailure_409_SingleAttempt`; and
`TestNonTerminalCalls_KeepShortBudget`, the narrowness control proving
`FetchPrompt`, `ShipAcceptanceTranscript` and `ReportStageProgress` were not
swept along. `TestShipAcceptance_TerminalBudget_RidesOutRestartSizedOutage` is
the #4077 discriminator: reverting `ShipAcceptance` to the blip budget fails it,
because the outage outlasts `DefaultMaxRetries+1` attempts.

The operator-side half of #2897 — `scripts/dev reload` / `post-merge` refusing
to tear the stack down while a runner is live — is in `scripts/README.md`.

### The request-local push-report budget ([ADR-141](https://github.com/kuhlman-labs/fishhawk/issues/5053) / [#4870](https://github.com/kuhlman-labs/fishhawk/issues/4870))

`ShipPullRequest` gives exactly three outcomes a third budget:
`fixup_pushed`, `conflict_resolution_pushed` and `acceptance_scenarios_pushed`.
Each writes a qualifying push row, and the backend checks the reported head
against the forge first, answering a retryable 503 with no row when it cannot
confirm it. A forge outage therefore needs more than the blip budget's ~3.5s.

`DefaultPushReportMaxRetries = 5`, `DefaultPushReportBackoff = 1s` and
`DefaultPushReportBackoffCap = 15s` give the series 1,2,4,8,15: **30s of sleep
across 6 attempts**, inside a **45s** `DefaultPushReportBudget` context. The
overrides `PushReportMaxRetries`, `PushReportBackoff`, `PushReportBackoffCap` and
`PushReportBudget` mean "the default" when zero. Every other outcome, including
`failed`, `pushed`, `fixup_no_changes` and the retirement-drop report, keeps the
blip budget.

**It never joins the terminal-egress phase.** `pushReportEgressContext` is a
timeout over the caller's context, so the caller's earlier deadline or
cancellation wins. It never reads, arms, spends or resets
`terminalEgressDeadline`. The phase bounds one outage across the calls that settle
a stage; a push report does not settle one, and sharing the deadline would let a
report spend the budget of a later terminal call on the same `Client`, which would
then be born expired. An exhausted or rejected report leaves that call its full
budget.

**What did NOT change.** Status classes: network errors and 5xx retry; 400, 401,
404 and every other 4xx, including a 409 `reported_head_mismatch`, stop after one
attempt. Re-posting the same signed bytes after a 503 is safe because a 503 writes
nothing. Upload order is also unchanged:

| Pass | Order today | When the report fails |
|---|---|---|
| Acceptance | trace (raw, redacted), verdict, then the scenario push and its report | the verdict stands, the run exits OK, and the retirement-drop report names `push_report_failed`; no trace follows |
| Fix-up | trace (raw, redacted), then the push and its report | a `failed` category-C report follows and the run exits failed |
| Conflict resolution | the push and its report; this pass ships no trace | no failed report and no trace: the run exits failed and the stage stays `running` until the watchdog or `fishhawk_reap_stage` recovers it ([#5052](https://github.com/kuhlman-labs/fishhawk/issues/5052)) |

**The cost.** The commit is already on the branch when a report exhausts its
retries or is refused, so it has no qualifying audit row until an operator acts.
Nothing vouches for it automatically. The operator-facing recovery costs are in
`backend/internal/server/docs/merge-queue.md`.

**Tests** (`runner/internal/upload/upload_pullrequest_test.go`,
`runner/cmd/fishhawk-runner/pushreport_callpath_test.go`):
`TestShipPullRequest_ExhaustedPushReportThenShipTraceSucceeds` and
`TestShipPullRequest_PermanentFailedPushReportThenShipTraceSucceeds` are the
client-level isolation probes, and `TestPersistAndReport_PushReportFailedThenUploadTrace`
composes the real call sites the same way. They prove isolation, not `run()`'s
order. `TestRun_AcceptanceStage_PushReportFailed_ActualOrder`,
`TestRun_Fixup_PushReportExhausted_SendsFailedC` and
`TestRunConflictResolution_PushReportExhausted_NoTraceNoFailedReport` pin the table
above.

## Self-hosting bootstrap deadlock ([E64.5 / #3086](https://github.com/kuhlman-labs/fishhawk/issues/3086))

`fishhawk-runner` is a **separate binary**, built from `main`, respawned fresh from `bin/` on every host dispatch (the same design that lets the escape below work). So a run whose job is to **fix a defect in the runner itself** executes under the *unfixed* runner: the stage runs `bin/fishhawk-runner` built from `main`, hits the very defect the run is fixing, and cannot pass its own gates. This is a bootstrap deadlock.

**Failure signature an operator actually sees:** the same stage fails **category-A repeatedly** with the same `source_failure_reason`; `stage_fixup_triggered` increments while `fixup_pushed` stays `0` — fix-up budget burns with nothing landing, four identical failures in a row.

**The escape — build the runner from the run branch into a scratch worktree, then re-dispatch:**

```sh
# From the main checkout. <run-branch> is the run's feature branch; <repo> its root.
git worktree add --detach /tmp/fishhawk-runner-fix <run-branch>
( cd /tmp/fishhawk-runner-fix/runner && go build -o <repo>/bin/fishhawk-runner ./cmd/fishhawk-runner )
# Verify the new code is in the binary (e.g. grep the fix, or check a version string),
# then re-dispatch the stage. Clean up when done:
git worktree remove /tmp/fishhawk-runner-fix
```

**Use a scratch worktree, NOT a checkout of the run branch in the main checkout.** The runner **owns the run's lineage worktree**, so checking the run branch out in the main checkout would contaminate the base the run executes from (the #1866 class). A `git worktree add --detach` touches no branch, makes no commit, and leaves the tree under verification untouched.

**Advisory + its bypass residual.** `fishhawk_dispatch_stage` / `fishhawk_run_stage` detect this at dispatch time and print a one-line warning pointing here (`guardRunnerSelfHost`, see `backend/internal/mcpserver/README.md`). **That warning reaches you ONLY through those two MCP verbs** — a direct `bin/fishhawk-runner` invocation, or a stage spawned by the auto-drive loop's own path, gets **nothing**. The warning also fires on the run's *declared* plan scope, so a `runner/` path added later by an approved scope amendment will not trigger it.

**Residual, stated honestly:** the binary that verifies the change is then built from an **unmerged branch**, which is exactly why doing this automatically (option 2 in #3086) is deferred to its own discussion — see [#3086](https://github.com/kuhlman-labs/fishhawk/issues/3086).

The **bounded conflict-resolution pass** below is a sibling case: it too runs under `bin/fishhawk-runner` built from `main`, so a run fixing the pass itself hits the same bootstrap deadlock and takes the same scratch-worktree escape before `fishhawk_rebase_run_branch`.

## Bounded conflict-resolution pass ([E64.62 / #3202](https://github.com/kuhlman-labs/fishhawk/issues/3202))

When `fishhawk_rebase_run_branch` hits a base merge conflict, the backend may
authorize ONE agent-driven conflict-resolution pass and re-open the implement
stage for it. The runner recognises the pass by the four `conflict_resolution*`
prompt-response fields and routes to `runConflictResolutionStage` **before** any
implement / fix-up branch, worktree or verify wiring.
`conflictResolutionFromPrompt` refuses a HALF-populated instruction (the flag set
but a missing branch, base ref or anchor): a runner handed an empty base ref
would merge nothing and then refuse naming the wrong cause, burning the
ceiling-of-one budget on a serve bug.

**The pass ESTABLISHES its own tree — it does NOT assume the dispatch checkout
sits at the run-branch tip ([#3340](https://github.com/kuhlman-labs/fishhawk/issues/3340)).**
On the local loop the dispatch checkout is the operator's main checkout on
`main`, and the lineage worktree the implement path would provision is detached
back to its pre-agent ref by `working_tree_restored` — so NEITHER ever sits at
the run-branch tip, and a `rev-parse HEAD` of the dispatch checkout reads `main`,
not the anchor. Reading the local HEAD would have refused
`conflict_resolution_unexpected_head` on EVERY real pass while every hermetic
test stayed green. So `runConflictResolutionStage` runs **step 0** first,
described below, and only then hands a fresh throwaway tree to the pass.

**Step 0 — establishment (`establishConflictResolutionTree`):** in the dispatch
checkout, (a) require it to be a git work tree (`conflict_resolution_tree_unavailable`,
category C, else); (b) mint a fresh base-auth token (never fatal — degrades to
ambient auth); (c) fetch the run-branch tip from `origin` and (d) refuse
`conflict_resolution_unexpected_head` (category B — the remote branch moved past
the trigger's anchor) if it differs from `expected_head_sha`; (e) qualify the
base ref and derive `(remote, branch)` from the **qualified** ref
(`conflictBaseFetchTarget`), refusing `conflict_resolution_base_ref_unfetchable`
(category B) for a shape with no fetchable `<remote>/<branch>` (e.g.
`refs/tags/…`); (f) fetch the base branch from **that** remote
(`conflict_resolution_base_fetch_failed`, category C, else); then (g)
`git worktree add --detach` a throwaway tree at the anchor under `os.MkdirTemp`
(`conflict_resolution_tree_provision_failed`, category C, else). The agent AND
the pass then run in that tree, and the push is pinned to the gate-authorized
SHA exactly as before; the tree is torn down after the terminal report. Teardown
is best-effort and logs `conflict_resolution_tree_removed`, or
`conflict_resolution_teardown_failed` when the primary `git worktree remove
--force` fails and the fallback ladder runs (os.RemoveAll + targeted `git
worktree remove --force --force <path>` via deregisterWorktree — never a
repo-wide prune, which would deregister any worktree invisible to the runner,
#4281; a failed deregistration adds `deregister_error`) — so a stranded tree is
never misreported as cleanly removed. A failed `worktree add` deregisters the
tree the same way, on a detached, bounded context, before its parent is
removed; if that deregistration fails it logs
`conflict_resolution_teardown_failed` with `add_error` and `deregister_error`. The two fetch-failure
reasons (`_branch_fetch_failed` / `_base_fetch_failed`) are redacted before
shipping, because a git transport error can echo a token-in-URL remote and the
backend records the reason verbatim.

Every establishment refusal fires **before any working-tree, branch or checkout
mutation** of the dispatch checkout. The one side effect a later refusal may
follow is a **remote-tracking-ref refresh**: step (c) refreshes
`refs/remotes/origin/<branch>` and step (f) refreshes
`refs/remotes/<baseRemote>/<baseBranch>`. Those are ref-only updates — never
HEAD, index, working files or local branches — so they are benign, but they are
NOT claimed away.

**Fetch and merge name the SAME object, for every accepted base-ref shape.**
`conflictBaseFetchTarget` maps `refs/heads/<b>` → `(origin, b)`,
`refs/remotes/<r>/<b>` → `(r, b)`, and a remote-qualified `<r>/<b>` → `(r, b)`.
The pass is then handed the remote-tracking ref
`refs/remotes/<baseRemote>/<baseBranch>` as its base ref, so the object the
step-(f) fetch REFRESHED is exactly the object the merge reads — including for a
fully-qualified `refs/heads/main`, which names a stale LOCAL branch nothing
refreshes and which the earlier design would have fetched-then-merged
inconsistently. A `refs/heads/<b>` therefore merges the FRESH `origin/<b>` tip,
not the stale local branch. `upstream/main` fetches from `upstream`, never
`origin`. WHY a throwaway DETACHED tree: it never moves the operator's checkout
(the #1866 base-contamination class), claims no branch name (the #1361 collision
class), and the fix-up path's `checkout -B` can run only inside the lineage
worktree this pass bypasses.

The pass's own git sequence is ordered and every step is load-bearing:

1. Verify the tree's tip equals the trigger's `expected_head_sha` —
   `conflict_resolution_unexpected_head` refuses **before** mutating anything.
   This is a backstop to step 0(d): the tree was created at the fetched tip, so
   this fires only if that tip moved between establishment and the pass.
2. `git merge --no-commit --no-ff <ref>`, where `<ref>` is the remote-tracking
   ref step 0 handed down (already `refs/...`, so `qualifyMergeRef` passes it
   through). `qualifyMergeRef` still qualifies a raw ref: an explicit `refs/...`
   path passes through, a ref whose FIRST path segment names a **configured
   remote** passes through, and everything else is prefixed with the remote. The
   rule is deliberately not "contains a slash → already qualified" — that left
   `release/1.2` unqualified and burned the budget on a naming bug.
3. A merge that completes CLEANLY refuses `conflict_resolution_no_conflict`: the
   base advanced past the conflict, and the operator authorized a resolution,
   not an unreviewed clean merge.
4. Capture the baseline in ONE read — HEAD, `MERGE_HEAD`, `MERGE_MSG`, the raw
   `git config --list -z` stream, the raw
   `git check-attr -z --all -- <conflicted paths>` stream, every NON-conflicted
   stage-0 index entry, and each conflicted path's kind, working bytes, sides
   and **mode**. Clean base changes git auto-staged elsewhere are part of the
   baseline and are AUTHORIZED. Both the config AND the conflicted set's
   effective attributes are re-read in step 6 and ANY change refuses
   `conflict_resolution_repo_config_changed` / `conflict_resolution_attributes_changed`
   respectively; every one of these reads FAILS CLOSED rather than defaulting to
   the empty string.
5. Invoke the agent under a working-tree-edits-only contract.
6. Read the state back and hand it to `runner/internal/conflictresolve`, which
   is the SOLE owner of the accept/refuse decision, one named reason per rule.
7. Only on zero violations: `git add --` EXACTLY the conflicted paths (never
   `git add -A`), then VERIFY the staged artifact. Two parts: (i) re-read the
   config AND the conflicted set's attributes and refuse any drift from the
   baseline the gate decided on — a change between the gate and the add moves the
   transformation `git add` applies, so a post-clean comparison could otherwise
   AGREE with a maliciously-transformed blob; (ii) compare each conflicted path's
   staged stage-0 OID against the OID `git add` WOULD produce from the
   gate-observed bytes — computed with `git hash-object --path=<p> --stdin` fed
   the GATE-OBSERVED bytes (never the mutable working tree), so an HONEST
   eol/text/ident/filter transformation the repository's committed attributes
   legitimately apply is accepted while content the gate never approved is
   refused. The `conflict_resolution_staged_content_changed` refusal detail names
   the path, BOTH blob OIDs and the path's effective attribute NAMES (values
   never rendered — they are agent-writable). Then snapshot the authorized tree
   with `git write-tree`, and make ONE `git commit --no-edit --no-verify`.
8. Verify the commit that is about to be PUBLISHED against what was authorized:
   its tree equals the `write-tree` snapshot, its parents are (pre-merge tip,
   `MERGE_HEAD`), and its message is the merge message the gate compared —
   `conflict_resolution_staged_content_changed`,
   `conflict_resolution_commit_tree_changed` and
   `conflict_resolution_committed_message_changed` each refuse, and the refusal
   resets to the pre-merge tip, so an unauthorized commit is discarded rather
   than pushed.

**The agent's contract is working-tree edits; `.git` is not the working tree.**
`.git/hooks/*` and `.git/config` sit outside it and are invisible to the gate's
observation, so an agent that legitimately resolves the conflicted file can
still install a `pre-commit` hook that `git add`s content AFTER the gate said
yes, a `prepare-commit-msg` hook that rewrites the merge message after it was
compared (`--no-verify` alone does NOT stop that hook), a `pre-push` hook that
runs while the freshly minted installation token is in the process environment,
or a `core.fsmonitor` command that falsifies the very `git status` /
`git diff --name-only` reads the gate DECIDES on. Two layers answer that:

- **Neutralization.** EVERY git invocation the pass makes — capture, observe,
  add, write-tree, commit, recovery, and the `PushCommittedBranch` push — runs
  with `gitops.HardeningArgs()`: `core.hooksPath` pointed at `/dev/null` (an
  EMPTY value would resolve hooks relative to the current directory, which the
  agent CAN write), plus `core.fsmonitor=false`, `core.editor`/`sequence.editor`,
  `core.pager`, `commit.gpgsign=false` and an emptied `credential.helper`. `-c`
  beats every config file, and `gitOutRaw` and `gitOutStdin` both select
  `gitops.Strict` in the shared constructor.
- **Artifact verification**, because neutralization is a DENY-LIST and the
  residual is real: the eol/text/ident normalization and a content filter
  (`filter.<driver>.clean`) are named by the path's config/attributes and cannot
  be wildcarded away, so `git add` can still transform bytes between the working
  tree and the index. The pass therefore checks the result rather than trusting
  the inputs — steps 7 and 8 above. It does NOT refuse the transform itself: an
  HONEST eol/text/ident/filter transformation the repository's COMMITTED
  attributes legitimately apply (e.g. `text eol=crlf`, where checkout writes CRLF
  and `git add` cleans to LF) is accepted, because step 7 compares the staged
  blob against the EXPECTED POST-CLEAN form of the gate-observed bytes
  (`git hash-object --path`), not their raw bytes (#3339). What it refuses is a
  staged blob that is not that expected form, or an attribute/config binding that
  MOVED between the gate and the add.

`HardeningArgs` also pins `core.commentChar=#`. That key executes nothing, so it
sits outside the deny-list's original "keys that run a command" charter; it is
there because it changes how git PARSES the artifact the gate compares. Step 8
compares the COMMITTED message against the merge message the gate approved and
normalizes both by dropping comment lines, and without the pin that
normalization is a guess about the repository's configuration. The
normalization matches git's OWN rule — a comment is a line whose **first byte**
is the comment character (git-commit(1) `--cleanup`), so an INDENTED
comment-like line is ordinary message content and is compared, not deleted.

### The two config-rewrite residuals, and what closes them ([#3338](https://github.com/kuhlman-labs/fishhawk/issues/3338))

`url.<base>.insteadOf` and `url.<base>.pushInsteadOf` execute nothing — they
silently rewrite where `git push` LANDS. A deny-list cannot reach them: the
subsection is an arbitrary URL, so `url.<base>.*` is an unbounded namespace.
Two layers answer that, and they cover DIFFERENT halves.

- **In-pass config change.** The whole effective configuration is a gate input
  (step 4). Any change during the pass refuses
  `conflict_resolution_repo_config_changed`, whatever the key. `git config
  --list` resolves `include.path` and merges the system, global, local and
  worktree scopes, so this also covers an agent that writes `$HOME/.gitconfig`
  or an included file rather than `.git/config`. The refusal detail carries
  REDACTED key names only (`<section>.<redacted>.<final>`) and never a value —
  a key name can itself carry a credential.
- **Pre-push destination guard.** `gitops.PushCommittedBranch` runs
  `verifyPushDestination` BEFORE any remote is contacted and before a token is
  minted into an environment, because a redirect that is only REPORTED after
  the write has already exfiltrated the branch. It is NOT "the `url.` namespace
  is refused". It is two checks:
  - **(a) an identity probe.** `git ls-remote --get-url <url>` is git's own URL
    resolution applied to a command-line URL; the answer must equal the URL the
    runner supplied. This is what covers `insteadOf` — a hostile key that
    rewrote the destination changes the answer and is refused. A probe FAILURE
    is itself a refusal: an unverifiable destination is not an approved one.
  - **(b) a narrow refusal of `url.*.pushInsteadOf` ONLY.** `--get-url` applies
    FETCH rewriting, so (a) structurally cannot see a pushInsteadOf redirect
    (verified: with `url.X.pushInsteadOf=Y` set, `ls-remote --get-url Y` prints
    Y unchanged). (b) covers exactly that gap. Its probe runs `--get-regexp -z`
    and parses git's own `key\nvalue\0` framing: a config SUBSECTION may contain
    whitespace and a config VALUE may contain a newline, so a line-oriented
    parse would either truncate the key at the whitespace — emitting its
    credential-bearing tail as a two-component key the redaction leaves
    verbatim — or read a value's continuation lines as key names. The redaction
    additionally ENFORCES git's alphanumeric-and-`-` shape on the two parts it
    emits verbatim, so a future framing mistake degrades to an unhelpful refusal
    rather than to a disclosure.

  **(b) is deliberately not the whole `url.` namespace.** This repository
  carries a benign `url.https://github.com/.insteadOf = git@github.com:` in
  LOCAL scope — it rewrites in the harmless direction, so the identity probe's
  answer is unchanged and (a) passes on the merits. A whole-namespace refusal
  would make the conflict-resolution pass permanently unusable in its own
  development environment.

**Residuals of the destination guard, stated:**

- **A config or attribute driver already in place BEFORE the pass began is
  inherited baseline state, invisible to the capture-and-compare layer.** The
  push guard sees a poisoned DESTINATION, but a pre-existing `filter.<driver>.clean`
  or a committed `.gitattributes` binding is NOT refused: step 7 compares the
  staged blob against the expected POST-CLEAN form of the gate-observed bytes
  (`git hash-object --path`), so a transform BOTH `git add` and that comparison
  apply agrees and is accepted (#3339). This is deliberate — the pass gains no
  new exposure, because a prior-stage agent with that access could already mangle
  its OWN implement commit through the same driver. What steps 6/7 add is
  refusing an attribute or config binding the pass's OWN agent introduces or
  MOVES between the gate and the add.
- **Check (b) is a key-PRESENCE refusal, so a BENIGN global `pushInsteadOf`
  trips it.** The exact mode: the common fetch-over-HTTPS / push-over-SSH setup
  is `url."git@github.com:".pushInsteadOf = https://github.com/` in
  `~/.gitconfig`, and `git config --list` merges the global scope, so an
  operator with that line gets EVERY conflict-resolution push refused with
  `refusing to push — repository configuration carries a push-rewrite key`.
  There is no identity-probe equivalent that could tell it apart from a hostile
  one: `git remote get-url --push <name>` does not see a remote supplied only
  via `-c remote.<name>.url=<url>` (verified: `error: No such remote`), and
  registering a real remote would WRITE config, which the pass's own
  config-change gate would then refuse. **How to tell:** run `git config
  --show-origin --get-regexp '^url\..*\.pushinsteadof$'` — if the origin is
  your `~/.gitconfig` and the key's pattern is one YOU set, this is the benign
  mode. The workaround is to unset it for the duration of the run (or scope it
  to a different config file the runner's repository does not inherit); there is
  no override flag, because a flag that skips the check would be reachable by
  the agent the check exists to bound.
- **The comment-character pin makes the message normalization exact for git's
  own comment rule, not for every cleanup mode.** A repository configuring
  `commit.cleanup=whitespace` or `=verbatim` changes what git records; the
  comparison stays symmetric but the stripping the runner does is tolerance for
  `strip`, not a mirror of every mode.
- **Only `PushCommittedBranch` (the conflict-resolution publish path) is
  hardened in `gitops`;** the implement stage's own push and the shared
  `observeRemoteHead` keep their existing posture, which this change does not
  alter. And a pass whose repository still carries an agent-configured filter
  will see `git status --porcelain` report the worktree dirty during recovery
  and report `recovered=false` — conservative, and the fail-safe direction.

Every path enumeration uses `-z` and splits on NUL — git only refrains from
C-quoting a path under `-z`, and a newline inside a filename splits one path
into two under any line-oriented split, dropping the real path out of the gate.
The same posture covers the CONFIG reads (`--list -z`, `--get-regexp -z`), where
`-z` also fixes the key/value separator at a newline rather than at whitespace
or `=`.

**Recovery outlives cancellation.** `exec.CommandContext` kills the child the
instant the context is done, so running `git merge --abort` under the pass's own
context makes the abort, the verification, the reset and the clean ALL fail
instantly on a cancellation and leave the repository mid-merge. The recovery
context is derived with `context.WithoutCancel` plus its own bounded timeout; it
aborts, VERIFIES the postcondition (HEAD == the pre-merge tip AND `git status
--porcelain` empty), escalates to `reset --hard` + `clean -fd` on failure, and
re-verifies. The result reports whether restoration was verified rather than
assuming it.

**A successful pass publishes; a failed pass reports.** On a passing gate the
merge commit is pushed via `gitops.PushCommittedBranch`, which reuses the
process-scoped `authConfigEnv` auth, PINS the push to the gate-authorized SHA
and CONFIRMS the remote tip advanced to it, and the terminal outcome is reported as
`{outcome:"conflict_resolution_pushed"}`. A refusal reports
`{outcome:"failed", category:"B"}` carrying the NAMED refusal reason and the
recovery verdict; a push failure reports category C. An establishment refusal
(step 0) reports the same shape with the refusal's own category — C for
`conflict_resolution_tree_unavailable` / `_branch_fetch_failed` /
`_base_fetch_failed` / `_tree_provision_failed`, B for
`conflict_resolution_unexpected_head` (the remote branch moved past the anchor)
and `conflict_resolution_base_ref_unfetchable`. Neither arm may leave the stage
in `running` — that strand is the failure this whole change removes. A report that
never lands is the residual: it exits failed with the stage still `running`
([#5052](https://github.com/kuhlman-labs/fishhawk/issues/5052), see
[the push-report budget](#the-request-local-push-report-budget-adr-141--4870)).

**Push-failure residual after teardown.** The merge commit is created in the
throwaway tree, which shares the dispatch checkout's object store, and pushed
before teardown. If the push FAILS, the terminal report's reason carries the
commit SHA, but once the tree is torn down that commit is UNREACHABLE in the
shared object store — `git gc` prunes unreachable loose objects only after
`gc.pruneExpire` (2 weeks default, git-gc(1)), so the operator's
resolve-push-vouch route keys off the SHA in the reason rather than a live ref.

**The publish is PINNED, not merely confirmed.** `PushCommittedBranch` pushes
`<HeadSHA>:refs/heads/<branch>`, never `HEAD:refs/heads/<branch>`, and refuses a
`HeadSHA` that is not a full object id. The gate authorizes ONE commit and the
push happens afterwards; `.git` is outside the working tree the agent's contract
confines it to, and an agent-spawned background process outlives the agent's
turn, so a symbolic source git resolves at PUSH time could name a commit no gate
ever saw. Confirming the remote tip afterwards would report that write, not
prevent it — the refusal has to be reachable before the remote is contacted,
which is what pinning the refspec source buys. The remote-tip confirmation stays
for what pinning cannot cover: a concurrent writer or a server-side hook that
rewrites the ref after the push is accepted.

**Pinning the SOURCE is not pinning the DESTINATION.** The refspec pin fixes
WHAT is published; `verifyPushDestination` (above) fixes WHERE, and it runs in
the same pre-remote window for the same reason.

### Resolution summary on the report ([#4795](https://github.com/kuhlman-labs/fishhawk/issues/4795))

A passing pass can ship a **resolution summary** on its
`conflict_resolution_pushed` report, so the backend's full-diff re-review of the
merge head can show the reviewer how the conflicts were resolved
(`backend/internal/server/docs/review.md` § Conflict-resolution re-review).

- **Capability handshake.** The runner computes the summary ONLY when the served
  prompt carries `conflict_resolution_summary: true`
  (`FetchedPrompt.ConflictResolutionSummary` → `conflictResolutionRequest.SupportsSummary`,
  read through `shipsSummary()`). Without it neither the summary's config read
  nor the remerge-diff runs, and the report body is byte-identical to the
  pre-#4795 shape, so either skew direction is safe.
- **What ships.** Only after `verifyAuthorizedCommit` accepts the merge commit,
  `conflictResolutionSummary` ships `resolved_paths` (the sorted conflicted set,
  capped at 200 with `resolved_paths_truncated`) and `resolution_patch`. A
  conflicted path the backend's wire rule refuses (a control byte such as a
  newline, a backslash, a `..` segment, over 512 bytes: `shippableResolvedPath`)
  is omitted with `resolved_paths_truncated`, because one such path would make
  the post-push report a 400; with no shippable path left, no summary ships.
  The patch is the
  merge commit's `git -c merge.renormalize=false show --remerge-diff --format=
  --no-color --no-ext-diff --no-textconv <head>`, run through `gitOutRaw` (so
  `HardeningArgs` applies) and cut rune-safe at 24 KiB with
  `resolution_patch_truncated`. Its `-` lines are git's conflict-marker
  re-merge, its `+` lines the committed resolution.
- **Merge drivers never run (D8).** A remerge-diff re-merges EVERY path the merge
  touched, conflicted or not, and runs any custom merge driver the path's
  attributes name. git resolves a custom driver only from a
  `merge.<name>.driver` config key; an attribute naming an undefined driver
  falls back to the built-in text merge. So the summary reads the effective
  config (`readGitConfigFn`, `git config --list -z`: every scope, `include.path`
  resolved) and, when ANY `merge.<name>.driver` key exists (section and variable
  matched case-insensitively), does NOT run the remerge-diff. It ships reason
  `remerge_diff_custom_merge_driver` and the paths. An unreadable config cannot
  prove that no driver exists, so it ships `remerge_diff_failed` without running
  the remerge-diff either. The `-c merge.renormalize=false` override keeps the
  re-merge from running a `filter.<name>.clean`/`smudge` command, even when the
  repository sets `merge.renormalize=true`.
- **Never a refusal.** A remerge-diff error (for example a git older than 2.36)
  ships `resolution_patch_unavailable_reason: remerge_diff_failed` and a detail cut
  rune-safe to 256 bytes. The paths still ship and the push still happens.
- **Shrink order.** `upload.shrinkConflictResolutionSummary` budgets the
  MARSHALLED body against `MaxPullRequestReportBytes` (JSON escapes `<`, `>`, `&`
  to six bytes each). It first truncates the patch rune-safe, keeping its head.
  It then drops the patch with reason `resolution_patch_exceeds_report_cap` and no
  detail, and only then cuts the path list to its largest fitting prefix (at
  least one path) with `resolved_paths_truncated`. When not even one path fits,
  every summary field is cleared and the legacy body ships.

The runner text is UNTRUSTED input to the backend, which validates the fields,
secret-scans the raw patch, stores it redacted, and maps the reason onto a
closed slug set. Tests: `conflictresolve_test.go`
(`TestConflictResolutionStage_ReportCarriesRemergeDiff`,
`TestConflictResolutionStage_NoCapabilityShipsLegacyBody`,
`TestConflictResolutionStage_RemergeDiffFailureStillPushes`,
`TestConflictResolutionSummary_CustomMergeDriverNeverExecutes`, whose
fixture-validity step proves an UNGUARDED remerge-diff runs the driver on a
non-conflicted path) and `internal/upload/upload_pullrequest_test.go`
(`TestShipPullRequest_ConflictResolutionSummaryFitsCap`).


## Local invocation

With `--fetch-prompt`, `FISHHAWK_STAGE_EXECUTION` says which attempt of the stage the runner was started for: the
`stage_execution` of the host-dispatch answer, which the MCP server and the host dispatcher set, or `manual` when a
person starts it for whatever attempt is current. `fishhawk runner start` sets `manual`; set it yourself when you start
`fishhawk-runner` directly. The runner sends the value with its prompt request (`unknown` when it is unset), and the
number the prompt answers with goes along with its trace and plan uploads, all in `X-Fishhawk-Stage-Execution`. A 409
`stage_attempt_superseded` or `stage_attempt_required` ends the runner after one request.

The same binary the action runs can be invoked locally for development:

    # Dispatch-path probe (no agent invocation)
    go run ./cmd/fishhawk-runner \
      --run-id 11111111-2222-3333-4444-555555555555 \
      --backend-url http://localhost:8080 \
      --workflow feature_change \
      --stage plan

    # With the Claude Code harness (E5.2+) and bundled output (E5.3+)
    echo "Summarize the README" > /tmp/prompt.txt
    ANTHROPIC_API_KEY=sk-... go run ./cmd/fishhawk-runner \
      --run-id 11111111-2222-3333-4444-555555555555 \
      --backend-url http://localhost:8080 \
      --workflow feature_change \
      --stage plan \
      --prompt-file /tmp/prompt.txt \
      --max-tokens 50000 \
      --timeout 5m \
      --bundle-out /tmp/trace.jsonl.gz

    # Inspect the bundle: manifest first, trailer last (with content hash).
    gunzip -c /tmp/trace.jsonl.gz | jq -c .

When `--prompt-file` is set the runner invokes Claude Code; the structured runner log lines (`runner_started`, `runner_completed`) go to stderr. With `--bundle-out`, captured events are packed into `*.jsonl.gz` per ADR-007. Without it, events fall back to JSONL on stdout.

To pin a known-good agent CLI build on a local (or any operator) host — and the recommendation to disable the CLI's auto-update so an upgrade like the #1741 Claude CLI `2.1.205` break can't land mid-run — set `FISHHAWK_AGENT_BIN` / `FISHHAWK_CODEX_BIN`; see [Pinning the agent CLI binary](#pinning-the-agent-cli-binary-fishhawk_agent_bin--fishhawk_codex_bin-1741) above. The `runner_started` line's `agent_binary`/`agent_version` fields confirm which build actually ran.

### Progress heartbeats (#580)

While the agent runs, the runner writes a `stage_progress` liveness line to stderr every ~15 seconds:

    {"event":"stage_progress","elapsed_seconds":42,"turns":7,"tokens_so_far":13402,"last_event_kind":"assistant"}

The counters are coarse and structural — elapsed seconds, parsed-event count, cumulative tokens, and the last event kind — never agent payload text. The cadence is time-driven, so a stalled stage keeps emitting heartbeats with non-advancing `turns`/`tokens_so_far`, distinguishing "alive and progressing" from "stuck". These lines go to stderr **only**: they never enter the signed trace bundle. The `fishhawk-mcp` `fishhawk_run_stage` tool forwards them as MCP progress notifications. There is no flag to disable them in normal operation; they are suppressed only when the runner is driven without a progress sink (not reachable from the CLI).

**Backend projection — the fail-open reporter (#2541).** `progressTee` (`cmd/fishhawk-runner/progress_reporter.go`) wraps the progress sink so each heartbeat line, in addition to going to stderr byte-identically, is best-effort POSTed to `POST /v0/runs/{run_id}/stages/{stage_id}/progress`, projecting `last_event` / `turns` (as `turns_this_attempt`) / `tokens_so_far` (as `tokens_this_attempt`) onto the stage row so a mid-execution operator poll returns real activity instead of a single `running` bit. It reuses the run-bound `fhm_` bearer the agent's poll loop already holds and issues **one attempt per tick** (no retry — the next ~15s heartbeat supersedes a lost report). The reporter can NEVER fail or slow a stage — four independent degrade paths, each pinned by a test in `progress_reporter_test.go`:

- **nil client or empty bearer token** → the tee is a pure pass-through (the acceptance stage gets no MCP token by design, ADR-050 decision #2, so acceptance keeps its zero-credential posture and reports no progress);
- **a line that is not a `stage_progress` JSON object** (including a split/batched write) → forwarded, not posted;
- **a slow backend** → the POST runs asynchronously under a 5s per-call timeout (~1/3 of the heartbeat interval) with in-flight reports **capped at one** — a tick issued while a report is outstanding is skipped, not queued, so a wedged backend cannot stall the heartbeat goroutine or leak goroutines across a long stage;
- **any non-2xx or transport error** → written as a single `stage_progress_report_failed` diagnostic line and dropped, never returned.

`Write` returns the wrapped sink's `(n, err)` unchanged regardless of the reporter, so the heartbeat line on stderr can never be shortened or corrupted. The failure diagnostic is written through the SAME mutex-guarded `syncWriter` that carries the heartbeat forwarding, so an async report's error log and a later heartbeat write share one synchronization boundary.

### Out-of-tree write detection (#611)

The agent runs under `--dangerously-skip-permissions` (a `--print` non-interactive invocation has no human to answer Claude's permission prompts; the trace bundle is the authoritative after-the-fact record). Empirically, no claude-native `--permission-mode` confines filesystem writes while still allowing the arbitrary non-interactive Bash the implement stage needs (`go build/test`, `golangci-lint`, `scripts/test`): the modes that confine the Write/Edit tools also deny that Bash, and the modes that allow it leave a shell-redirect (`>`) escape hatch. True confinement therefore requires an OS-level sandbox, which is deferred to an ADR (see Notes).

As a purely additive safety net, the runner inspects each `assistant` stream-json line and emits an `out_of_tree_write` trace event for any file-writing tool call (`Write`, `Edit`, `MultiEdit`, `NotebookEdit`) whose target path falls outside the working tree plus the allowlisted extra dirs (`/tmp`, shared with `--add-dir` so the flag and the detector can't drift):

    {"kind":"out_of_tree_write","ts":"…","payload":{"path":"/Users/op/.claude/memory.md","tool":"Edit","run_id":"…","stage":"implement"}}

This makes a previously invisible boundary crossing (the #601 class) visible in the trace bundle and audit log. Important limits:

- **Surfacing only, never blocking.** The detector is additive: it appends a warning event and does **not** flip `OK` to false or fail the stage. It is also fail-open — an unparseable or unknown-shape line yields no event and never panics, so a stream-json schema drift across claude versions degrades to no-signal rather than a crash.
- **Residual gap.** It catches writes through the Write/Edit **tools** only. **Bash-mediated writes** (shell `>` redirects) are NOT visible to it. **An over-cap trace line is likewise invisible to the detector** (#3020): a single physical `assistant` line whose content exceeds the 16 MiB cap is truncated and NEVER parsed, so an out-of-tree `Write`/`Edit` tool_use carried on that one line fires no `out_of_tree_write` event (and the underlying write still executes — the detector surfaces, never blocks). This is an accepted, operator-ratified trade: interpreting a truncated prefix risks fabricated detections, which is worse, and it is a strictly smaller gap than the pre-existing Bash-mediated one above. The truncation itself stays visible in the trace as a `trace_line_truncated` event. Closing all of these, and confining writes rather than merely surfacing them, is the OS-sandbox ADR's domain.
- Containment is resolved against the target's deepest **existing** ancestor (the common case is a brand-new file that doesn't exist yet) and canonicalises symlinks first, so e.g. macOS's `/tmp` → `/private/tmp` symlink does not cause false positives.

### Over-long trace line → `trace_stream_read` err_class (#3020)

The agent adapters read the child's stream-json trace via `agent.TraceLineReader` (see `internal/agent/README.md`), which TRUNCATES a line whose content exceeds 16 MiB (`agent.MaxTraceLineBytes`, equal to the bundle readers' per-line bound, #5535) and continues, instead of the old `bufio.Scanner` behaviour where one over-long line (a large quoted diff) aborted the whole ~37-minute pass and misclassified it as an agent failure. A truncated line is surfaced as a `trace_line_truncated` event and is NEVER parsed, so it cannot fabricate a terminal result.

**Dropped-terminal-result outcome, per stage.** Because a truncated line is never parsed, if the SOLE terminal `result` line is the over-cap one it is skipped and the adapter returns a result-less state (`Result.OK` true on a clean child exit, `StructuredOutput` nil, no result event). The downstream consequence is stage-specific, and neither stage silently succeeds as though a result had arrived:

- **Plan stage** — the terminal result IS the deliverable (the `structured_output` plan). With no plan adopted, the runner's `validatePlan(cfg.planOut)` finds no valid plan at the plan-out path and DEMOTES the stage to **`res.OK=false`, `FailureCategory="B"`** (a visible, correctly-attributed missing-result failure — the run exits `exitFailure`). Pinned by `TestRun_PlanStage_DroppedTerminalResult_DemotesToCategoryB` and `TestRun_PlanFileMissing_DemotesToCategoryB` in `cmd/fishhawk-runner/main_test.go`.
- **Implement stage** (the originating incident, run c5ed506a) — the deliverable is the agent's committed working-tree DIFF, not the result event. The edits are written to disk BEFORE the terminal result line, so dropping that line neither fabricates nor loses the deliverable; `CommitAndPush` commits the real diff and the stage proceeds on its normal commit/PR/verify/scope-completeness gates. Token accounting for the dropped line is the only casualty. An agent that genuinely produced NO work is still caught — `CommitAndPush` returns `NoChanges` and the runner reports the dedicated `implement_no_changes` outcome — so there is no silent-success hole. (Implement has no plan-artifact `validatePlan` demotion by design: it legitimately produces no plan file.)

A genuine non-EOF I/O error on the stdout pipe — which truncation cannot absorb — is reclassified off the agent: the peer sentinel `agent.ErrTraceStreamRead` maps to the `err_class=trace_stream_read` label on the `runner_completed` log line (`classifyErr` in `cmd/fishhawk-runner/main.go`), so the label names the READER rather than the agent. `Result.FailureCategory` stays **`"A"`** on that path, so every downstream category-A behaviour (stage retryability, the bundle signal) is unchanged — only the label moves off `agent_failed`.

### Acceptance-stage egress containment + target credentials (E31.4 / #1532, ADR-050)

The acceptance stage is the one agent invocation that holds code execution, network access, and credentials at once, so the runner contains it (packages `internal/egressproxy` + `internal/acceptenv`; consumed by the E31.7 acceptance executor):

- **Default-deny egress proxy.** The invocation's `HTTP(S)_PROXY` points at a runner-embedded filtering proxy whose allow-list is exactly the workflow spec's `egress.target_hosts` (the only workflow-controlled entries), the runner’s model destinations, and the Fishhawk backend. Anything else is refused `403`. Hostname resolutions are DNS-pinned for the proxy's lifetime and a public hostname resolving into loopback/private space is refused (anti-rebinding). The proxy env binds cooperating HTTP clients only; the raw-socket / cleared-env bypass is CLOSED on macOS by the OS-level net sandbox below (#3393) and remains a residual on Linux.
- **`FISHHAWK_ACCEPTANCE_NET_SANDBOX=auto|require|off` (operator input, E72 / [#3393](https://github.com/kuhlman-labs/fishhawk/issues/3393)).** OS-level confinement of the acceptance agent's WHOLE process tree: on macOS the spawn is wrapped in `sandbox-exec -p <profile>` (`internal/netsandbox`), a Seatbelt profile that denies every outbound IP connection except the proxy's own loopback port and the allow-list's loopback entries (the preview target, a loopback backend). Descendants inherit it regardless of their env, so `env -i fishhawk-runner …`, `git push` (HTTPS or SSH), a Go binary dialing the forge, or a curl with no proxy vars all fail `EPERM` at `connect()` — the #3393 incident shape, where env-carried controls (`HTTP(S)_PROXY`, `FISHHAWK_FORGE_WRITES`) were shed by a nested process that then minted its own credential via `gh auth token`. Every applied profile also carries **signal confinement** (`netsandbox.WithSignalConfinement`, #4855): `(deny signal)` + `(allow signal (target same-sandbox))`, so no process in the agent's tree can signal one outside its own sandbox instance — a `kill`, `pkill` or `killall` aimed at the host `fishhawkd`, the preview, or another stage's runner or agent fails `EPERM` (the #4855 incident: a `pkill` by name stopped the host `fishhawkd` and the stage's own preview mid-stage) — while everything the agent started stays killable. `Probe` carries the same clause, so a host that rejects the grammar degrades through the `unavailable` path below rather than failing `sandbox-exec` at agent spawn; the signal section has no separate switch (`off` drops it with the rest of the profile), and on Linux there is none (stated residual). Default `auto`: apply when available, otherwise proceed env-only with the LOUD `acceptance_net_sandbox_unavailable {reason, enforcement:"env-only"}` event (never silent); `require` fails the stage category-C pre-spawn (`acceptance_net_sandbox_required`) when unavailable; `off` logs `acceptance_net_sandbox_disabled` and is the kill switch. Applied logs `acceptance_net_sandbox_applied {mechanism:"seatbelt", admitted_ports, signals_confined:true}` (the disabled and unavailable events carry `signals_confined:false`); an invalid value (`acceptance_net_sandbox_config`) or a profile render error (`acceptance_net_sandbox_profile`) is category-C pre-spawn. Linux is honestly `unavailable` (`unshare -n` cannot see the host loopback the proxy binds). Residuals — nested `sandbox_apply` refused (an operator-enabled Claude Code built-in Bash sandbox breaks every Bash call: set `off`), unix sockets outside the credential-isolation denies below open, the DNS pre-flight risk — are in `internal/netsandbox/README.md`. **Validating this live needs the #3086 self-host rebuild recipe** (below): the runner is respawned from `bin/fishhawk-runner` built from `main`, so a run whose diff adds this control executes its own acceptance under the unfixed binary.
- **`FISHHAWK_ACCEPTANCE_CODEX_CHATGPT=1`** (local operator only, [ADR-172](../docs/adr/172-codex-acceptance-login.md)). The default is off. An exact `1` permits the Codex acceptance agent to use `chatgpt.com:443` through the proxy when automatic credential isolation retains the host home and OS network confinement succeeds. The proxy controls destinations. It cannot restrict traffic to model paths. An agent could use other services on that origin, misuse a readable session or disclose readable data. Enable only after accepting that exposure, preferably under a dedicated OS account. A file-based API key can also take the fallback. See [eligibility and rollout](internal/egressproxy/README.md#codex-host-login).
- **`FISHHAWK_ACCEPTANCE_CREDENTIAL_ISOLATION=auto|require|off` (operator input, E72.40 / [#3792](https://github.com/kuhlman-labs/fishhawk/issues/3792)).** Cuts the acceptance agent off from the runner host's ambient forge credentials — the files under the real home (`~/.config/gh`, `~/.git-credentials`, `~/.ssh/*`, …), the macOS keychain (the #3393 `gh auth token` vector) and the ssh-agent. Unless `off`, every acceptance stage gets: the git pins `GIT_CONFIG_GLOBAL=/dev/null` + `GIT_CONFIG_NOSYSTEM=1` (the latter also drops Apple Command Line Tools' system `credential.helper=osxkeychain`); the credential-locator passthroughs refused (`FISHHAWK_ACCEPTANCE_ENV_` + `HOME`, `XDG_*_HOME`, `XDG_RUNTIME_DIR`, `GH_CONFIG_DIR`, `CLAUDE_CONFIG_DIR`, `CODEX_HOME`, `SSH_AUTH_SOCK`, any `GIT_CONFIG*`, any case — logged in `acceptance_env_refused`); and, when the net sandbox above applies, Seatbelt denies of unix-socket connects under the real home(s), to the runner's resolved `SSH_AUTH_SOCK` and to the launchd `Listeners` pattern, and of file reads of each real home's credential paths AND each one's symlink-resolved target. **With an env-carried model credential** (`ANTHROPIC_API_KEY` or `CLAUDE_CODE_OAUTH_TOKEN`; `OPENAI_API_KEY` for codex) the agent also gets an empty runner-created 0700 synthetic `HOME` (`$TMPDIR/fishhawk-acceptance-home-*`; `XDG_*_HOME` and `GH_CONFIG_DIR` under it) and the keychain mach service (`com.apple.SecurityServer`) is denied. **Without one**, `auto` (default) keeps the real `HOME` and keychain — a synthetic `HOME` would log the keychain subscription login out — and degrades LOUDLY (`home_isolation_skipped:"model_credential_not_env_carried"`); `require` fails category-C pre-spawn (`acceptance_credential_isolation_required`); an invalid value is `acceptance_credential_isolation_config`; a failed synthetic-`HOME` create is `acceptance_home`; a credential path that fails to resolve with anything but not-exist fails the profile (`acceptance_net_sandbox_profile`). Remediation for the degraded path: run `claude setup-token` and export the printed token as `CLAUDE_CODE_OAUTH_TOKEN` on the runner env. The single per-stage `acceptance_net_sandbox_{applied,unavailable,disabled}` event carries `credential_isolation`, `home_isolated`, `keychain_denied`, `ssh_agent_denied`, `credential_files_denied` (each true only when the profile applied with that deny) and `home_isolation_skipped`. The working dir and the synthetic `HOME` are removed on every return path, including cancel (a 0555 module cache under the synthetic `HOME` is made writable first; a removal failure logs `acceptance_{workdir,home}_cleanup_failed` and never changes the outcome). **Kill switch:** `off` restores the pre-#3792 posture exactly — real `HOME`, no git pins, no credential profile clauses (the profile is byte-identical to the signal-only render: the #4855 signal section plus the network rules), the home-family / `GIT_CONFIG*` / `SSH_AUTH_SOCK` passthroughs honoured — with ONE stated exception: `CLAUDE_CODE_OAUTH_TOKEN` stays admitted, because admission is a model-credential choice (dropping it would log out a CLI relying on it) and is inert when unset. Residuals: on Linux there is no kernel denial — an absolute-path read of the real home, OpenSSH (which reads the passwd home regardless of `$HOME`), Secret Service over the default D-Bus path, and network containment env-only until E51 #2133; a SIGKILLed runner leaks both temp dirs; the real `~/.claude.json` stays readable on the non-isolated path; a PRE-EXISTING hard link to a credential file is not covered; a symlink re-pointed after the stage-start render is not re-resolved; the unix-socket deny under the real home also blocks Docker Desktop's and gpg-agent's sockets there; and on darwin the `.gitconfig` file deny makes a descendant that scrubs the git pins but keeps `HOME` at the real home (`env -i HOME=<real> git …`) exit 128 (`fatal: unable to access '<real>/.gitconfig'`) — set `off` if an acceptance workload needs that. Details: `internal/netsandbox/README.md`, `internal/acceptenv`. Like the net sandbox, **validating this live needs the #3086 self-host rebuild recipe**.
- **`FISHHAWK_ACCEPTANCE_ENV_<NAME>` (operator input).** The explicit channel for customer-supplied target-instance test credentials: set `FISHHAWK_ACCEPTANCE_ENV_APP_PASSWORD=…` on the runner env and the acceptance invocation sees `APP_PASSWORD=…`. Everything else is default-denied; the model credentials (`ANTHROPIC_API_KEY`, `OPENAI_API_KEY`, `CLAUDE_CODE_OAUTH_TOKEN`) are the one secret class that survives. The acceptance invocation NEVER carries `FISHHAWK_API_TOKEN` (its evidence ships signature-authed, no MCP token — ADR-050) or any repo/deploy token, and a passthrough whose stripped name collides with a denied key, a proxy variable, `FISHHAWK_FORGE_WRITES` or one of the three runner-allocated `FISHHAWK_STAGE_*` names (#4019, refused on every acceptance stage, opted in or not) is refused and logged, never honored. The invocation ALWAYS carries `FISHHAWK_FORGE_WRITES=deny` (E72.13 / #3500, next section) so a runner spawned from inside the sandbox refuses before any forge write.

**Known-value redaction (E72.41 / [#3793](https://github.com/kuhlman-labs/fishhawk/issues/3793)).** A credential bound into the acceptance agent through a declared binding (ADR-086 decision 2) has no shape `redaction.DefaultPatterns` can know, so the runner also redacts it BY VALUE. The seam `acceptanceKnownValueSource` (`cmd/fishhawk-runner/acceptance.go`) supplies `{name, value}` bindings; `run()` compiles them with `redaction.NewKnownValues` pre-spawn and threads the set through four surfaces: the shipped verdict (`redactAcceptanceVerdict`), the shipped transcript (`captureAcceptanceTranscript`), and the events + manifest `agent_failure_reason` of BOTH trace-bundle variants (`scrubKnownEvents` / `scrubKnownString` in `redact.go`, applied before either `PackBytes` — the one exception to the raw variant's verbatim contract; `res.Events` itself is not mutated). Every form `redaction.KnownValues` covers (raw, JSON-escaped, URL query/path/userinfo-escaped, standalone base64, base64 cores at all three byte alignments, a whole `Basic` credential) becomes `[REDACTED:credential:<NAME>]` (`[REDACTED:credential]` for a name outside `^[A-Za-z_][A-Za-z0-9_]{0,63}$`); known values run BEFORE `DefaultPatterns`, and their hits fold into the existing `acceptance_verdict_redacted` / `acceptance_transcript_redacted` / `trace_redacted` lines. A value under `redaction.MinKnownValueBytes` (8) is NOT redacted and is logged by binding NAME, never value, as `acceptance_known_value_below_floor` {`run_id`, `stage_id`, `binding`, `floor_bytes`}; a non-empty set logs `acceptance_known_values_loaded` {`count`}; with nothing bound neither line appears. The seam returns nil until the credential-binding slice ([#3795](https://github.com/kuhlman-labs/fishhawk/issues/3795)) supplies values, so today's acceptance stage — and every other stage, whose set is always nil — redacts byte-identically. Contract tests: `cmd/fishhawk-runner/acceptanceknown_test.go`. Known limits:

- **Transcript path → dropped.** A bound value inside a transcript request `path` becomes a `[`-bearing marker the path grammar refuses, so the post-redaction re-validation DROPS the transcript (`acceptance_transcript_invalid`, `post-redaction:`) rather than shipping a body the backend refuses; the verdict still ships.
- **Grammar-validated verdict fields.** Redaction runs AFTER validation, so a bound value inside a grammar-constrained verdict string field — `target_url` userinfo, `https://user:<value>@host` — ships as `https://user:[REDACTED:credential:<NAME>]@host`. The runner's twin validator still accepts that (pinned by `TestRedactAcceptanceVerdict_KnownValueInTargetURL`), but the backend may refuse the shipped verdict. This is the exposure `DefaultPatterns` already had for a pattern-shaped secret in that field, not a regression.
- **Runner-local log.** The `runner_completed` line carries `res.FailureReason` unredacted, as it already does for pattern-shaped secrets; the acceptance stage holds no MCP token, so no runner-failure report carries it to the backend.
- **Workspace build.** Workspace builds (`scripts/test`, CI, the gate seed) use the checkout's `redaction`; `runner/go.mod` / `go.sum` pin the version a `GOWORK=off` build gets, so raise the pin after a `redaction` change that the runner calls has merged.

### Run-agent marker — `FISHHAWK_RUN_AGENT` ([#3945](https://github.com/kuhlman-labs/fishhawk/issues/3945))

**Runner-stamped, never operator input.** Every agent the runner spawns carries `FISHHAWK_RUN_AGENT=<run id>` (`1` when the invocation carries none), applied LAST by both adapters (`internal/agent` § "Run-agent marker"), so no ambient, `BaseEnv` or `Invocation.Env` value can shadow it. It is the primary run-agent signal `scripts/is-run-agent` is to read once the operator-authored script half lands (#3947); until then nothing reads it. **Consumers MUST treat ANY non-empty value as the signal** — only the conflict-resolution and verify-fix call sites are pinned to carry the run id; elsewhere the value may degrade to `1`.

**Where it is kept out.** The gate env strips it (`gateEnvDeny` + the CLI's `verifyEnvDeny`, redundant with default-deny) so an operator's ambient marker never reaches the verify gate, where `scripts/test-is-run-agent` runs; `agentenv` drops an ambient value (the `FISHHAWK_` deny prefix) and refuses a `FISHHAWK_AGENT_ENV_FISHHAWK_RUN_AGENT` passthrough; `acceptenv` drops an ambient value and refuses a `FISHHAWK_ACCEPTANCE_ENV_FISHHAWK_RUN_AGENT` passthrough in any letter case, like `FISHHAWK_FORGE_WRITES`.

**Reaching the agent's shell tool — per adapter, verified by hand (#3947).** The tests prove the marker is in the env of the process the runner execs (and through an `ExecWrapper` that execs the agent); the consumer, `scripts/is-run-agent`, runs in the agent's shell tool, a grandchild. On 2026-10-04 an operator session started each CLI with `FISHHAWK_RUN_AGENT=probe-3947` and had its shell tool `printenv` it: **claude-code** (`claude -p … --allowedTools Bash`; the runner passes no flag or config that changes env inheritance) printed it, and **codex** (`codex exec --dangerously-bypass-approvals-and-sandbox --skip-git-repo-check`, the runner's own flags, no `shell_environment_policy` in `~/.codex/config.toml`) printed it. So the script reads the marker as its PRIMARY signal. **Residual:** codex shell-tool inheritance is governed by the host `~/.codex` config, so an operator `shell_environment_policy` such as `inherit = "core"` or an `exclude` matching the name would drop it; the script keeps its path-pattern fallback for that case and for a runner older than the marker.

### Forge-writes gate — `FISHHAWK_FORGE_WRITES` (E72.13 / [#3500](https://github.com/kuhlman-labs/fishhawk/issues/3500))

**Operator-facing env var.** `FISHHAWK_FORGE_WRITES=deny` is the only recognized value; an absent variable, an empty value, `allow`, or any other spelling (mixed case included) is "proceed". Read by `forgeWritesDenied` (`forgewrites.go`) from the runner's own `os.Environ()`.

**Where it is set.** Two places set it, neither by hand: `acceptenv.Env` injects it as a FIXED entry into the acceptance agent's env (so a descendant `fishhawk-runner` that inherits the agent env refuses; a descendant spawned with a CLEARED env does not — #3393 — which is why the OS-level net sandbox above, not this inheritance, is the confinement; a `FISHHAWK_ACCEPTANCE_ENV_FISHHAWK_FORGE_WRITES` passthrough is refused, never honoured), and `scripts/dev preview` puts it on the preview daemon's `serve` exec line (never on `migrate up`), so a runner the preview's embedded `/mcp` spawn verbs launch inherits it through `os.Environ()`.

**Three deny sources, any sufficient.** The gate is `denied = env == "deny" || prompt.forge_writes == "deny" || healthz.dev_mode == true` and reports `source` as the fired sources joined with `+` in the FIXED order env, backend, healthz — `env`, `backend`, `healthz`, `env+backend`, `env+healthz`, `backend+healthz`, `env+backend+healthz` (the three pre-#3510 strings are byte-identical). The backend signal is the prompt response's `forge_writes` field (`upload.FetchedPrompt.ForgeWrites`, a CROSS-MODULE WIRE field mirrored from `promptResponse`), which a dev-mode `fishhawkd` (`FISHHAWKD_DEV_FIXTURES` / `FISHHAWKD_DEV_STUB_FORGE`) stamps `"deny"` and a production daemon omits. The healthz signal is the `/healthz` `dev_mode: true` field the same dev-mode daemon advertises (E72.16 / [#3510](https://github.com/kuhlman-labs/fishhawk/issues/3510)), probed by the runner itself — see the next paragraph.

**`/healthz` probe (E72.16 / #3510).** `run()` GETs `<backend-url>/healthz` exactly ONCE, at the top — before the `--fetch-prompt` block, the first backend contact of the process — DIRECT (`forgeWritesProbeClient`: `Proxy` nil, 5s timeout, never through an agent egress proxy; a dedicated client, not `previewprobe.go`'s `probeHTTPClient`) and classifies the answer into one of four outcomes, always logged as `{"event":"forge_writes_healthz_probe","backend_url":…,"outcome":…,"detail":…}`: `dev_mode` (200 whose COMPLETE body is a single JSON object with a boolean-true `dev_mode` member — the ONLY outcome that denies), `production` (200 + JSON object with `dev_mode` absent, `false`, or not a boolean — a string `"true"` is production), `unverifiable` (non-200; or a body that is not a single JSON object: `null`, an array, a scalar, non-JSON, trailing garbage, or over the 64 KiB read cap) and `unreachable` (request build or transport error). Both `refuseIfForgeWritesDenied` sites consume the one result, so the fetch path pays no second probe and the `--prompt-file` path — which fetches nothing — is covered too. **`unreachable` and `unverifiable` are FAIL-OPEN BY DESIGN**: a production daemon omits the key (`omitempty`), so absence must mean proceed, and a hosted deployment's `/healthz` may be firewalled from a runner. Stated residual: a dev-mode backend whose `/healthz` the runner cannot reach is NOT detected by this probe — the event line names the outcome so the fail-open is visible, never silent. The probe classifies the BACKEND, not the credential: a runner pointed at a non-dev-mode daemon but holding the operator's forge credentials is unchanged by it.

**Pre-spawn, category C.** On denial the runner logs `{"event":"runner_failed","reason":"forge_writes_denied","category":"C","source":"…"}` and exits `exitFailure` BEFORE any agent is invoked and before any forge write is reachable — no branch push, no PR open, no scenario-corpus push, no status comment. Two call sites of `refuseIfForgeWritesDenied` in `run()`: the first directly after the version-skew / agent-version checks inside the `--fetch-prompt` block (ahead of the conflict-resolution pass, which pushes its own merge commit, the lineage-worktree provisioning and the held-commit PR-open), the second at the convergence point the `--prompt-file` path reaches (env and the `/healthz` probe are the signals there — nothing was fetched). Category C because re-dispatching under the same posture refuses identically. Pinned by `TestForgeWritesDenied_Table` (all seven source strings), `TestProbeBackendDevModeHTTP_Table` (every classifier outcome against real httptest servers, including `null` / `[]` / `"ok"` / trailing-garbage / string-`"true"` / over-cap bodies and a closed loopback port), `TestRun_ForgeWritesDenied_{EnvSource,BackendSource,PromptFilePath_EnvSource}_FailsPreSpawn`, `TestRun_ForgeWritesDenied_RealFetchPath_BackendDeny` (production `upload.Client` against an httptest backend serving `forge_writes:"deny"`), `TestRun_ForgeWritesDenied_PromptFilePath_HealthzDevMode_FailsPreSpawn` (#3510 done-means 3: scrubbed env + `--prompt-file` + real HTTP probe against a `dev_mode:true` backend → refused, source `healthz`, `/healthz` hit once), `TestRun_ForgeWritesDenied_RealFetchPath_HealthzDevMode` (the fetch path honours the probe), `TestRun_ForgeWritesDenied_PromptFilePath_EnvAndHealthz` (source `env+healthz`), the positive controls `TestRun_ForgeWritesAbsent_Proceeds` and `TestRun_ForgeWritesAbsent_PromptFilePath_HealthzProduction_Proceeds`, and the fail-open pin `TestRun_ForgeWritesAbsent_PromptFilePath_HealthzUnreachable_Proceeds`. Every other `run()`-driving test in the package sees a no-dial stub installed by `runTestMain` (`probeBackendDevMode` seam); `withRealDevModeProbe` is the only way a test reaches the real probe.

**Launch paths.** A MARKER-MEDIATED launch (`fishhawk_run_stage` / `fishhawk_dispatch_stage` / `fishhawk_run_children` / `fishhawk_drive_run` → the host-dispatch marker) never reaches this gate on a dev-mode daemon: layer 1 refuses the marker for every caller (`403 host_dispatch_refused_dev_mode`), so no runner is spawned. A DIRECT launch — `bin/fishhawk-runner --prompt-file …` from a shell, or a descendant spawned with a cleared env (#3393) — is one layer 1 never sees; it fetches no prompt (no `forge_writes` signal) and may carry no env deny, so before #3510 it passed all three #3500 layers and could push a branch or open a PR on the real forge. The `/healthz` probe above is what covers the direct launch.

### Implement-stage signal confinement (#4858)

On macOS every implement-stage agent spawn runs under `runner/internal/netsandbox`'s signal-only Seatbelt profile, `SignalProfile()`: `(version 1)(allow default)(deny signal)(allow signal (target same-sandbox))`, no network or credential rules. The agent can signal everything it started and nothing else — not the host `fishhawkd`, a preview, another stage's runner or agent, or the runner itself. This extends the ADR-050 / #4855 acceptance containment (decision record: `runner/internal/netsandbox/README.md` § "Signal-only profile"); it is not a separate ADR. Policy, wiring and tests live in `runner/cmd/fishhawk-runner/implementsandbox.go`.

- **Variable.** `FISHHAWK_IMPLEMENT_SIGNAL_SANDBOX=auto|require|off` on the runner env (default `auto`; no rebuild to change). Runner-process config: `agentenv`'s `FISHHAWK_` deny prefix drops it from the agent env.
- **Spawns wrapped.** The wrapper rides `agent.Invocation.ExecWrapper` on the shared implement `Invocation`, so every spawn derived from it by value inherits it: the primary implement agent, a fix-up pass (an implement stage with `cfg.fixup`), the fix-up session resume and its resume-failed fresh fallback, and the verify-fix and base-rebase re-invokes. The conflict-resolution agent is configured separately, inside its production invoker, because that stage returns before the shared `Invocation` is built. Plan and review stages are not wrapped. A local replay without `--fetch-prompt` has no stage type and stays unconfined. When the deterministic fix-up applies and no agent spawns, nothing is probed.
- **Events.** EXACTLY ONE stderr event per stage configuration: `implement_signal_sandbox_applied {mode, mechanism:"seatbelt", signals_confined:true}`, `implement_signal_sandbox_unavailable {mode, reason, signals_confined:false}` (loud; the agent then spawns unconfined), or `implement_signal_sandbox_disabled {mode, signals_confined:false}`.
- **Category-C failures, pre-spawn.** An invalid value logs `implement_signal_sandbox_config` and `runner_failed {reason:"implement_signal_sandbox_config", category:"C"}`; `require` on a host that cannot confine logs `implement_signal_sandbox_required` and `runner_failed {reason:"implement_signal_sandbox_required", category:"C"}`, with zero agent spawns. On the conflict-resolution stage the same refusal fails the pass category C (environment, not judgement): the merge in the throwaway tree is aborted, the stage report carries `category: "C"`, and both of that stage's `runner_failed` events (the refused-pass one and the tree-refusal one) carry a `category` field. Existing refused-pass `runner_failed` lines therefore now also carry `"category":"B"`, the historical category made explicit.
- **Where an operator sees an unconfined stage.** The implement stage's uploaded raw trace bundle carries ONE `implement_signal_sandbox` event (`outcome: applied|unavailable|disabled`, `mode`, `reason`, `signals_confined`) — the same channel `fixup_session_resume` and `base_rebase_conflict_reinvoke` ride. The stderr events above go only to the local detached runner log (`$TMPDIR/fishhawk-runner-<run>-<stage>-<ns>.log`) and are not uploaded. A conflict-resolution stage ships no trace bundle, so its outcome is visible only in that local log, or, under `require`, in its category-C report reason.
- **Linux gap.** No Seatbelt: every Linux implement spawn logs `implement_signal_sandbox_unavailable` with `netsandbox.UnavailableSignalNonDarwin`, and agent shells there can signal any same-user process. A PID namespace is the candidate follow-up.
- **Going live.** The runner that executes a stage is the one built before it, so a merged change confines nothing until the self-host runner is rebuilt (#3086).

**Expected confined-shell failures.** Inside a confined agent shell (including an operator shell run under `sandbox-exec -p "$(SignalProfile)"`), these fail or skip by design:

- The setuid `/bin/ps` cannot exec (exit 71) while `pgrep` works. `scripts/dev`'s live-run scan `_scan_live_runs` fails closed (return 2), and its port-owner diagnostics print `?`.
- Go tests that exec `ps` skip loudly on a REAL exec probe, not `exec.LookPath`: `TestSweep_ReapsOrphanedSetsidDescendant` (procsweep), `TestProcessArgv_ReadsOwnArgv` / `TestProcessArgv_NonexistentPid` (`requirePsExec`, `lockholder_test.go`) and `TestLineageLock_CancelledRunHolder_NextDispatchAdmitted` (`worktree_integration_test.go`). A re-grep of `runner/`, `backend/` and `scripts/` found no other Go test that execs the host `ps` (`specialistjob_host_test.go` stubs its command runner; the gate tests run `docker ps`).
- Not converted in this slice: `scripts/test-dev`'s `GC-l` arm (the real `_scan_live_runs` refusal for `gocache --trim`) guards on `command -v ps`, which still finds `ps`, so it misjudges inside a confined shell. The SRP section and the `:3522` reclaim arm get a real ps exec probe in the scripts slice of #4858.
- The netsandbox acceptance-profile e2es and the darwin implement-spawn e2e Probe-skip with their reason (a nested DIFFERENT profile cannot be applied; a nested identical one is a no-op).
- The Claude Code built-in Bash sandbox breaks (a nested `sandbox_apply` is refused). Kill switch: `FISHHAWK_IMPLEMENT_SIGNAL_SANDBOX=off`.

### Acceptance target-identity gate + preview provisioning (E31.18 / #1569)

`docs/acceptance-preview.md` (E36.2 / #1640) is the full, build-system-agnostic hook-contract reference (spec-declared and named provisioners, the trust model, injected env vars, exit-code semantics, timeouts, the teardown-on-every-return guarantee, the runner's event vocabulary, and a self-contained docker-compose worked example). The summary below covers the runner's side and this repository's own registered hooks.

Before the acceptance agent spawns, the runner verifies that the first spec-declared `egress.target_hosts` entry actually serves the run's merge candidate — or, for a **post-deploy** acceptance stage (one consuming a deploy stage's `deployment` artifact, E35.2 / #1599), the deployed build — otherwise acceptance validates whatever build happens to answer there (typically current `main`). The backend sends the expected head SHA on the acceptance prompt response (`acceptance_expected_head_sha`); the runner probes `<host>/healthz` (http first for loopback/IP-literal hosts, https first otherwise, always falling back to the other scheme) and compares the body's `git_sha` build identifier:

- **verified** — `git_sha` is a ≥7-char prefix of the expected head. Logged `acceptance_target_verified`; the agent spawns.
- **stale** — a `git_sha` is exposed but mismatched, **including any `-dirty`-suffixed value** (a dirty build is not the committed merge candidate — fail closed). Stage fails pre-spawn, category C, reason `acceptance_target_stale`, expected-vs-got in the detail.
- **unreachable** — no scheme produced an HTTP response. Stage fails pre-spawn, category C, reason `acceptance_target_unreachable`.
- **unverifiable** — reachable but no comparable identity (non-200, non-JSON, missing/`unknown` `git_sha`). On a named, `none`, legacy or unconfigured stage it is logged `acceptance_target_unverified` and the agent **proceeds**. If the target later verifies, losing that identity can trigger demotion. A `target.provision` stage is the exception: it fails pre-spawn, category C, reason `acceptance_target_unverifiable` (ADR-160 D2 item 5; "Spec-declared provisioner" below).
- **no expectation** — the backend sent no `acceptance_expected_head_sha` at all (an older backend, a backend-side ledger resolution failure, or — for a post-deploy stage — an unresolvable deployed SHA). Stage fails pre-spawn, category C, reason `acceptance_expected_head_unresolved`, BEFORE any provision command runs (#3091). This is deliberately NOT the unverifiable warn-and-proceed case: with no expectation there is nothing to compare against, so the gate could report success while unable to fail for the reason it named, and the stage would validate whatever build answered at the shared slot and record a verdict bound to no tree. The verb-side gate (`backend/internal/mcpserver/acceptance_target.go`) refuses with the same named reason before spawning.

No declared target hosts skips the gate entirely — including on the missing-expectation path, which is checked after the no-hosts early return. A `target.provision` stage never skips: its supply refusal runs before the no-hosts return, and a served block with no target host fails `acceptance_target_unverifiable` (the validators already require exactly one host, so this is fail-closed defence in depth). The probe dials direct from the runner process — the egress proxy contains the agent, not the runner.

#### Watching an admitted target (#4857)

`acceptancetargetwatch.go` starts one serial watch after admission. It reuses the gate's effective first host and port, expected candidate or release SHA, and verification result across self-retries. No extra baseline probe runs. A skipped or refused gate starts no watch.

- Sample with `probeTargetIdentity` after 5 seconds and again 5 seconds after each completed cycle. Unreachable and stale (including dirty) are suspect. Unverifiable (including 502/503) becomes suspect once any gate, periodic or confirmation sample has verified the build.
- Confirm once after 500 ms. A second suspect sample suffices even if the cause changes. A good confirmation clears the miss. Keep the first confirmed loss through recovery.
- Cancel and join the worker after the last attempt, before preview teardown and lease release. With a successful invocation, a live stage and no confirmed loss, finish any pending confirmation at its original deadline or run one final cycle, even without a hook. Cancellation, cleanup and failed invocations skip final work.
- Budget up to **20.5 seconds** for a fresh final cycle (two samples × two schemes × 5 seconds plus 500 ms), separate from cancellation, scheduling and teardown. A pending confirmation costs only the remaining delay and one sample.

Sampling can miss short outages, recovery before confirmation and failures visible only to the agent. A reachable target admitted without identification may never verify. On confirmed loss the runner withdraws all criterion and replay passes, including earlier ones. It logs `acceptance_target_lost` once and adds a separate non-violation policy event to both trace variants. `demoted_count` counts successfully rewritten passes. A rewrite failure leaves it zero and ends the run with category B, `acceptance_verdict_demotion_failed`, without verdict or transcript delivery.

When a verdict ships, read the backend's `acceptance_outcome_recorded` for the effective verdict. The reported envelope may still say `passed` even when the outcome is `undecidable` or `not_validated`. Restore the expected clean build, confirm its `git_sha` on `/healthz` and rerun acceptance. See [target loss and recovery](../docs/acceptance-preview.md#if-the-target-changes-during-acceptance) for the evidence and sampling limits.

#### Backend wire and gate internals

`backend/internal/server/prompt.go::resolveAcceptanceExpectedHeadSHA` first runs the **release arm**, `backend/internal/server/acceptance_deployed_identity.go::resolvePostDeployExpectedSHA` (E35.2 / #1599). When the stage's spec stage declares a `deployment` input — or when it cannot be determined whether it does (a run/stage read error, an unparseable spec, a stage with no spec counterpart) — the arm's answer is FINAL and the reported-head ledger below is never consulted: the consumed deploy stage's newest deployment record must be `succeeded`, and every succeeded record's deployed SHA (`sha`, else a full-hex `ref`) must agree on exactly one full 40- or 64-hex commit SHA; anything else (symbolic ref only, rolled back, disagreement, read error) resolves `""`. The arm also feeds the verdict binding (`acceptanceValidatedHeadSHA`) and short-circuits the `ParentRunID` walk. Contract: `backend/internal/server/README.md` § "Deployed-target identity". For every other acceptance stage the resolution is unchanged, in two ordered steps. First the newest reported PR-head SHA from the reported-head audit ledger (the `resolveFixupExpectedHeadSHA` pattern). When that resolves nothing it falls back to the run's OWN `integration_commit_recorded` entries and takes the highest-**sequence** `merge_sha` (#3091): a DECOMPOSED PARENT never writes a reported-head entry on its own chain — each child's push lands on the CHILD's chain and the consolidated PR is opened with a `pull_request_url`-only payload — so without the fallback such a run resolves `""`. The fallback is strictly SUBORDINATE (a reported head always wins, so a non-decomposed run's value is byte-identical to before) and does NOT widen `lineageLedgerCategories` / `auditcomplete.HeadReportCategoriesByPrecedence`, which are shared with the branch-lineage guard and the audit-check publisher. Both prompt handlers set the result as `acceptance_expected_head_sha` on their acceptance branches, next to `egress_target_hosts`.

Resolution still degrades WARN-and-omit on an unconfigured audit repo, a read error, or an empty ledger — but an omitted expectation is no longer warn-and-proceed at the gates: both the runner gate and the verb gate fail closed with `acceptance_expected_head_unresolved`, and the ship handler clamps a `passed` verdict whose validated head is unresolvable to `undecidable` (`backend/internal/server/README.md`).

The runner decodes it on `runner/internal/upload/upload.go::FetchedPrompt.AcceptanceExpectedHeadSHA` (byte-identical json tag, lockstep-asserted). The "merge candidate" is the PR head SHA, not a synthesized merge commit — a base that moved after branch-off is exercised by the PR's required CI at merge time. **The runner is unchanged by the release arm**: a deployed SHA arrives on the same field and goes through the same four-outcome gate; `previewprobe_test.go`'s `TestAcceptanceTargetGate_Release_*` cases pin stale / verified / unverifiable / `-dirty` stale against a full deployed-SHA expectation and a fixed (non-provisioned) deployed host.

Runner side, `runner/cmd/fishhawk-runner/previewprobe.go::acceptanceTargetGate` implements the resolve → provision → readiness → gate sequence, wired into `main.go`'s acceptance pre-spawn block; `probeTargetIdentity` performs the `/healthz` GET and the four-outcome classification above.

#### Named provisioners (ADR-086 decision 4 / #3796)

The acceptance stage may declare `target: {provisioner: <name>|none}` in the workflow spec (`docs/spec/workflow-v2.md` § "Acceptance target (target)"). Under a name the spec carries only the NAME and the command text is runner-host config. **Both host families are deprecated** (ADR-160 D4): the named registry below and the legacy pair after it keep working, but a repository should move to `target.provision` ("Spec-declared provisioner" below), which declares the argv in the spec and reverses #1953's command-source restriction for that stage. The backend serves the name as `acceptance_provisioner` on the acceptance prompt response (`FetchedPrompt.AcceptanceProvisioner`, byte-identical json tag); `main.go` threads it out of `fetchPromptToFile` and builds the gate config with `previewGateConfigFor(os.Getenv, acceptanceProvisioner)`:

- **A name** (`^[a-z][a-z0-9_]{0,31}$`, not ending in `_teardown` or `_ready`) reads ONLY its registry: `FISHHAWK_ACCEPTANCE_PROVISIONER_<NAME>_CMD` / `_TEARDOWN_CMD` / `_TIMEOUT_SECS` / `_READY_TIMEOUT_SECS`, `NAME` uppercased (`dev_preview` → `DEV_PREVIEW`), with the hook contract and defaults below. The runner re-checks the name shape (defence in depth) because a reserved suffix aliases another name's variables (`x_teardown`'s `_CMD` is `x`'s `_TEARDOWN_CMD`; `x_ready`'s `_TIMEOUT_SECS` is `x`'s `_READY_TIMEOUT_SECS`). An unset `_CMD`, or a malformed name, fails the stage pre-spawn, category C, reason `acceptance_provisioner_unregistered`, the detail naming the exact missing variable. No hook runs and the legacy pair is never a fallback.
- **`none`** declares an externally managed target. Nothing is provisioned, and no registry or legacy command is consulted; the identity gate still probes the target. The verdict is bound to the head only when the target exposes `git_sha`: an unverifiable probe warns and proceeds, as before.
- **Absent** keeps the legacy `FISHHAWK_ACCEPTANCE_PREVIEW_*` variables below exactly as before (`previewGateConfigFromEnv`, pinned by `previewprobe_test.go`). Runs admitted before their workflow declared `target` resolve this way for their whole life, so keep the legacy pair set on the host while such runs are in flight. A declaration takes precedence over the pair, so keeping it is safe.

After the no-hosts and no-expectation returns and before any hook, the gate logs `acceptance_provisioner_resolved {run_id, host, provisioner, source}` with `source` one of `spec_argv`, `spec`, `legacy_env`, `none`, `unconfigured`. It carries a name and a source and **never a command or argv**, including when the hook it resolved later fails. A declaration that shadows a set legacy command also logs `acceptance_provisioner_legacy_ignored`, naming the variables and never their values. A resolution through a deprecated source (`spec` or `legacy_env`) on a runner dispatched with a `working_dir` also logs `acceptance_provisioner_deprecated_source` ("Spec-declared provisioner" below); `none` and `unconfigured` never do. **Residual:** when a registered hook fails, the `runner_failed` detail (`acceptance_preview_provision_failed`) or the `acceptance_preview_teardown_failed` record carries a bounded tail of that hook's own stdout/stderr, which may echo its command. Never put a secret inline in a registered command; reach it through env indirection. The registry variables never reach the acceptance agent: acceptenv's default-deny allow-list drops them by omission (`TestRun_AcceptanceStage_ProvisionerEnvExcludedFromAgent`, `TestAcceptenv_ExcludesPreviewVars`).

Legacy operator env vars (**deprecated**, ADR-160 D4; runner-process config for an undeclared stage; acceptenv excludes all of them from the agent env). A declared provisioner's registry variables carry the same contract, and a `target.provision` argv runs under the same hook contract without the shell:

- **`FISHHAWK_ACCEPTANCE_PREVIEW_CMD`** — optional provisioning hook, run via `sh -c` in the operator's dispatch `working_dir` (falling back to the runner's cwd when none was dispatched) **before** the identity gate, with `FISHHAWK_PREVIEW_SHA` (the expected head) and `FISHHAWK_PREVIEW_TARGET_HOST` (the first declared target host) added to its env, plus the three `FISHHAWK_STAGE_*` variables for an opted-in stage (see "Per-stage environment" below). Anchoring to the dispatch checkout means a relative provision command like `scripts/dev preview` now resolves correctly from a worktree-launched MCP session — the operator's checkout carries the untracked `.env`, the runner-inherited fishhawk-mcp cwd does not (#1746). This repository's registered value is `scripts/dev preview`. A non-zero exit or timeout fails the stage pre-spawn, category C, reason `acceptance_preview_provision_failed` (exit state + output tail in the detail). After a successful provision the runner readiness-polls the probe every 2s until verified or the ready budget expires; without a provision command the gate is single-shot (3 quick attempts absorb connection blips, definitive answers gate immediately). The provisioned preview instance runs UNTRUSTED merge-candidate code, so this repository's `scripts/dev preview` hands that binary a **least-privilege** database credential — a dedicated non-superuser role that owns only the throwaway `<db>_preview` database and is denied `CONNECT` to the dev database — never the operator's superuser URL (E31.19 / #1577). An external operator wiring a custom provision command against a shared Postgres should mirror this: give the preview binary a role scoped to a throwaway database, not the admin credential.
- **`FISHHAWK_ACCEPTANCE_PREVIEW_TEARDOWN_CMD`** — optional teardown hook (same `sh -c` + env contract), run on **every** post-provision exit: on the spawn path synchronously after the last attempt and target check, **before the first terminal egress** (trace, transcript, verdict), logging `acceptance_preview_released{outcome: ok|failed|timed_out}` — any terminal egress can settle the stage and free the shared local-acceptance slot, so the next acceptance's provision must not race this one's removal of the shared preview worktree (#4308); and via the retained defer before the stage failure returns on readiness-timeout/stale/any pre-spawn gate failure. The closure is idempotent (`sync.Once`), and because it now gates the verdict it is hard-bounded: own process group, group SIGKILL at the timeout, and a 5s `WaitDelay` so a pipe-holding grandchild cannot hold the release open. Best-effort — a teardown failure logs `acceptance_preview_teardown_failed` and never changes the stage outcome. It runs **detached from the runner's cancellation** (`context.WithoutCancel`) but still **bounded by `FISHHAWK_ACCEPTANCE_PREVIEW_TIMEOUT_SECS`** (#3394): `exec.CommandContext` refuses to start on an already-done context, so a teardown bound to the runner context was refused before it forked on a cancelled stage (the SIGTERM chain from the MCP verb) and the preview leaked on exactly that path; the residual is a `SIGKILL` of the runner itself, which no defer survives — covered only when the provision hook reclaims its slot on the next provision (this repository's `scripts/dev preview` does, #1675). Nothing injects a teardown: `fishhawk_dispatch_stage(auto_preview:true)` and the host dispatcher append nothing to the runner env (#4659). The spawned runner resolves the declared registry, or this legacy pair, from the environment it inherits, so a provision command never receives a default teardown. Configuring a provision command with **no** teardown command leaks the provisioned instance; the runner emits an advisory `acceptance_preview_teardown_missing` warning on that path, naming the source's own teardown variable (`FISHHAWK_ACCEPTANCE_PROVISIONER_<NAME>_TEARDOWN_CMD` for a declared provisioner, this variable otherwise). It does not block provisioning — a self-tearing-down provision command is legitimate.
- **`FISHHAWK_ACCEPTANCE_PREVIEW_TIMEOUT_SECS`** — provision/teardown command budget (default 300; the command typically includes a Go build).
- **`FISHHAWK_ACCEPTANCE_PREVIEW_READY_TIMEOUT_SECS`** — post-provision readiness budget (default 60).

#### Spec-declared provisioner (`target.provision`, ADR-160 / [#5990](https://github.com/kuhlman-labs/fishhawk/issues/5990))

An acceptance stage may instead declare `target.provision: {argv, teardown_argv?, timeout_secs?, ready_timeout_secs?}` (`docs/spec/workflow-v2.md` § "Acceptance target (target)"). fishhawkd serves the block, with the run's recorded repository as `repo`, as `acceptance_provision` (`FetchedPrompt.AcceptanceProvision`) only for an entitled repository and only to a runner advertising `spec-provisioner` (`backend/internal/server/docs/acceptance.md` § "Spec-declared acceptance provisioner serving"). When the block is served, `main.go` builds the gate config with `specprovision.go::specProvisionGateConfig` instead of `previewGateConfigFor`. Resolution (ADR-160 D4):

| Declaration | Command source | Logged `source` | `acceptance_provisioner_deprecated_source` |
|---|---|---|---|
| `target.provision` | the served argv from the run's pinned spec; both host families ignored | `spec_argv` | never |
| `target.provisioner: none` | nothing is provisioned; the identity gate still probes | `none` | never |
| `target.provisioner: <name>` | `FISHHAWK_ACCEPTANCE_PROVISIONER_<NAME>_*` (**deprecated**) | `spec` | with a `working_dir` |
| absent | the legacy `FISHHAWK_ACCEPTANCE_PREVIEW_*` pair (**deprecated**) | `legacy_env`, else `unconfigured` | `legacy_env` with a `working_dir` |

- **Supply switch (D3).** `FISHHAWK_RUNNER_SPEC_PROVISIONERS` is runner-process launch configuration and is ON only at the exact value `1` (ADR-161: unset, empty, `0`, `true`, `yes`, ` 1` and `1 ` are all off). It is not repository-keyed, and the runner never reads it from a checkout `.env`; acceptenv's and the gate env's default-deny allow-lists keep it from the agent and the hooks. With it off, a served block fails pre-spawn, category C, reason `spec_provisioner_capability_missing` (byte-identical to the server's code), whose detail names `FISHHAWK_RUNNER_SPEC_PROVISIONERS=1` as the remedy. This refusal runs before every other gate branch, the no-hosts skip included, and does not depend on the server: a backend that served the block anyway still cannot make a switched-off runner execute argv.
- **Capability (D7).** The runner appends `spec-provisioner` (`upload.CapabilitySpecProvisioner`, pinned byte-identical to the server's `capabilitySpecProvisioner`) to `X-Fishhawk-Runner-Capabilities` on every prompt fetch and ship only when the switch is exactly `1`. Unlike the other tokens it is a launch-time property, not a build-time one: a current runner launched without the switch is refused by fishhawkd with `409 spec_provisioner_capability_missing` before any prompt is served.
- **Checkout check (D2 item 3).** Before either hook runs, `checkProvisionCheckout` requires the dispatch `working_dir` to be a git work tree whose `origin` remote names the run's repository path: `owner/name` (or a nested group path), case-folded, with host and userinfo ignored, an https, http, ssh or git URL or scp-like `[user@]host:path` parsed (`redaction.GitOrigin`: plain name characters only, no query or fragment), one trailing `.git` trimmed, and a local-path or `file://` origin rejected. No `working_dir` dispatched (a CI runner without `--working-dir`, ADR-160 D6), a missing or non-directory path, a non-work-tree, no `origin`, an unparseable `origin` or a different path fails pre-spawn, category C, reason `acceptance_provisioner_checkout_mismatch`, with nothing provisioned and no teardown returned. The detail names the expected repository and at most the origin path that `redaction.GitOrigin` accepted; any other origin is only called unrecognized, because a password in it can shift where the path seems to begin. Its two git probes (`rev-parse --is-inside-work-tree`, `remote get-url origin`) run under an explicit environment: the credential-stripped `sanitizedGateEnv` base; `GIT_DIR`, `GIT_WORK_TREE`, `GIT_COMMON_DIR`, `GIT_INDEX_FILE`, `GIT_CONFIG`, `GIT_CONFIG_PARAMETERS`, `GIT_CONFIG_COUNT` and every `GIT_CONFIG_KEY_*` / `GIT_CONFIG_VALUE_*` removed; and `GIT_CONFIG_GLOBAL` / `GIT_CONFIG_SYSTEM` pinned to `/dev/null`. The check therefore compares the origin URL as written in the checkout's own `.git/config`: an ambient `GIT_DIR` cannot point the probe at another repository, and no global or system `url.<base>.insteadOf` rewrite applies. Whole-path equality means a path-prefixed (GitHub Enterprise) or local-path origin fails closed. The check detects a misbound checkout; it does not authenticate the checkout's contents.
- **Working directory and `argv[0]`.** The checkout check makes `working_dir` absolute once (`filepath.Abs`) and returns it; that one absolute path is the one checked, the hooks' working directory, and the base a slash-relative `argv[0]` resolves against, so a relative `--working-dir checkout` runs `./bin/stub` as `<runner cwd>/checkout/bin/stub` exactly once. An absolute `argv[0]` runs as given. A bare name resolves through the runner process's `PATH` (`exec.LookPath`), not the hook env's. There is no fallback to the runner's cwd.
- **Exec (D2).** `argv` and `teardown_argv` are exec'd directly, with no `sh -c` and no templating; a repository that wants a shell writes `["sh", "-c", "…"]`. Both run through `runPreviewHook`, the body the `sh -c` path also uses, so the contract above holds unchanged: credential-stripped gate env plus `FISHHAWK_PREVIEW_SHA`, `FISHHAWK_PREVIEW_TARGET_HOST` and an opted-in stage's `FISHHAWK_STAGE_*`; own process group with a group SIGKILL at the timeout and the 5s `WaitDelay`; teardown detached from cancellation, bounded by the provision budget, idempotent and run on every post-provision exit. The served `timeout_secs` / `ready_timeout_secs` set the budgets; absent, zero or negative values take 300 s / 60 s. Readiness polling is paced as for the host sources.
- **Identity (D2 item 5).** An unverifiable target fails pre-spawn, category C, reason `acceptance_target_unverifiable`, and the provisioned target is torn down. Stale, unreachable and provision failures are reported as for the host sources.
- **One source, no fallback.** `specProvisionGateConfig` reads neither host family's values, so no refusal or failure falls back to a registry entry or the legacy pair. Set host-family variables (the four `FISHHAWK_ACCEPTANCE_PREVIEW_*` knobs and any `FISHHAWK_ACCEPTANCE_PROVISIONER_*` entry) are logged `acceptance_provisioner_legacy_ignored` by name only. With no `teardown_argv`, the `acceptance_preview_teardown_missing` advisory names `target.provision.teardown_argv`.
- **Argv is never logged.** `acceptance_provisioner_resolved` carries `provisioner: ""` and `source: "spec_argv"`. A start failure (`argv[0]` missing, not executable, or not on `PATH`) is classified by type (`errors.As` / `errors.Is` on `*exec.Error`, `*fs.PathError`, `exec.ErrNotFound`, `exec.ErrDot`) and re-wrapped without the command path, in both the `acceptance_preview_provision_failed` detail and the teardown record. **Residual:** a hook that starts and then fails still has its own output tail recorded, which may echo its argv or files it read. Never put a secret in argv.
- **Deprecation log (D4).** A resolution through `spec` or `legacy_env` logs `acceptance_provisioner_deprecated_source {run_id, host, provisioner, source, replacement: "target.provision", precondition, reason}` right after the resolved line, and only on a runner dispatched with a `working_dir` (a non-empty `--working-dir`). A CI runner, whose `action.yml` leaves `working-dir` empty, logs nothing: the named registry stays its supported source. When the supply switch is off, `precondition` is `FISHHAWK_RUNNER_SPEC_PROVISIONERS=1` and the reason names it as the runner-side precondition; otherwise it is empty. The line carries names only, never a command, argv or variable value.
- **Tests.** `specprovision_test.go` and `previewprobe_test.go` (`TestAcceptanceTargetGate_SpecProvision_*`, `TestAcceptanceTargetGate_DeprecatedSource_*`, `TestAcceptanceTargetGate_NamedProvisioner_UnverifiableStillWarns`); the upload pin and header tests in `runner/internal/upload`; the run()-level paths in `acceptance_test.go`.

#### Per-stage environment (`target.stage_environment`, ADR-115 / [#4019](https://github.com/kuhlman-labs/fishhawk/issues/4019))

An acceptance stage whose target opts in is served `acceptance_stage_environment: true` (`FetchedPrompt.AcceptanceStageEnvironment`). The runner then leases a 10-port block from `runner/internal/stageenv` before the egress proxy starts (`acceptancestageenv.go`), exports `FISHHAWK_STAGE_PORT_BASE` / `FISHHAWK_STAGE_NAMESPACE` / `FISHHAWK_STAGE_ID` to the provision and teardown hooks and the agent, and rebinds the target host, proxy allow-list, Seatbelt profile, identity probe and prompt URL to `<declared host>:<port_base>`. The hook contract, the target-line guard, the persisted-scenario reverse mapping and the limits are in `docs/acceptance-preview.md` § "Per-stage environment".

- **`FISHHAWK_STAGE_PORT_POOL`** — `<lo>-<hi>`, default `24000-25999`. Both ends must be aligned to the 10-port block (`lo % 10 == 0`, `(hi+1) % 10 == 0`), so lock files are keyed by absolute block base and differently configured runners agree on block identity. The default sits below the Linux (32768–60999) and IANA/macOS (49152–65535) ephemeral ranges. A malformed value fails the stage `acceptance_stage_environment_unallocated`.
- **Lock directory** — `$TMPDIR/fishhawk-stage-ports` (`os.TempDir()`), created `0700`. It is refused, never repaired (no `chmod`), unless `lstat` shows a real directory (not a symlink) owned by the runner uid with no group or other permission bits; the refusal names the offending mode or uid. Lock files are opened `O_NOFOLLOW`, must be regular files, are held by an exclusive `flock` until the lease is released after teardown, and are never unlinked. **Every runner on one host must share `TMPDIR`**: a runner with a different `TMPDIR` has its own lock domain. On Linux, where `/tmp` is shared between users, the remedy for a directory another user owns is a per-user `TMPDIR` shared by every runner of that user.
- **Bind check** — every port of a candidate block must be bindable on every loopback address the declared host can dial: `127.0.0.1` for `127.0.0.1`; `127.0.0.1` and `::1` for `localhost` (`EADDRNOTAVAIL` on `::1`, a host without IPv6 loopback, counts as free). A busy block is skipped.
- **Capability token** — the runner advertises `stage-environment` in `X-Fishhawk-Runner-Capabilities` on every build since #4019 (unlike `spec-provisioner`, which also needs the runner's launch-time switch; "Spec-declared provisioner" above). `target.stage_environment` needs a runner built from #4019 or later: the backend refuses an opted-in prompt fetch from a runner without the token (409 `stage_environment_capability_missing`, stage failed category C), so an older runner never provisions the stage at the fixed port. Do not opt a repository's workflow in until every runner on its hosts carries the token.
- **Events and reasons** — `acceptance_stage_environment_allocated {run_id, stage_id, port_base, namespace, target_host}`; category-C `acceptance_stage_environment_unbound` (target host not exactly one `localhost` / `127.0.0.1` entry, with no allocation, or the prompt lacks its `Target instance URL:` line) and `acceptance_stage_environment_unallocated` (pool, lock directory or file, exhaustion).
- **Not opted in** — no allocation, no rebind, and the hook env is unchanged. The one intended exception: acceptenv refuses a `FISHHAWK_ACCEPTANCE_ENV_` passthrough of any of the three `FISHHAWK_STAGE_*` names on every acceptance stage, so an operator value can never forge a block the allocator did not lease.

#### This repository's preview hooks (`scripts/dev preview` / `preview-down`)

These are this repository's registered values, not a runner default; the runner has no built-in provision or teardown command.

`scripts/dev preview [<sha-or-ref>]` (the arg defaults to `$FISHHAWK_PREVIEW_SHA` so the provisioning hook can invoke it bare) resolves the merge candidate — a full SHA already in the checkout with no fetch, otherwise through a bounded, non-interactive `git fetch` (`FISHHAWK_PREVIEW_FETCH_TIMEOUT`, default 60s; [#4058](https://github.com/kuhlman-labs/fishhawk/issues/4058), `scripts/README.md` § "Ref resolution and the bounded fetch") — and checks it out in a detached worktree under `.fishhawk/cache/preview-worktree` — inside the already-gitignored `.fishhawk/cache/`, so a live preview never dirties the main tree's `git status` or `-dirty`-stamps dev builds.

It builds fishhawkd GitSHA-stamped via the existing `_build_ldflags` path (clean detached checkout → no `-dirty`), DROP/CREATEs the isolated `<dbname>_preview` database on each start (PR-branch migrations never touch the dev DB) and migrates it with the preview binary, then serves on `FISHHAWK_PREVIEW_ADDR` (default `localhost:8090`, distinct from the orchestrating 8080), gated on `/healthz` echoing the stamped `git_sha` (pid tracked in `.fishhawk/preview.pid`). `scripts/dev preview-down` TERM→KILLs the tracked pid and removes the worktree.

**Least-privilege preview credential (E31.19 / #1577).** The UNTRUSTED merge-candidate binary is NOT handed the operator's dev-Postgres superuser URL. `scripts/dev preview` provisions a dedicated non-superuser role (default `fishhawk_preview`; `FISHHAWK_PREVIEW_DB_ROLE` / `FISHHAWK_PREVIEW_DB_PASSWORD` overridable) that OWNS only the throwaway `<dbname>_preview` database and is DENIED CONNECT to the dev database (`REVOKE CONNECT … FROM PUBLIC` and explicitly from the role).

The role is NORMALIZED (`ALTER ROLE … NOSUPERUSER NOCREATEDB NOCREATEROLE NOREPLICATION NOBYPASSRLS`) on every provision, so a pre-existing/tampered role is forced back to the contract. The admin (operator) URL is used ONLY for the privileged role/DB provisioning and never reaches branch code; the preview URL the binary receives bears the least-privilege role.

The role is a stable, idempotently-(re)created artifact — not dropped at `preview-down` (it owns the persisted preview DB). The `REVOKE CONNECT … FROM PUBLIC` on the dev DB is a documented durable side effect (rollback SQL in the `scripts/dev` header comment). Preview helpers are unit-tested in `scripts/test-dev` (pure URL/SQL shape + an optional live psql-gated containment check of both role-connect modes).

#### Merge-candidate tree for repository-content criteria (#1881)

After the identity gate passes and before the agent spawns, the runner also provisions a disposable **merge-candidate checkout** — a `git worktree add --detach` of the same `acceptance_expected_head_sha` the gate verified, taken against the operator's dispatch `working_dir` (the repo the lineage worktrees hang off), at the run/stage-keyed path `/tmp/fishhawk-acceptance-tree-<run>-<stage>` (mirrored byte-for-byte between the prompt's `AcceptanceTreePath` and the runner's `acceptanceTreePath`). "Read-only" is a prompt-directed convention the agent is instructed to honor, not a mechanically enforced property: the worktree shares the dispatch repo's git admin dir and object store, so it is not an isolated clone (this does not widen the ADR-050 containment boundary — credential-free env + no MCP token + egress proxy, never filesystem isolation). This is the ONE tree the acceptance prompt's Posture B names for repository-content criteria: the agent's own `WorkingDir` stays the fresh **empty** temp dir (diff-withholding is unchanged), so without this checkout a repository-local criterion would grep whatever tree it found on the host — the dispatch checkout or a lineage worktree, either of which `working_tree_restored` may have detached back to `main`, so a reference the PR deletes appears to remain and the criterion false-fails (`#1881`). The prompt hard-rule forbids evaluating a repository-content criterion against any other checkout and instructs the agent to mark the criterion `skipped` when the sanctioned checkout is absent. Provisioning is **warn-and-proceed**: an empty expectation, an unfetchable SHA, or a non-git dispatch dir emits `acceptance_tree_skipped` / `acceptance_tree_failed` and the stage continues (the empty-expectation case is now reachable only on a stage that declares NO target hosts — with a declared host the identity gate fails the stage on `acceptance_expected_head_unresolved` before this runs, #3091) (an honest skipped criterion beats a false `assertion_fail`, and preview-target criteria are unaffected). The checkout is torn down on **every** post-provision return (`git worktree remove --force`, with an `os.RemoveAll` + targeted `git worktree remove --force --force <path>` (deregisterWorktree) fallback — never a repo-wide prune, which would deregister any worktree invisible to the runner (#4281). Double force clears a locked entry and an already-missing tree, and the registration check resolves the parent's symlinks so the macOS `/tmp`→`/private/tmp` alias still matches), emitting `acceptance_tree_removed` (`"fallback":"rm_deregister"` on the fallback path) or `acceptance_tree_teardown_failed` (`; deregister: <err>` when the entry is still registered or the listing fails). Teardown runs on a detached, bounded context, is best-effort, and never changes the stage outcome. Before every `worktree add`, a stale leftover directory at the keyed path is removed (`acceptance_tree_stale_swept`) and the keyed path alone is deregistered the same way, unconditionally: a registration whose directory is already gone (runner killed, then `/tmp` cleaned) would otherwise make the add refuse and leave the agent unprovisioned. deregisterWorktree refuses a non-absolute path before any git call, because git resolves a relative `worktree remove` argument by trailing path components and could match a foreign worktree.

### OTel trace export (#649 / #679)

`internal/otelemit` emits one OpenTelemetry GenAI trace per stage invocation. Emission is **gated by `OTEL_EXPORTER_OTLP_ENDPOINT`**: when unset (the default), `Bootstrap` returns a disabled Emitter whose methods are no-ops, so the implement loop is completely unaffected. When set, an OTLP/HTTP exporter (`otlptracehttp`) POSTs spans to `{endpoint}/v1/traces`, honouring the standard `OTEL_EXPORTER_OTLP_*` env vars.

Span shape (one trace per run, stitched under the deterministic `otelemit.TraceIDFromRunID` trace id across the separate per-stage runner processes):

- `stage <name>` — parent span; attrs `fishhawk.run_id`, `fishhawk.stage`. Span status records the stage outcome (Ok / Error).
- `chat <model>` — child model-call span; GenAI-semconv attrs `gen_ai.system=anthropic`, `gen_ai.operation.name=chat`, `gen_ai.request.model`, `gen_ai.usage.input_tokens` / `output_tokens`, optional `gen_ai.request.temperature`; plus `fishhawk.*` cost/repro attrs `fishhawk.cost.usd`, `fishhawk.cost.estimated`, `fishhawk.cost.priced`, `fishhawk.pricing.as_of`, `fishhawk.latency_ms`, `fishhawk.repro.temperature_available` (spelled fully qualified because that is what `EmitStage` emits and `otelemit_test.go` asserts).

To view traces locally, start the opt-in Jaeger all-in-one (`docker compose --profile otel up -d`), set `OTEL_EXPORTER_OTLP_ENDPOINT=http://localhost:4318`, and open the Jaeger UI at http://localhost:16686. **Caveat**: the collector must be reachable from where the runner actually executes — under the standard dogfood loop the runner runs on a GitHub-hosted CI runner where `localhost:4318` is the CI host's loopback, so end-to-end local viewing requires invoking `fishhawk-runner` locally (see "Local invocation" above). The customer-facing description of the export — the single `OTEL_EXPORTER_OTLP_ENDPOINT` switch, the vendor-neutral OTLP posture, and the reachability matrix over all three runner kinds — is the public [Operating > Tracing](https://kuhlman-labs.github.io/fishhawk/operating/tracing/) page. Full span-attribute reference, the k8s Jaeger story (#895), and the GHA-export deferral are in `internal/otelemit/README.md`.

### Fix-up landing controls (E68.1 / #2884, E68.14 / #3022, E68.15 / #3023)

A fix-up pass must prove its work reached the PR branch before the stage reports success. Run 8ae65577 (PR #2883) reported `fixup_no_changes` with its work stranded in dangling `fishhawk verify wip` commits and a stash, and the re-review then certified fixes against a sha that is not on the PR. Two controls in `fixupland.go` close it; both run on the isFixup path only. **Ordering, stated correctly** (it was documented backwards until #3023): the pre-push snapshot is captured BEFORE `CommitAndPush` but AFTER the committed-tree verify gate has already created and unwound its throwaway commit — `runVerifyFixLoop` runs in `run()` and `openPRAndShipArtifact`, which owns the snapshot, is called after it. No control detects a dangling commit; the one that claimed to was removed in #3023 (see "The dangling-commit gap" below).

**Snapshot (captured before the push).** `fixupStashList` (`git stash list`) records the pre-pass stash stack. A snapshot READ failure sets `fixupSnapshotErr`, which makes the stranded-work check below fail CLOSED (category C, retryable) rather than silently skip — with no baseline the runner cannot prove the work landed, the exact condition #2884 exploited. **Since #3023 the STASH snapshot is the SOLE input to that fail-closed signal, and the reflog is no longer read at all.** This is a real NARROWING of a fail-closed surface, recorded here so it is operator-visible: a `git reflog` read failure used to fold into `fixupSnapshotErr` and fail the pass category-C, and no longer does. That is correct — the runner no longer consults the reflog, so a reflog fault carries no information about whether the work landed — but it is a behavior change, not merely a deletion of dead code. The stash read remains the fail-closed baseline (pinned by M4). The stack is the SHARED `refs/stash`, so the baseline only excludes entries that existed before the pass. Which net-new entries belong to this pass is decided at check time, by lineage (probe 1 below, #4786). `gitStashList` gives each entry its FIRST parent, read in one batched `git log --no-walk=unsorted --format=%H %P <sha...>` (not `%P` inside `git stash list`, which is a reflog walk). A failure of that read fails the snapshot closed like the list read. An entry with no parent is not an error.

**Control 1a — the no-changes branch (`strandedFixupWork`).** Before reporting `fixup_no_changes`, three probes run, each fail-closed:

- a NET-NEW stash entry made by this pass (present now, absent from the pre-pass snapshot) — a stash is never a valid terminal fix-up artifact; the snapshot comparison keeps a pre-existing operator stash from false-firing. Since ADR-115 D2 / #4648 `CommitAndPush` never writes `refs/stash`, so a net-new entry comes from the agent or from a concurrent session in another worktree. **Lineage attribution (#4786).** A stash entry's first parent is HEAD when the entry was made (git-stash(1) DISCUSSION). `stashOwnedByStage` counts an entry as this pass's only when one of the pass's anchors is an ancestor of, or equal to, that parent. The direction matters: the main checkout's HEAD on main is an ancestor of every PR branch, so the reverse test would attribute every main-checkout stash. The anchors (`stashLineageAnchors`) are the checkout tip `checkoutFixupBase` established (`cfg.fixupCheckoutTipSHA`, the pass's true start point) and the post-agent base tip. The base tip is an anchor ONLY when there is no checkout tip, or when it descends from the checkout tip. Otherwise the checkout tip is the sole anchor, so an agent that runs `git reset --hard origin/main` cannot turn every main-checkout stash into this pass's. An entry that descends from no anchor is FOREIGN: it is returned beside the reasons and logged as one `fixup_stash_foreign_ignored {stash_sha, parent_sha, anchors}` event per entry, never dropped silently. Two conservative degrades keep the pre-#4786 behaviour where attribution is impossible: with no anchor at all, or for an entry with no first parent, the entry still counts as this pass's. An anchor or ownership ancestry-probe failure fails CLOSED (category C). The anchors resolve lazily, on the first net-new entry with a parent, so a clean stash runs no ancestry probe. **Residuals.** Over-attribution: any stash whose first parent is at or beyond an anchor is attributed to this pass. Examples: a same-run acceptance or review worktree checked out at the PR head, an operator's checkout of the PR head, or a run stacked on this PR branch. All of these fail SAFE (category B, the operator retries). Under-attribution: an agent that moves HEAD below or off the checkout tip's lineage (`git reset --hard origin/main`, or a checkout of another branch) and then stashes makes an entry that descends from no anchor. It is logged as foreign, not caught by probe 1. Probe 3 still catches that work when the verify gate certified it. The residual is UNCOVERED when probe 3 has no witness: no verify command is configured, or the work was out of declared scope. `TestStrandedFixupWork_MovedBelowCheckoutTipStashResidual` pins both halves;
- a local HEAD that advanced past the base tip in unpushed commits;
- **probe 3 (`verifiedFixupWorkStranded`, #3022) — verified work that did not reach the branch.** The instrument is NOT the reflog and NOT commit creation: it is the verify gate's own certified tree. The committed-tree verify gate (`runVerifyFixLoop` / `runVerifyGateCommitted`) records `verifiedTreeSHA` — the tree object hash of the scope-only throwaway commit it certified — and that value is threaded into `openPRAndShipArtifact` as a parameter. When it differs from the tree of the fix-up base tip yet `CommitAndPush` reports NoChanges, the pass verifiably HAD in-scope work at verify time that is now on neither the working tree nor the branch. Probe 3 is the instrument for the commit-reset-no-stash-no-changes shape (#3022), and no snapshot ordering can blind its certified-tree witness. Probe 3 cannot false-fire on the verify gate's normal residue: a healthy pass never reaches the no-changes branch (its edits stay staged in the working tree after `gitResetSoftHEAD1`, so `CommitAndPush` commits and pushes them), and a genuinely-no-work pass carries an EMPTY `verifiedTreeSHA` (`commitVerifyWIP` makes no commit when nothing is staged), which probe 3 treats as no witness and never flags. It ABSTAINS on three honest residuals — no verify witness (empty `verifiedTreeSHA`), no base tip, or a certified tree byte-identical to the base tree — and FAILS CLOSED (a non-nil error → category C) when the base tip's tree cannot be resolved, never a silent clean verdict.

Any reason → `ErrFixupWorkStranded` (category B), the failure path reports `{failed, B}`, and #788 recovery restores the pre-fix-up review gate. A probe error or an unavailable snapshot → `ErrVerifyInfraFailure` (category C). A clean check falls through to the byte-identical `fixup_no_changes` report. The `fixup_work_stranded` log line carries `verified_tree_sha` so the operator can see the certified tree probe 3 compared against.

**Control 1b — the push branch (`verifyFixupPushLanded`).** Before reporting `fixup_pushed`, re-read the remote branch tip via `git ls-remote` (`gitops.RemoteBranchTipURL`, using the SAME forge-derived URL VALUE and run token `CommitAndPush` pushed with — since E45.80 / #3613 the probe reuses the `remoteURLFor` result computed for the push rather than recomputing it, so no second expression can drift) and require it to reflect the pushed head. `ls-remote` exits 0 with empty stdout for an absent branch, so an absent tip is `("", nil)` (category B, "push did not land") while an ls-remote FAILURE is `("", err)` (category C) — the two are never conflated.

**Semantics decision (condition 3): EXACT equality, not descendant tolerance.** A concurrent push landing on top of ours between our push and this re-read — a vouch commit, a bot formatter, another runner — therefore produces a category-B "push did not land" FALSE POSITIVE. The trade is deliberate: a descendant check needs a network fetch of the remote commit plus its own failure surface on the success path, while the race window here is milliseconds and its failure mode is SAFE (category B → the operator retries; no bad merge ships). If that false positive is ever observed in practice, revisit with a fetch-based `merge-base --is-ancestor <pushedHead> <fetchedTip>` descendant check.

**Deliberately narrow (condition, risks).** Control 1 fires only on the no-changes branch, where #2884 landed. A fix-up that DID commit and push while also leaving a stash behind is not failed by control 1 — control 1b proves that pass's own commit reached the branch, but a second stashed edit would still be silently lost. Making a leftover stash fatal on the push path too would fail passes where the pre-agent tree was already dirty; the narrower rule is the deliberate choice. Probe 3 (#3022) closes the commit-reset-no-stash-no-changes shape but does NOT close two blind spots, stated as honest residuals: (a) a pass whose work was ENTIRELY out of declared scope — `StageScoped` stages nothing, so `commitVerifyWIP` makes no commit and `verifiedTreeSHA` is empty, leaving no witness; and (b) a stage running with NO verify command configured, where no gate runs and `verifiedTreeSHA` is always empty. Both are the direct consequence of choosing a runner-OBSERVED witness (the gate's certified tree) over an agent-DECLARED one; this repo's own `.fishhawk` workflow configures a verify command, so the dogfood loop is covered.

**The dangling-commit gap, stated explicitly (#3023).** NO control here detects a dangling commit as such, and none claims to. #2884 shipped a reflog provenance probe (`reflogStrandedCommits`) that did claim it; #3023 REMOVED it rather than repositioning it, because it was provably inert and read as coverage it never provided. Two facts, both checked against the tree: its pre-pass snapshot is captured inside `openPRAndShipArtifact`, AFTER `runVerifyFixLoop` has already created and unwound the gate's throwaway commit, so every `fishhawk verify wip` commit it could have flagged was already in its own baseline and skipped; and `strandedFixupWork` runs ONLY on the `CommitAndPush` NoChanges branch, where `CommitAndPush` short-circuits "with no other side effects" — so on the one branch that probe executed, its snapshot-to-check window contained no commit-creating operation at all. Repositioning the snapshot cannot fix this: an EARLIER snapshot fires on every legitimate pass where verify ran, and a `fishhawk verify wip` SUBJECT FILTER excludes exactly the commits of interest. No reflog instrument can separate stranded fix-up work from ordinary verify-gate residue at ANY snapshot placement, because the two are formally identical. Probe 3's certified-tree witness is what covers that shape, subject to its own two residuals above.

The unit contract for the helpers is pinned in `cmd/fishhawk-runner/fixupland_test.go` (one case per probe mode + error identity, including probe 3's incident-shape reproduction, empty-witness / empty-base-tip / base-equal abstains, the base-tree-resolve fail-closed, a three-mode case asserting each probe's OWN reason substring so a silently dropped probe cannot hide behind a count, and `TestStrandedFixupWork_DanglingCommitResidual`, which builds the genuine post-unwind no-changes state in a real repo — asserting a clean status, a clean index, a clean working tree, HEAD at the base tip and no stash, with the dangling object proven present and unreachable — then pins BOTH halves of the gap above: zero reasons with no verify witness, and exactly one probe-3 reason once the gate's witness exists; for #4786 probe 1's lineage attribution, real-git tests over a main worktree and two sibling linked worktrees that share one `refs/stash` — `TestStrandedFixupWork_SiblingWorktreeStashIgnored`, `_OwnWorktreeStashStillStrands`, `_BaseTipOffCheckoutLineageIsNotAnAnchor` and the `_MovedBelowCheckoutTipStashResidual` residual — plus `TestGitStashList_TwoStashesNewestFirstWithSubjects` (Parent is the stash-time HEAD), `_ParentlessEntryHasEmptyParent`, `_ParentReadFailureIsAnError`, `_UnbornHeadEmptyStashIsNotAnError` and the seamed `TestStrandedFixupWork_NoAnchorsAttributesEveryNetNewEntry`, `_ParentlessNetNewEntryStillStrands`, `_StashOwnershipProbeErrorFailsClosed`, `_AnchorProbeErrorFailsClosed`, `_BaseTipDescendingFromCheckoutTipIsAnAnchor` and `_NoNetNewEntryRunsNoAnchorProbe`) and `internal/gitops/commit_test.go` (`RemoteBranchTipURL`'s absent-vs-failure discrimination); the end-to-end run() contract in `cmd/fishhawk-runner/main_test.go` (M1, M2 and M4–M7 for #2884 — M2b, which asserted run() wiring through the removed reflog seam while its name claimed incident detection, went with the probe in #3023 — plus M8–M10 for #3022: M8 drives the incident shape end to end through the REAL verify gate and asserts `{failed, B}`, M9 proves no false positive on healthy verify residue, M10 proves the empty-witness abstain — each with a deletion counterfactual — plus M11–M12 for #4786: M11 `TestRun_Fixup_NoChanges_StashOwnershipAnchorsOnCheckoutTip` proves the checkout tip reaches probe 1 as the anchor, and M12 `TestRun_Fixup_NoChanges_ForeignStashReportsNoChanges` proves a foreign entry reports `fixup_no_changes` and logs `fixup_stash_foreign_ignored`).

### Counterfactual self-report — both passes (E68.20 / #3042, E68.9 / #2929)

The fix-up self-report sidecar (`/tmp/fishhawk-fixup-selfreport-<run>-<stage>.json`, `#1210`) carries an OPTIONAL `counterfactuals` array beside `verify_status` and `obligations`: one entry per control the pass ADDED or TIGHTENED and then counterfactually tested. Each entry is `{"control_path": "...", "observed": "red|green|not_run", "restored": true, "record": "<what you mutated and saw>"}`.

`validateFixupCounterfactuals` (main.go) validates it fail-closed PER ENTRY, DROPPING an entry with a named `fixup_counterfactual_dropped` log event — never widening the whole-sidecar rules (malformed JSON / a stale run/stage id still discards everything, including the counterfactuals, before per-entry validation runs):

| Drop reason | Rule |
|---|---|
| `path_not_in_scope` | `control_path` is not a member of the stage's declared `scope.files` set |
| `unknown_observed` | `observed` is not exactly `red`, `green` or `not_run` |
| `missing_restored` | the `restored` key is ABSENT from the entry |
| `missing_record` | `record` is empty or whitespace |
| `over_cap` | the cap's worth of entries has already been retained; this one is past `maxFixupCounterfactuals` (20) |

`over_cap` is checked FIRST in the loop, ahead of the per-entry rules. Once the cap's worth of entries has been retained nothing further CAN be retained, so the cap is the reason the entry is dropped and diagnosing its (now irrelevant) malformation would misattribute it. Cap-first also makes the tally deterministic — every entry the loop sees after the retained set fills logs exactly `over_cap` — which is what lets `TestValidateFixupCounterfactuals_Cap` assert an exact drop COUNT and the FIRST-N-in-sidecar-order retention, rather than a length-only check a validator retaining an arbitrary twenty would pass. Retention identity comes from a UNIQUE `control_path` per fixture entry (`cfScopeN`), NOT from the `{observed, restored}` enums: those have only six combinations and cycle every six entries, so an enum-only marker is byte-identical under a window shifted by six, twelve or eighteen and the test would catch only *some* permutations. The path is the one per-entry field with an open (scope-bounded) value space, so with one path per entry the retained sequence is uniquely determined position by position and ANY permutation or shift reddens; the enums still cycle alongside, but nothing rests on them. `TestValidateFixupCounterfactuals_CapWinsOverMalformation` pins the ordering itself.

`restored` is decoded into a `*bool`, and that is load-bearing. A plain `bool` decodes an OMITTED key to `false` and RETAINS the entry, rendering `restored:false` — indistinguishable from an agent that ran the mutation and honestly reported it did NOT restore the control. The pointer keeps the two claims distinct: absent is DROPPED, an explicit `false` is RETAINED and rendered.

**The `record` text NEVER crosses the upload boundary.** It is REQUIRED (it forces the agent to have actually run the mutation) and then DISCARDED on the runner, verbatim to #2737's rationale: the fix-up agent runs arbitrary repository commands, so it controls every byte of that text, and carrying it over the trace bundle into a reviewer prompt would be an egress path for repository content that never appears in the committed diff. What crosses is the `{control_path, kind, observed, restored}` quad — a path the operator already declared, a runner-DERIVED classification, a closed enum, and a bool. `control_path` is constrained to the declared scope set for the same reason, not merely checked non-empty. The drop log echoes only sanitized values (`<not-in-scope>` / `<invalid>`).

**`kind` is RUNNER-DERIVED, never agent-authored (E64.13 / #3107).** For each RETAINED entry the runner stamps `kind` = `production` | `test` by `classifyCounterfactualControlKind(control_path)`, computed AFTER the scope-membership check so it is only ever derived from a path the operator already declared. The decode struct `fixupCounterfactualReport` carries NO `kind` member, so an agent that writes `"kind":"test"` into the sidecar is ignored by `encoding/json` exactly as any other unknown key is — no new agent-controlled string crosses the upload boundary. `TestValidateFixupCounterfactuals_AgentSuppliedKindIsIgnored` pins that derived-not-declared property. The classifier is a closed set: a base name (`filepath.Base`, so a directory named `foo_test.go/` cannot flip a file below it) matching `*_test.go`, `*.test.ts(x)` or `*.spec.ts(x)` classifies `test`; EVERYTHING else — including a test helper living in a non-test `.go` file — classifies `production`. That default-to-production is the fail-safe direction: a production control mislabelled `test` would tell the reviewer a real green is EXPECTED and SUPPRESS a genuine defect signal, whereas a test-side control mislabelled `production` only draws the concern we already get today. The lens lets the reviewer distinguish an EXPECTED green on a test-side guard (deleting an assertion cannot redden the test that holds it) from an ANOMALOUS green on an unpinned production control. `kind` is stamped at the ONE shared append site in `validateFixupCounterfactuals`, so BOTH channels (initial + fix-up) carry it with no fork.

The surviving quads ride the `fixup_counterfactuals` trace event into `gate_evidence` (`gateevidence.go`), and the backend renders them to the implement re-review under explicitly AGENT-CLAIM authority — the runner never witnessed the mutation, so `observed: red` does NOT close the no-op-mutation class. EVIDENCE ONLY: the block never touches `res.OK`, `res.FailureCategory` or budget. `kind` is additive on the wire (`omitempty`): an older bundle carrying no `kind` decodes to the empty string and its row renders exactly as it did before the field existed.

**The INITIAL implement pass has its own sidecar (#2929).** #3042 wired the carrier to the FIX-UP pass only — `main.go` read the self-report under `stageType == "implement" && cfg.fixup` — while `writeCounterfactualDiscipline` renders on BOTH passes and told the initial implement agent to record its RED outputs in the PR `## Notes`. The implement review is diff-only and never receives the PR body, so that evidence structurally could not reach the reviewer. The initial pass now writes `/tmp/fishhawk-counterfactuals-<run>-<stage>.json`:

```json
{"run_id":"…","stage_id":"…",
 "counterfactuals":[{"control_path":"…","observed":"red","restored":true,"record":"…"}]}
```

`loadCounterfactualReport` applies a WHOLE-SIDECAR fail-closed ladder before per-entry validation:

| Sidecar state | Result | Log | File after |
|---|---|---|---|
| absent (nothing at the path, confirmed by `os.Lstat`) | `nil` | none (the common no-op) | still absent |
| present but UNREADABLE (a directory at the path, a permission failure, a DANGLING SYMLINK) | `nil` | `counterfactual_report_unreadable`, plus `counterfactual_report_unremovable` if cleanup ALSO failed | REMOVED (recursively), or SURVIVES and is named as such |
| malformed JSON | `nil` | `counterfactual_report_invalid` | REMOVED |
| embedded `run_id`/`stage_id` not matching this stage | `nil` | `counterfactual_report_stale` | REMOVED |
| well-formed and fresh | the validated triples | per-entry drops only | REMOVED (consumed) |

The absent-vs-unreadable split is a deliberate improvement over `loadFixupSelfReport`, which returns on the read error BEFORE installing its deferred removal and so leaves an unreadable sidecar on disk contrary to its stated every-return-path cleanup invariant.

**Absence is decided by `os.Lstat`, NOT by the read error.** `os.ReadFile` follows symlinks, so a DANGLING SYMLINK at the keyed path — present agent-authored state — reports the missing TARGET's `ENOENT`, byte-indistinguishable from genuine absence. A loader trusting the read error alone would take the silent no-op branch and leave that symlink on disk, bypassing the cleanup row above entirely. So the not-exist branch re-checks with `pathExists` (`os.Lstat`, which does not follow the link): actual absence returns silently, a present-but-broken link falls through and is removed fail-closed under `counterfactual_report_unreadable`. `TestLoadCounterfactualReport_DanglingSymlinkIsPresentState` pins it, asserting the log and the on-disk state via `os.Lstat` — the return value is `nil` either way, and an `os.Stat` absence check would report not-exist for a SURVIVING dangling symlink and green the bug.

**Cleanup failure is DETECTED and surfaced, never swallowed.** An agent controls what sits at the sidecar path, so it can construct one for which both the read and the recursive removal fail (a non-empty directory whose parent denies write). Reporting only `counterfactual_report_unreadable` would let a PERSISTENT path read as successfully cleaned, so a failed removal emits its own `counterfactual_report_unremovable` line naming the error — BESIDE the unreadable line, not instead of it, since the read failure and the cleanup failure are two distinct facts. The same holds on the SUCCESSFULLY READ path: the deferred consumption reports its failure too, because the return value is identical either way and only the log and the surviving path can tell an operator what happened. The stale log echoes the AGENT-AUTHORED embedded ids through `safeSidecarID`, which bounds each to 64 bytes with a `…` marker: `%q` escapes control characters but does not bound length, so without it an agent could push arbitrary-length text into the runner log.

**The per-entry drop table above is SHARED, not duplicated.** Both channels call the same `validateFixupCounterfactuals` with the same rules, the same `fixup_counterfactual_dropped` log and the same discard of the `record` text. One validator means the two channels cannot drift into disagreeing about what a valid entry is.

**The two channels are EXACT COMPLEMENTS.** The initial-pass branch is guarded by `stageType == "implement" && !cfg.fixup`, the precise negation of the fix-up block's `cfg.fixup`, so exactly ONE channel reads per pass and a claim can never be double-counted into `gate_evidence`. `TestCounterfactualChannels_AreExactComplements` pins both branch CONDITIONS structurally, by parsing `main.go` — run() takes `(args []string, logSink io.Writer)`, spawns the agent CLI and does real git work, so the conditions have no other vehicle — along with the evidence-only invariant.

**What each branch DOES is pinned behaviorally, not structurally.** The two branch bodies live in `emitInitialCounterfactuals` and `sweepUnreadCounterfactualReport` precisely so a unit test can drive them against a redirected `counterfactualReportDir`: `TestEmitInitialCounterfactuals_AppendsTheEventAndConsumesTheSidecar` asserts the `fixup_counterfactuals` event actually lands on `res.Events` with the validated triples and the sidecar is gone from disk, and `TestSweepUnreadCounterfactualReport_RemovesTheFileAndDoesNotValidate` asserts the file's absence POSITIVELY via `os.Stat` (rather than inferring it from a missing event, which is equally consistent with the file being left unread) plus the absence of a `fixup_counterfactual_dropped` line, which is the observable signature of the sweep having READ the sidecar it must only delete — its fixture entry is deliberately INVALID so that half can go red at all. It makes NO claim about `res.Events`: `sweepUnreadCounterfactualReport` never receives `res`, so such an assertion is a tautology no implementation can redden; the mutual-exclusion property lives in the two tests named around it instead. A text match cannot reach either: a call placed under dead code, or a sweep that runs but fails to remove the file, passes the structural assertion and reddens the behavioral one — both proven by deletion. `TestFixupBranch_SweepsTheInitialPassSidecar` is correspondingly narrowed to the WIRING claim: the fix-up branch reaches the sweep helper and does NOT call `loadCounterfactualReport`.

**`sweepStaleCounterfactualReport` is called from TWO places, and each names its OWN reason** — the two situations are different facts about the run and an operator must be able to tell them apart from the log alone, without inferring from where in the stage the line appeared:

| Call site | `reason` | What a removed file means |
|---|---|---|
| pre-invoke, beside `sweepStaleFixupSelfReport` | `pre_invoke_stale_leftover` | a leftover from a prior retry of this same run/stage; no agent on THIS attempt authored it |
| end of the fix-up branch (`sweepUnreadCounterfactualReport`) | `fixup_pass_authored_unread` | one THIS pass's agent wrote, which the fix-up channel deliberately does not read (a fix-up carries its counterfactuals in the #3042 self-report sidecar instead) — swept rather than left in `/tmp`, where a human would find a file that looks like live evidence |

Removal is RECURSIVE (`os.RemoveAll`), because an agent can put a non-empty DIRECTORY at the sidecar path that a non-recursive `os.Remove` could never clear; presence is decided by an `os.Lstat` first, since `os.RemoveAll` reports success for an absent path and the common no-op must stay silent. A sweep that FAILS emits `counterfactual_report_sweep_failed` with the error instead of `counterfactual_report_swept` — a path that survives is never reported as removed.

That recursion is pinned POSITIVELY by `TestSweepStaleCounterfactualReport_NonEmptyDirectoryIsRemovedRecursively`: a non-empty directory whose parent is WRITABLE, asserting `counterfactual_report_swept` and `os.Lstat` not-exist afterwards. The writable parent is what makes it discriminating — `TestSweepStaleCounterfactualReport_RemovalFailureIsSurfaced` denies the parent write, a fixture on which BOTH `os.Remove` and `os.RemoveAll` fail, so it would pass identically under either implementation and the claim above would rest on nothing.

**The `fixup_counterfactuals` event kind is retained for the initial pass ON PURPOSE.** `composeGateEvidence`, `bundle.GateEvidence.FixupCounterfactuals` and the backend's `server/trace.go` mapping were already pass-agnostic, so reusing the kind means NO wire change and a pinned older backend keeps parsing a newer runner. Renaming it would be silently DROPPED by that backend's `composeGateEvidence` switch — evidence lost with no error, in both skew directions. The reviewer-facing block is correspondingly retitled pass-agnostically (`### Counterfactual self-report (agent CLAIM — not a runner observation)`).

### Plan-declared counterfactuals — runner-executed (E85.3 / [#4143](https://github.com/kuhlman-labs/fishhawk/issues/4143))

`counterfactual.go`. The approved plan's `counterfactuals` arrive on the prompt response (`FetchedPrompt.Counterfactuals`). On an implement or fix-up pass whose committed-tree verify gate passed, `run()` calls `runPlanCounterfactuals` immediately before the gate-evidence composer; it returns EXACTLY ONE observation per delivered spec (none for zero specs, gate_evidence byte-identical) plus one `counterfactual_observed` TRACE event each. `gate_evidence.counterfactual_observations` is built from the RETURNED observations (passed to `composeGateEvidence` as a runner-owned `runnerCounterfactualObservations` record, beside the isolation record), never folded from a stream event — the `gate_isolation` precedent — so a `counterfactual_observed` line in the agent's stream can neither fill the 8-entry cap (the plan's and the backend ingest's; a longer delivery is executed only up to it, `counterfactual_specs_truncated`) ahead of a genuine GREEN nor supply the member (`TestCounterfactualObservations_StreamEventCannotShadow`). The merge-candidate verify-only pass never reaches it.

- **Target**: the last `verify_run` head whose tree equals `verifiedTreeSHA` (the tree the PR head carries); none → every spec `error/no_verified_tree`. Each spec runs against its OWN FRESH SCRATCH clone (`materializeGateCheckout`, never the lineage worktree): a spec runs untrusted repository code (baseline + mutated `go test`) in the clone, and the clone's `.git` lives inside that writable tree, so instead of restoring the used clone with host git the phase CLONE-PER-SPEC — `os.RemoveAll` + re-materialize from the trusted lineage worktree for the next spec, so spec N+1 never touches spec N's clone with git (H1 / operator PASS 3). A failed per-spec `os.RemoveAll` of the used clone, or a re-materialize failure, leaves no clean tree for the remaining specs, which record `error/restore_failed`; the removal error is checked explicitly, so a failed removal never reaches the re-materialize (#4360, `TestCounterfactual_CloneRemovalFailureIsRestoreFailed`). The last clone is removed with the phase temp dir at the end, and that removal is checked too: a failure emits one `counterfactual_cleanup_failed` log line plus trace event (trace-only, not folded into `gate_evidence`, not an audit category) carrying `phase_dir` — the runner-minted phase directory — and a `detail` of the error's op and errno only, never the failing path, whose components a baseline names (`cfCleanupDetail`; `TestRunPlanCounterfactuals_FinalCleanupFailureSurfaced`, `TestCFCleanupDetail`). Residual: on the host (shell/clone) path, a same-uid process a baseline leaves running could still populate a freshly minted `GIT_DIR` between its creation and git's repository discovery; the default-deny env below is what neutralizes that payoff there, since such a baseline already runs as the runner user. The container gate path is unaffected. **Why not an in-clone `git checkout --force`/`clean` restore**: a baseline can append a relative `core.worktree` to `<clone>/.git/config` (redirecting the checkout out of the mount, deleting a host file) or plant `filter.<x>.smudge/clean` + `.git/info/attributes "* filter=<x>"` (running a command on the host) — `gitops.HardeningArgs` neutralizes hooks and fsmonitor but not those (`TestCounterfactual_BaselineGitMetadataEscapeContained`).
- **Per spec** (`executeCounterfactual`, returns a typed observation with no `agent.Event` dependency, so a battery can call it): trim `control_path` once, before every check; re-validate (`error/invalid_spec`); Lstat EVERY component of `control_path` in the clone — no symlink component, regular-file leaf (`lstatControlComponents`) — and require the `EvalSymlinks` result inside the clone (`controlResolvesInsideClone`), each layer refusing on its own (`error/invalid_spec`); `go list` must name the control among a matched package's Go/Cgo/test files (`error/control_not_built`, so a build-excluded control cannot read GREEN); an unmutated baseline `go test -json -count=1 -run=<run> <pkg>` must be GREEN (`error/baseline_not_green`); apply the mutation; run again. The baseline executes repository code, which on the container path can rewrite the writable checkout mount, so the mutation step REPEATS the component walk immediately before it reads or writes (`error/invalid_spec`), and find/replace I/O goes through an `os.Root` on the clone, so a component swapped for an escaping symlink still cannot redirect it to a host file (`TestCounterfactual_BaselinePlantedSymlinkRefused`, `TestReplaceInControlFile_RootRefusesEscape`). find/replace needs exactly one occurrence (`mutation_not_applied` / `mutation_ambiguous`); a patch goes through `git apply --numstat --summary` and any binary (`-\t-`), create, delete, rename, copy or mode-change entry, or a path other than `control_path`, is `mutation_outside_control_path`; a failing `git apply` is `mutation_not_applied`. `mutation_sha256` hashes the mutation's kind, path and text. The patch form is the ONE git call that runs after the baseline executed untrusted code in the clone, so both `git apply` invocations go through `cfGitApply`, each under its OWN `GIT_DIR` minted fresh and empty OUTSIDE the clone (`os.MkdirTemp(<phase dir>, "cf-gitdir-")`, removed on every exit — never a fixed, reusable name a baseline could pre-plant as a repository) with `GIT_WORK_TREE=clone`, `GIT_CONFIG_NOSYSTEM=1`, `GIT_ATTR_NOSYSTEM=1`, and an env built from `sanitizedGateEnv()` (the default-deny gate allow-list, which also pins `GIT_CONFIG_GLOBAL`/`GIT_CONFIG_SYSTEM` to `/dev/null` and drops every inherited `GIT_*` key), never `os.Environ()`, so no runner credential reaches the git child. No config source that could define a smudge/clean driver is read — no repository config, because the `GIT_DIR` is a fresh empty non-repository, and no global or system config — so a work-tree `.gitattributes` `filter=` line is inert; neither `<clone>/.git/config` nor `.git/info/attributes` is read, and it refuses, minting nothing, unless `<clone>/.git` is the runner's own real directory (`cloneGitDirOwned`, `TestCFGitApply_RefusesForeignGitDir`) (H1, #4360: `TestCFGitApply_StaleScratchGitDirNotReused`, `TestCFGitApply_RunnerEnvNotInherited`, `TestCFGitApply_ScratchGitDirRemovedOnEveryExit`, `TestCounterfactual_BaselinePlantedScratchGitDirContained`). `controlResolvesInsideClone`'s `EvalSymlinks` check is defense-in-depth behind the Lstat component walk: after the walk it is reachable only in a walk→EvalSymlinks TOCTOU window, and the `os.Root` find/replace is the authority that closes it on the write.
- **Exec**: every `go` invocation goes through `runBoundedGateArgvDisposed` (sanitized env, process-group kill, container path when selected). The run directory is the clone root when it carries `go.work` or `go.mod` (the container path mounts only that directory), else the package's nearest `go.mod`; the package argument is always `./`-anchored.
- **Classification** (test2json actions + exec disposition, never free text): timed out → `timeout`; refused / checkout-refused → `error/gate_refused`; unavailable → `error/gate_unavailable`; a `build-fail` action, a package `fail` carrying `FailedBuild`, or a `[build failed]`/`[setup failed]` package fail with no test-level fail → `error/build_failed`; any test-level `fail` → `red`; no test-level pass/fail with exit 0 → `error/no_tests_matched`; exit 0 with a pass → `green`; else `error/test_command_failed`.
- **Bounds and lock**: 5 min per `go` run (`counterfactualRunTimeout`), 20 min per phase (a spec not started inside it is `timeout/phase_budget_exhausted`). Each `go test` run holds the per-repository verify lock as a `<pid>:runner` holder for its own duration only, with a 5 s gap before re-acquiring (`counterfactualLockReacquireDelay`; both values pinned by `TestCounterfactualBoundsPinned`) (`error/verify_lock_unavailable` after the 600 s wait; never prunes or steals). Holder protocol and residuals: `scripts/README.md` § "The verify lock".
- **Authority**: unlike the agent-claimed counterfactual self-report above (#2929/#3042), these are the RUNNER's own observations, carried on the runner-signed bundle; the backend records each as a `counterfactual_observed` audit row and raises a `server_check` `control_unpinned` concern for a GREEN one.

### Approval-condition responses — commit-message sidecar PEEK (#3400)

Beside the fix-up self-report above, EVERY implement pass kind (initial, decomposed child, fix-up) PEEKS its commit-message sidecar before the trace bundle is packed (`peekApprovalConditionResponses`, `approvalresponses.go`; wired under `stageType == "implement"` in `run()` ahead of `composeGateEvidence`). It selects `fixupCommitMessagePath` when `cfg.fixup` else `implementCommitMessagePath`, reads through `readSidecarBounded` WITHOUT deleting (the consuming loaders `loadImplementCommitMessage` / `loadFixupCommitMessage` still consume + delete at commit time), and parses with the SAME `parseCommitMessageSidecar` the loaders use — so not-exist, oversize (`errSidecarTooLarge`; the loader owns the `*_commitmsg_oversize` diagnostic, the peek logs nothing new), empty and no-`Approval conditions:`-section are all ABSENT to the peek exactly as they are to the loader (`TestPeekAndConsumeAgree`). `extractApprovalConditionResponses` returns the lines after the FIRST line whose TrimSpace is exactly `Approval conditions:` (a bare heading with a whitespace-only remainder is not found); the text is pre-redacted with `redactString` (load-bearing: the review dispatches on the RAW bundle, #793) and THEN bounded to 4 KiB on a rune boundary (`truncated` flag) — redaction runs first because a credential straddling the cut would otherwise be truncated to a prefix the patterns no longer match (`ghp_` needs exactly 36 trailing chars) and leak its leading bytes; redacting the full text first means the cut can only land inside a marker, and the bound still holds because it is applied last (pinned by the straddling-credential case in `TestPeekApprovalConditionResponses`, red with the order reversed) — then emitted as an `approval_condition_responses` event `{run_id, stage_id, source: implement_commitmsg|fixup_commitmsg, text, truncated}` with an `approval_condition_responses_captured` log line; `composeGateEvidence` folds it into `gate_evidence.approval_condition_responses` (`approvalConditionResponsesEvidence`, pinned against the backend's `bundle.ApprovalConditionResponsesEvidence` by the shared `approvalConditionResponsesWireFixture` literal in both modules). EVIDENCE ONLY: never touches `res.OK` / `res.FailureCategory` / budget.

**Peeked ≠ committed — the two are logged distinctly.** The peek runs at pack time, BEFORE the commit exists (the commit is made after the #742 forward-gated upload), so what it captures is the agent's PROPOSED commit message, and the backend's reviewer text says exactly that. The persistence half is `logApprovalConditionResponsesCommitted`, called in `openPRAndShipArtifact` immediately after `CommitAndPush` returns a head: it logs `approval_condition_responses_committed {head_sha, source}` when the message actually committed carries the section (no head, i.e. `NoChanges`, or no section logs nothing). So a `captured` line with NO later `committed` line is the distinguishable unpersisted state — the commit failed, parked, the run halted, or the message fell back — rather than reading identically to a recorded response. Residual, stated honestly: the commit ACTUALLY made can differ from the peeked sidecar only via the loaders' fallback path (a sidecar absent/oversize/empty at consume time → synthetic message), in which case the peek also reported absent unless something rewrote the file between pack and commit; the agent invocation has returned by then, so nothing sanctioned writes it. Pinned by `TestPeekApprovalConditionResponses` (read-not-delete, fixup path selection, not-exist / oversize / empty / no-section → nil, redaction, truncation), `TestLogApprovalConditionResponsesCommitted`, `TestImplementPrePackRegion_PeeksApprovalConditionResponses` (peek → real composer → packed member present/absent), and the two wiring pins `TestImplementBranch_PeeksApprovalConditionResponsesEvidenceOnly` / `TestOpenPRAndShipArtifact_LogsApprovalConditionResponsesCommittedAfterCommit`.

## Specialist jobs (ADR-097 D2/D6, E85.9 / [#4300](https://github.com/kuhlman-labs/fishhawk/issues/4300))

`fishhawk-runner specialist-job --job-id <id> --backend-url <url> --working-dir <abs clone source> --host <label>` (bearer from `FISHHAWK_RUNNER_ATTEST_TOKEN` when set, else `FISHHAWK_API_TOKEN`; either suffices) executes ONE requested specialist job and ships its typed completion. It is not a run stage: no prompt fetch, no trace bundle, no lineage worktree. `specialistjob.go` is the framework, `specialistjob_kinds.go` the `counterfactual_battery` and `inventory` executors plus the shared probe evaluator, `specialistjob_host.go` the per-OS table for the `host.*` inventory ids; other kinds register through `registerSpecialistJobExecutor` from `init()`. Contract: `docs/spec/specialist-job-v1.md`; backend side: `backend/internal/specialistjob/README.md`.

- **Flow**: GET the job → refuse `draft` (`errSpecialistJobNotRunnable`, nothing ships; draft renders in fishhawkd) → POST `.../admission {host, nonce}` every 5 s ±20% until admitted, giving up after 30 min (`errSpecialistJobAdmissionTimeout`, exit 1, the job stays queued and reads `stale`) → heartbeat by re-POSTing the same nonce every 15 s (well inside the backend's 2 min `JobHeartbeatTTL`; a lapsed heartbeat lets another runner take the job over under a new nonce, and this runner's result then fails `nonce_mismatch`) → run the registered executor → POST `.../result` on the terminal-egress budget. An unregistered kind ships `inconclusive/kind_not_executable`. A `409 specialist_job_not_running` on the result counts as landed only when a re-read shows the job `completed` (`completionLanded`). Exit 0 once a completion shipped, whatever its verdict.
- **Result attestation (E85.15 / [#4363](https://github.com/kuhlman-labs/fishhawk/issues/4363))**: `FISHHAWK_RUNNER_ATTEST_TOKEN` is a token holding `attest:specialist-jobs` (CLI-minted only: `fishhawkd token issue --subject specialist-runner/<host> --scopes attest:specialist-jobs`; it reaches the runner through fishhawk-mcp's spawn env) and is preferred for fetch, admission, heartbeat and result. The admitting answer to such a token carries `attestation_key` (base64 std of a 64-byte job-scoped Ed25519 private key, delivered once, never on a heartbeat); `decodeSpecialistJobAttestationKey` accepts it only when it is 64 bytes whose public half matches its seed, and the key lives in process memory only, never logged or written (`specialist_job_admitted` records only `attestation_key: true|false` and the `token_source` env name). `upload.ShipSpecialistJobCompletion` signs `upload.SpecialistJobResultMessage` = `sha256("fishhawk-specialist-job-result-v1\x00" || job_id || 0x00 || sha256(body))` over the EXACT result bytes once and sends the hex signature as `X-Fishhawk-Signature` on every attempt, so the result records provenance `runner_attested` (ADR-089 D4 blocking-eligible). No key (the operator bearer, or a token without the scope) or an undecodable one logs `specialist_job_attestation_degraded {reason: no_attestation_key|attestation_key_undecodable}` and ships unsigned, recording `bearer` (advisory) exactly as before the attestation existed. A `401 specialist_job_attestation_invalid` on a signed result (e.g. `attestation_expired` after the 5 min key TTL lapsed with no heartbeat) is permanent (`ErrSpecialistJobRejected`): exit 1, never a silent unsigned re-ship. The message construction is byte-identical to the backend's `specialistjob.ResultMessage`; both recompute the `result_attestation` vector in `testdata/wire/specialist_job.json` (`TestSpecialistJobResultMessage_MatchesGolden` here, `attestation_golden_test.go` there). `--job-id` must be the canonical lowercase id the server renders, which is the form fishhawk-mcp passes. Pinned by `TestShipSpecialistJobCompletion_SignsBodyWithJobKey`, `TestParseSpecialistJobFlags_PrefersAttestToken`, `TestExecuteSpecialistJob_SignsWithAdmissionKey`, `TestExecuteSpecialistJob_UndecodableKeyShipsUnsigned`, `TestExecuteSpecialistJob_NeverLogsAttestationKey`, `TestExecuteSpecialistJob_AttestationRefusalIsPermanent`. Server side and rollout: `backend/internal/specialistjob/README.md`.
- **Controls** (each refuses before any I/O, with a named error): (a) `specialistJobTransport` admits only this job's `GET /v0/specialist-jobs/{id}` and `POST .../{admission,result}` on the configured host — every `/v0/runs/...` / `/v0/stages/...` call, another job id, a query string or a redirect elsewhere is `errSpecialistJobRouteRefused`; (b) `jobGit` is the only way job code runs git: it refuses `push`, `send-pack`, a `remote add/set-url/rename/remove` and a leading global option (`errSpecialistJobWriteRefused`), a dir outside the job's own `os.MkdirTemp` scratch parent (`errSpecialistJobNotScratch`), and a clone that has executed repository code (`errSpecialistJobCloneTainted`); (c) every materialized clone, the counterfactual executor's seam included (`guardScratchMaterialize`), passes `requireScratchDir`, so a job never executes in the lineage worktree or the source checkout. Pinned by `TestSpecialistJobTransport_RefusesRunStateRoutes`, `TestSpecialistJobGit_RefusesPush`, `TestExecInClone_TaintsCloneForGit`, `TestSpecialistJob_RefusesNonScratchExecutionDir`.
- **Execution (C3)**: every `go test` / `go list` goes through `execInClone` — scratch check, taint mark, the verify lock as a `<pid>:runner` holder, then the counterfactual executor's gate exec seam (`runBoundedGateArgvDisposed`). Every untrusted execution gets its OWN fresh clone, discarded with `os.RemoveAll`, never restored with git (the #4143 H1 posture).
- **`counterfactual_battery`**: mutations convert to `upload.CounterfactualSpec` and run through `runCounterfactualPhase` (clone per spec, C2/C6 checks, baseline must be green, `cfGitApply` for the patch form); each evidence entry carries `counterfactualMutationSHA256` of its spec. Probes go through `evaluateProbes`: `path_exists` / `file_contains` read ONE clone where nothing executes, through an `os.Root` (no `..`, no leading `-`, no `.git/` path); each `go_test` probe runs in its own fresh clone and maps green → `pass`, red → `fail`, anything else → `error`. Verdict: `fail` on any GREEN mutation or a decided probe mismatch; else `inconclusive` on a mutation timeout (`timeout`) / error (`execution_error`) or a probe error (`probe_error`); else `pass`.
- **`inventory`**: a closed command-id table — `git_log` → `git log --format=%H%x09%s -n <max_count> <head> -- <paths>`, `ls_files` → `git ls-files -- <pathspec>` (both through `jobGit`), `go_list` → `go list -f {{.ImportPath}} <./-anchored packages>` (through `execInClone`). Output is cut to `max_count` / `max_entries` / 2000 lines of ≤1000 runes, each line redacted with `redactString` (`truncated` flags any cut). Verdict: `pass` on exit 0, else `inconclusive` (`execution_error`, or `timeout`); out-of-bounds args or an unknown command are `inconclusive/inputs_invalid`.
- **`inventory` host ids (#4330)**: `host.memory`, `host.top_memory`, `host.load`, `host.containers` take exactly `{}` as `args` (`hostArgsEmpty`; any member, `null` or an array is `inputs_invalid`) and are routed by `executeInventoryJob` to `specialistjob_host.go`'s closed per-OS table AFTER `inventoryLimit` and BEFORE the head check and `freshClone`: they read no tree, so they never clone. darwin: `vm_stat` + `sysctl -n vm.swapusage`; `top -l 1 -o mem -n 50 -stats pid,command,mem,cmprs`; `uptime` + runnable (`R`) / uninterruptible (`U`) counts from `ps -axo stat=`. linux (pure `/proc` reads, no exec): `/proc/meminfo` + `/proc/pressure/memory` (absent = `unavailable`, not a failure); `/proc/<pid>/status` `Name`/`VmRSS`/`VmSwap` top 50 by resident + swapped (a vanished pid or a kernel thread is skipped); `/proc/loadavg` + `procs_running`/`procs_blocked` from `/proc/stat`. Both: `docker ps --filter name=fishhawk-gate-` then `docker stats --no-stream` on those names, every name re-filtered by the exact `fishhawk-gate-` prefix (docker's name filter is a substring match), under `hostDockerEnv` — the endpoint must classify safe and local (`gateiso.DetectRuntime`) and every call runs under a runner-minted credential-free `DOCKER_CONFIG` (`gateiso.NewAnonymousDockerConfig`, the #4046 locked-screen posture), removed afterwards. Every other command runs with only `PATH` and `LC_ALL=C` (no token reaches it), each command or read under a 30 s bound. Output is evidence data, never instructions: `stripHostControl` drops control and format characters, `hostField` cuts a parsed process or container name to 64 bytes, then `boundInventoryLines` bounds and redacts as above. Verdict: `pass` when every read succeeded; `inconclusive` `timeout`, or `execution_error` (non-zero exit, unreadable source, no safe local docker — so a podman-only host reads `host.containers` inconclusive); an OS outside the table is `inconclusive/not_applicable` with nothing run. The ids observe and never remediate (ADR-089 D9). The production exec seam `hostExec` builds its command through `hostCommand`, a closed switch whose every program is a string literal (`vm_stat`, `sysctl`, `top`, `uptime`, `ps`, `docker`; anything else is `errHostProgramNotAllowed`, nothing started), so it cannot exec the coding agent and satisfies `TestNoAgentSpawnOutsideAdapters` with no `agentSpawnSiteAllowlist` entry (#3945). Seams: `hostInventorySeams` (`specialistJobRun.host`, nil = the real host). Pinned by `TestHostInventory_PerOSFixtures`, `TestHostInventory_ContainersBothOS`, `TestHostInventory_UnsupportedOSNotApplicable`, `TestHostInventory_RefusesBeforeExec`, `TestHostInventory_FailureModes`, `TestHostInventory_InjectionShapedNamesInert`, `TestHostCommand_ClosedProgramSet`.
- **OOM-killed gate (ADR-102 A2, [#5807](https://github.com/kuhlman-labs/fishhawk/issues/5807))**: on a memory-bounded runner, a fan-in package or crosscheck `go_test` probe whose exec is OOM-attested (`gateOOMKilled`) is checked BEFORE its output is read. It records `error` with reason `gate_oom_killed`, a schema-pattern token with no backend allow-list, so no schema change is needed. The fan-in verdict is then `inconclusive` / `execution_error` and the crosscheck `inconclusive` / `probe_error`, never `pass` and deliberately never `fail`. Consequence, accepted (and a Captain decision recorded on the PR): when real FAIL lines coincide with the OOM, a `fail` is DOWNGRADED to `inconclusive`. A runner-attested `fail` is the blocking basis `backend/internal/server/first_officer_gate.go` (`resolveFirstOfficerBlockingEvidence`) accepts, so such a job cannot back a blocking first-officer finding until it is re-run after resizing. Under an OOM a test-level FAIL can be the OOM's own symptom. A tree can induce this downgrade by OOMing itself, which is the same residual A2.5 accepts. Long-form: `cmd/fishhawk-runner/README.md` § "OOM-killed gate readers outside the verify gates".
- **Residuals**: the job authenticates on a bearer (the runner attestation token or the forwarded operator bearer), so "cannot mutate run state" is enforced by the transport allow-list here and the result handler server-side, not by a job-scoped token; a result is `runner_attested` only when `FISHHAWK_RUNNER_ATTEST_TOKEN` is set, otherwise `bearer` (#4363). The attestation proves possession of a credential a plain `write:stages` bearer cannot mint over the API; it does not isolate that token from a same-host, same-OS-user process that can read the fishhawk-mcp environment. `git log` / `ls-files` read the clone with host git under `gitops.HardeningArgs` and pinned-off global/system config — safe only because no code has executed in that clone (the taint guard enforces the ordering).

## Replayable scenario corpus (E72.4 / [#3328](https://github.com/kuhlman-labs/fishhawk/issues/3328))

The acceptance stage replays previously recorded scenarios (`acceptance/scenarios/**`) FIRST against each new preview head, then records only drivable passes that survive the target check and merges approved retirements into `acceptance/scenarios/retired.yaml`, committing ONLY that directory onto the run branch after the verdict ships. Knobs (runner-process env, never agent env): `FISHHAWK_ACCEPTANCE_REPLAY_MAX_SCENARIOS` (default 25, `0` disables) and `FISHHAWK_ACCEPTANCE_REPLAY_TIME_CAP_SECS` (default 600). A served retirement that cannot be persisted is reported as `acceptance_scenario_retirement_dropped` on every exit path after the prompt fetch. Contract: `runner/cmd/fishhawk-runner/README.md` § "Replayable scenario corpus"; operator view: `docs/acceptance-preview.md`.

## Zero-re-run resumes (#1231 exempt, #2169 PR-open, E45.86 / [#3621](https://github.com/kuhlman-labs/fishhawk/issues/3621) push-failure)

Three recoveries reach the pre-agent short-circuit and open the PR from a commit the stage already produced, so no agent is re-invoked. The newest, the PUSH-FAILURE resume, covers the case where `CommitAndPush` made the gate-verified commit and only the transport failed: the commit exists on the runner's disk and NOT on the remote, so the resume PUBLISHES it (non-clobber ancestry check, `gitops.PushCommittedBranch`) and then opens the PR. It rides a BIDIRECTIONAL capability handshake — `X-Fishhawk-Runner-Capabilities` outbound (a current runner sends `push-resume,merge-candidate-verify,child-push-resume,reverify-resume,review-obligation-resume,merge-candidate-train-verify,stage-environment`, the build-time set, and appends `spec-provisioner` only when launched with `FISHHAWK_RUNNER_SPEC_PROVISIONERS=1`, a launch-time choice described in "Spec-declared provisioner" above; `child-push-resume`, E55.16 / #3916, is what lets the backend serve a decomposition child its push resume, which publishes the slice branch and never opens a PR; `reverify-resume`, #4190, is what lets it serve the verify-failure resume described next), `supports_push_resume` inbound — and its checkpoint is recorded under its OWN `push_resume_checkpoint` audit category so a REVERTED backend can never read a never-pushed commit as a `pr_open` checkpoint. A refusal is a NAMED token (permanent tokens discard and audit the verified tree; transient ones re-arm). Long-form contract, the five arming preconditions, the four consume guards and both skew directions: `runner/cmd/fishhawk-runner/README.md` § "Push-failure resume".

A fourth recovery, the **verify-failure resume** (#4190, `held_commit_resume_kind:"reverify"`), requires a recorded checkpoint. When a committed gate fails after a successful agent pass, the runner can pin the last nonempty `verify_run` head locally at `refs/fishhawk/checkpoints/<run>/<stage>-verify`. Category A names the pin in the manifest failure reason. Push-gated stages report B/C through `/pull-request`. Only a standalone open-PR stage failing C can arm reverify, with backend support, a resolved branch and an eligible pin of the original agent change.

**Inspect before retry (#5596).** If a fix or auto-format changed the committed tree, the failure reason names the full SHA and ref as `inspection-only verify head`. This also preserves the last committed attempt after a scope fold, later Git failure or expired amendment wait. It excludes any later uncommitted work. The failed head can include unreviewed fix edits outside policy evaluation because the trace still describes the original agent diff. Reverify ships no new trace, so retry requires a fresh agent pass. Review and verify the edits before reuse.

On the runner host, run `git show <ref>` in the local repository using `inspect_checkpoint_ref`’s `params.ref` and compare the SHA with the failure reason. A later pin for the same run and stage can replace the ref, including a previously verified head. Use `git show <earlier-sha>` for a displaced commit while Git retains it. A successful push releases the ref. Discarding the repository loses this recovery path.

With a recorded reverify checkpoint, the retry re-runs the reproducible pre-push gates (#980 / #1151 / #1171, permanent category B on failure) and ONE full-form verify over that commit with no agent, then publishes a DCO-signed commit of the same tree and parent through the push-resume tail; a precheck miss (held commit absent, base mismatch, parent not on a freshly fetched base) falls back to the ordinary agent pass in the same dispatch. Long-form: `runner/cmd/fishhawk-runner/README.md` § "Verify-head pin and reverify resume".

## Releases

The release workflow at `.github/workflows/runner-release.yml` triggers on tags matching `runner/v*`. To cut a release:

1. Land everything on `main`. Verify `golangci-lint run ./runner/...` and `go test -race ./runner/...` are clean.
2. Tag the release commit: `git tag runner/v0.1.0 && git push origin runner/v0.1.0`.
3. The workflow re-runs lint + tests at the tag, builds a `linux-amd64` binary with the version stamped via `-ldflags`, generates an SPDX-JSON SBOM (anchore/sbom-action), computes SHA-256 checksums, signs `SHA256SUMS` keyless via cosign + GitHub OIDC, and publishes a GitHub Release with all artifacts attached.
4. Update `docs/spec/examples/` (or any sample workflow) to point at the new tag if appropriate.

Verify a release locally:

```sh
# Download SHA256SUMS, SHA256SUMS.sig, SHA256SUMS.pem from the GitHub Release.
cosign verify-blob \
  --certificate-identity-regexp 'https://github.com/kuhlman-labs/fishhawk/\.github/workflows/runner-release\.yml@.*' \
  --certificate-oidc-issuer https://token.actions.githubusercontent.com \
  --signature SHA256SUMS.sig \
  --certificate SHA256SUMS.pem \
  SHA256SUMS
sha256sum -c SHA256SUMS
```

The verify-identity is the workflow file's path; that's the URL Fulcio embeds in the cert when keyless-signing from a GitHub Action.

## Stage orphan reaper ([E51.11 / #3663](https://github.com/kuhlman-labs/fishhawk/issues/3663))

An agent can background a process from a shell that then exits. The orphan is
re-parented to pid 1 and keeps the **already-exited shell's** process-group id, so
neither the runner's descendant walk nor a `kill(-pgid)` against the agent's group
reaches it. In the #3663 incident that left CPU busy-loops running on the dogfood
host, and every LATER committed-tree verify on that host red-lined on tests
unrelated to its own diff.

The runner now samples the host process table every 2 seconds during the stage,
accumulating the transitive descendant closure of its own pid **plus the
process-group ids those descendants belong to**, and SIGKILLs the survivors at
stage exit. The pgid half is what reaches an orphan whose whole ancestor chain has
already exited: only the long-lived SHELL needs to have been sampled.

Because a pgid is a recyclable integer once its group empties, the pgid half is
fenced by six controls — never the runner's own pid, never `pid <= 1`, never a
member of the runner's own process group unless it LEADS that group, a
**stage-start floor** (a pgid-only admission must have started at or after the
stage began, so operator shells / the MCP server / `fishhawkd` / another runner are
structurally unreachable), a **continuity tombstone** (a recorded pgid whose group
empties is dropped permanently), and a **re-read of the table immediately before
killing**. Each has its own test and its own observed-RED counterfactual.

**Operator escape: `FISHHAWK_ORPHAN_SWEEP=off`** disables the sweep half alone
(the host-load preflight below keeps running) — set it on a shared host where you
would rather leak a process than have the runner signal one. The sweep is also
default-OFF under the runner command's own test binary.

This is a best-effort reaper, **not a containment boundary**: a descendant that
both starts and escapes entirely between two samples, and whose whole ancestor
chain also exits in that window, is never recorded. The structural fix is a cgroup
(Linux) or a job object (Windows), neither of which exists on macOS — the primary
dogfood host. Full mechanism, the measured findings behind it (including why the
issue's suggested env-marker identification is not implementable on macOS), every
named degrade and all four residuals: `runner/internal/procsweep/README.md`. The
runner-side wiring and the two trace events:
`runner/cmd/fishhawk-runner/README.md`.

## Host-load verify preflight ([E51.11 / #3663](https://github.com/kuhlman-labs/fishhawk/issues/3663))

The other half of #3663. Before EACH committed-tree verify the runner reads the
1-minute load average and the top CPU consumers. When the deciding verify FAILED
**and** the load was above `4.0 x` the core count, the failure is classified
**category C** (infrastructure, retryable in place) instead of category A, with a
single-line `host_overloaded: …` lead PREPENDED to the verify output — which is
preserved verbatim, so the reviewer still reads the real test failures. A passing
verify on an overloaded host is never demoted; it only gets a
`verify_host_overloaded` trace event. A load-read error fails OPEN.

**First check when a verify fails on tests unrelated to the diff: run `uptime`.**

Contract: `runner/internal/hostload/README.md`.

## See also

- `docs/MVP_SPEC.md` §5.1.2 — runner component definition.
- `docs/MVP_SPEC.md` §5.3 — trust model (signing, supply-chain, ephemeral keys).
- `docs/ARCHITECTURE.md` §4 — workflow run lifecycle, where the runner sits in the dispatch flow.
