# Onboarding a repo to Fishhawk

This document covers the first-run preflight surfaced by `fishhawk doctor`. It
is the operator-facing companion to the E29.4 readiness endpoint
(`backend/internal/server/onboarding.go`) and the E29.5 doctor extension
(`cli/cmd/fishhawk/doctor_onboarding.go`).

## `fishhawk doctor`

`fishhawk doctor` runs a set of preflight rungs and prints, for each, one of
`ok` / `warn` / `fail` plus a remediation hint when the rung is not `ok`. The
command exits non-zero if any rung **fails**; warnings alone still exit 0.

```
fishhawk doctor [--repo owner/name] [--working-dir D] [--runner-binary P] [--spec-only]
                [--run-verify-command] [--skip-verify-command] [--verify-timeout D]
```

Beyond the local-loop rungs (Docker stack, backend reachability, token
acceptance, spec presence, runner binary, MCP registration, git remote/tree,
`gh` auth, version/schema drift) and the host-environment rungs (iCloud
checkout location, golangci-lint and Go toolchain pins, host load, orphaned
shells, local CA trust), `doctor` runs the **onboarding preflight**:
the per-repo prerequisites that make a repo *look* onboarded but wedge on the
first run.

### External repo vs. the fishhawk dev loop

`doctor` is run in two very different contexts, and several rungs only make
sense in one of them. In the **fishhawk dev loop** you are inside a checkout of
this repository, driving the local Docker stack; in an **external repo** you are
onboarding some other project to a running backend, typically over HTTP-MCP and
OAuth (`fho_` access tokens), with no local Fishhawk build at all. The rungs
below name which context they apply to:

- **token valid** accepts any credential class the backend accepts (`fhk_`
  operator, `fhm_` machine, `fho_` OAuth) — the backend, not a prefix table,
  decides validity — and *warns* rather than fails when no CLI credential is
  configured, because an MCP/OAuth-driven loop needs none. It names the
  subject the credential acts as and its credential kind, as the readiness
  endpoint reports them (#5227).
- **runner binary found** and **backend SHA drift** are dev-loop rungs: an
  external repo has no runner binary beside it and no commit that fishhawkd was
  built from, so they *warn* / *skip* rather than fail there.
- **MCP registered** matches an HTTP-transport registration (the primary
  external-repo path) as well as the stdio shim. An https loopback
  registration with no usable `NODE_EXTRA_CA_CERTS` warns (the local dev TLS
  front end only; see [local TLS](local-tls.md)).

The overriding invariant: a repo whose **GitHub App is not installed still
FAILS** (non-zero exit). Every relaxation below is scoped by a positive
server-side signal — never a blanket softening.

Over MCP, the guided walk through this same preflight is the
`fishhawk://onboarding-skill` resource (`fishhawk_doctor` → `fishhawk_init` →
`fishhawk_validate`, the pre-commit spec check, since #3579) —
the in-band counterpart to this CLI page, for a client whose agent holds no
operator memory. See `backend/internal/mcpserver/README.md`.

### Credential ladder and the token rung

The **token valid** rung resolves a bearer credential with the SAME ladder
`fishhawk run start` uses (`newClient`): an explicit `--token` / `$FISHHAWK_TOKEN`
wins; when empty, the stored credential minted by `fishhawk token login` (keyed
by backend URL) is used. Whatever it finds is probed against the backend — the
prefix is used only to LABEL the credential class in the rung detail, never to
admit or reject it. Branches:

- **no credential** in any tier → **warn** (`fishhawk token login`, or
  `--token` / `$FISHHAWK_TOKEN`; an MCP/OAuth loop needs none) — never a fail.
- credential the backend **accepts** (200 on `/v0/runs`) → **ok**, naming the
  source, the class, and the acting subject and credential kind, e.g.
  `accepted — operator token (fhk_) via $FISHHAWK_TOKEN; acts as github:alice (static)`.
- credential the backend **rejects** (401/403/other) AND the readiness endpoint
  did NOT answer an authoritative 200 → **fail**.
- credential rejected on `/v0/runs` BUT the readiness endpoint answered an
  authoritative 200 for the same credential → **warn**, never fail: an
  OAuth/cookie identity carries no explicit scope list and can legitimately 403
  on `/v0/runs` while being adequate per readiness. **token scope adequate**
  (server-side, below) remains the authority on scope.

**Source, subject and credential kind (#5227).** The source is `--token` when
the flag was set on the command line (even with the same value as the
environment), `$FISHHAWK_TOKEN` when the value came only from the environment,
or the stored login (`stored credential (fishhawk token login)`, or
`stored credential (refreshed at <token endpoint>)` after a refresh). The subject and credential kind come from the readiness
response's `scopes.subject` / `scopes.credential_kind` — the server's own view
of who the credential acts as and whether it is a `session`, `static`, `oauth`
(device flow), `oauth_as`, `mcp_run`, `unrecorded` or `unknown` credential.
Neither is a credential value. The subject is therefore known only when
readiness answers (a resolvable `--repo` or git origin); otherwise the detail
says `subject unknown: readiness did not answer (pass --repo)`; when readiness
answered without a subject (an anonymous caller, or a fishhawkd that predates
the fields) it says readiness reported no subject.
The **token scope adequate** verdict is about that same subject.

**`$FISHHAWK_API_TOKEN` shadow hint.** The CLI never reads `$FISHHAWK_API_TOKEN`,
but `fishhawk-mcp` reads it FIRST and then never consults the stored login. When
it is set in doctor's environment, the token rung adds a hint on every branch:
a `fishhawk-mcp` launched from this shell acts as that token, not as the stored
login, and `fishhawk_doctor`'s `credential` rung reports which credential the
MCP server uses. The hint reads presence only; no rung prints any token.

A successful readiness probe therefore **outranks** the local token rung — but
"successful" means HTTP 200 **and** a body that decoded into a readiness
verdict. A 200 whose body does not decode is NOT an answer, so a broken backend
response can never silently downgrade a genuine credential failure to a warning.

### MCP registration rung

**MCP registered** parses `claude mcp list` and recognises a Fishhawk MCP
registration in EITHER transport:

- the **stdio** shim (`fishhawk: /path/to/fishhawk-mcp-shim`), and
- the **HTTP** registration (`fishhawk-http: https://host/mcp (HTTP)`) — the
  transport this rung was extended to recognise.

A registration qualifies when its **name** is `fishhawk` or `fishhawk-*`, OR its
**target** is an http(s) URL whose host:port equals the configured
`--backend-url`'s and whose path ends in `/mcp` (a name-agnostic "points at this
backend" test). Both matchers are load-bearing: an HTTP registration on a
different port than `--backend-url` matches only by name; a non-`fishhawk` name
matches only by URL. On no match the rung **fails** with a transport-aware hint
that names the HTTP remedy first
(`claude mcp add --transport http fishhawk-http <backendURL>/mcp`) and the stdio
shim second. When the `claude` CLI is **absent or erroring**, the rung degrades
to **warn** ("cannot determine") — never a fail and never a false ok — because
the operator may drive from another MCP client entirely. A `claude mcp get`
fallback (probing BOTH the stdio and HTTP names) covers the corner where
`list` errors but `get` succeeds.

A `list` match on an HTTP or SSE registration whose URL is https on a loopback
host (`localhost`, `127.0.0.0/8`, `::1`) is also checked for client trust: when
`NODE_EXTRA_CA_CERTS` is unset or names no regular file, the rung downgrades
to **warn** with the same hint as the host-environment **local CA trust** rung.
The registration exists, but a `claude` launched from this environment fails
its MCP calls with `unable to verify the first certificate` — a missing CA,
not an auth fault. See [local TLS](local-tls.md) § "Second repository on the
same host". A `get`-fallback match has no parseable URL and is not CA-checked.

### Runner binary rung

**runner binary found** mirrors the resolution order the MCP dispatch path uses:
explicit `--runner-binary` > `$FISHHAWK_RUNNER_BIN` > a `fishhawk-runner`
**sibling of this CLI binary** > PATH > `<working-dir>/bin/fishhawk-runner`. The
sibling tier resolves next to *this CLI binary* as a **proxy for the serving
binary's sibling** the dispatch path actually resolves against — the doctor CLI
process is not the serving process, so a green from that tier proves a runner
sits beside the CLI, not beside the serving binary. When every tier misses the
rung **warns** rather than fails (naming the sibling-of-serving-binary case it
cannot observe), because a hard fail would be a false negative for an
MCP-driven dispatch whose runner sits beside the serving binary. The
`$FISHHAWK_RUNNER_BIN` / PATH remedy is still named for the local CLI loop.

### Backend SHA-drift rung

**backend SHA drift** compares fishhawkd's build SHA to the local HEAD. That
comparison is only meaningful inside the backend's own source checkout, so the
rung **skips outright** (ok, no remediation, before any HTTP call) when the
working dir is not one — detected structurally by a `backend/cmd/fishhawkd`
directory plus a root `go.work`. Comparing a backend build SHA to an unrelated
repo's HEAD is a category error that would warn forever and can never be
satisfied. Inside a real backend checkout the rung is unchanged (prefix
compare, `-dirty` strip, unknown-SHA ok, git-failure warn).

### `verify command` (E48.58 / #2485)

**Opt-in.** Under `--run-verify-command` this rung EXECUTES every distinct
`executor.verify.command` the spec configures, in a throwaway detached git
worktree at HEAD — the same shape the runner provisions for its committed-tree
verify gate. A fresh worktree materializes only **tracked** files, so a command
that depends on a gitignored build artifact, a downloaded toolchain, a generated
protobuf, or a `//go:embed`ed binary fails here in seconds rather than after an
implement pass has been paid for.

- **Execution is off by default.** Every other rung reads bytes or queries a
  service; this one runs a command string supplied by the checkout under
  inspection, so `doctor` on a repository you have just cloned and not yet read
  would otherwise be a code-execution primitive for whoever controls that
  repo's `.fishhawk/workflows.yaml`. Without the flag the rung is a **warn**
  that names it, so the gap #2485 is about stays visible on every run.
- A non-zero exit or a timeout is a **fail**, naming which command failed, its
  exit status, the throwaway worktree path, and a bounded tail of the output.
- An absent verify block, an unresolvable spec, an unavailable git worktree, an
  absent `--run-verify-command`, or `--skip-verify-command` is a **warn**, never
  a fail: the preset explicitly permits removing the verify block, and `fishhawk
  validate` / **workflow spec present** remain the authorities on a broken spec.
- `--verify-timeout` (default `5m`) caps how long *each* command may run; the
  spec's own `executor.verify.timeout` wins only when it is shorter, so a
  preset's `15m` gate cannot turn `doctor` into a quarter-hour command.
- `--skip-verify-command` is the opt-out and **wins over**
  `--run-verify-command`, so a shell alias or wrapper script that opts in can
  always be overridden on a single invocation.
- That child gets a **stripped environment**, the same default-deny allow-list
  the runner applies to the identical `sh -c <verifyCmd>` gate child (ADR-029 /
  #650 item 4): it sees `PATH`/`HOME`/locale/temp essentials and the Go
  toolchain vars (an explicit Go-name set plus `CGO_*`/`LC_*` — NOT a bare
  `GO*` prefix, which also admitted `GOOGLE_API_KEY` /
  `GOOGLE_APPLICATION_CREDENTIALS`, now dropped by a `GOOGLE_` deny prefix,
  #2504; URL userinfo is redacted out of `GOPROXY`-style values), and never
  your `FISHHAWK_API_TOKEN`, forge token, or agent API keys. Spec-supplied code
  plus network plus the invoking process's credentials is the shape the
  stripping exists to break.

### Host environment rungs

Five rungs check the **host** the local loop runs on rather than the repo or the
backend. Each names a cause of a red verify that the diff did not introduce. They
are dev-host advisories: each is **warn-only** (none ever fails the command), each
prints a `hint:` remedy, and each reports `ok` with a `skipped — ` detail where it
does not apply. `--spec-only` runs none of them.

- **checkout location** (macOS only) — warns when the checkout sits under
  `~/Documents` or `~/Desktop` with iCloud Desktop & Documents sync detected, or
  when iCloud artifacts are present anywhere: `* N` conflict copies beside their
  originals (checkout top level, the git common dir, its `objects/pack`, its
  `refs/`) or dataless (evicted) files. Remedy: hydrate the checkout
  (`find . -flags +dataless -type f -print0 | xargs -0 cat >/dev/null`), move it
  out of the synced folder (e.g. `~/Projects/<repo>`) and run
  `git worktree repair`, or turn the sync off; diff each `* N` copy against its
  original before deleting it.
- **golangci-lint pin** — warns when the local `golangci-lint version` differs
  from the CI pin (`deploy/gate-image/Dockerfile`'s `ARG GOLANGCI_LINT_VERSION`) or
  is missing from PATH. Doctor only warns. With coherent repository pins,
  `scripts/test lint` refuses the missing or mismatched tool before checking
  source files and reports `host_toolchain_mismatch` (exit 75). Install the
  pinned toolchain or run `scripts/test lint --in-gate-image`. An
  external repo without that Dockerfile has no pin site, so the rung is skipped;
  so is a pin that is not `vX.Y[.Z]`, which is never echoed into the remedy
  command (a freshly cloned checkout is untrusted input).
- **go toolchain pin** — warns when the Go that `go version` selects in the
  checkout differs in MAJOR.MINOR from the `go.work` (else `go.mod`) directive. A
  newer Go can red-line verify on clean main while CI stays green; remedy
  `go env -w GOTOOLCHAIN=go<version>` (the gate image's `GO_VERSION` when the repo
  has a version-shaped one, else the directive). An older Go: upgrade, or unset `GOTOOLCHAIN=local`.
- **host load** — warns when the 1-minute load average exceeds 4.0 x the core
  count (the runner's `host_overloaded` threshold), naming the top CPU consumers.
  A verify run then fails on timeouts in packages the diff never touched: stop the
  consumers and re-run `doctor` before dispatching.
- **orphaned shells** — warns on `sh`/`bash`/`zsh`/`dash`/`ksh` processes
  re-parented to pid 1 that are using at least 50% CPU and have run for at least
  5 minutes: they sit outside every run's process tree and starve later verifies.
  Remedy: confirm no live run owns them (`pgrep -fl 'fishhawk-runner --run-id'`),
  then `kill` them. This is a **macOS dev-host heuristic**: under a subreaper
  (`systemd --user`, tmux) orphans re-parent there and are missed, and inside a
  container (pid 1 = the entrypoint) long-running shells it started are reported.
  A `none` result is not proof that no orphan exists.

### `--spec-only`

`--spec-only` restricts `doctor` to the three environment-free rungs (the
`verify command` rung is excluded: it provisions a worktree and spawns a
subprocess, so it is neither environment-free nor byte-only) —
**workflow spec present** (schema validity), **charter document** and
**execution path configured** (every stage declares an executor) — and skips
every docker/backend/token/MCP/git/gh/host-environment/onboarding rung. The **charter document**
rung (#3718) resolves `charter.path` from `.fishhawk/work-management.yaml`
(tolerantly — falling back to `.fishhawk/charter.md`; `fishhawk validate` stays
the authority on config validity) and is `ok` only when the document exists, is
non-empty, and carries at least one rubric row in the `| **V1** | <line> |`
shape the grooming reader parses; a present-but-empty or rubric-less charter,
or a `charter.path` escaping the repository, FAILS; an absent charter WARNS,
because only backlog grooming requires one. It is the fresh-repo quick-validate
path: a repo whose sole Fishhawk artifact is a freshly-scaffolded
`.fishhawk/workflows.yaml` exits 0 (with the charter warning) with **no** local Fishhawk environment (no Docker, no backend, no token),
while a missing or schema-invalid spec still fails closed (exit non-zero). Run
it right after `fishhawk init` to confirm the scaffolded spec is valid to the
plan gate before wiring up the backend, token, and execution path.

### `--repo`

The onboarding rungs target a specific GitHub repo. Pass it as
`--repo owner/name`. When omitted, `doctor` auto-detects it from the working
dir's git `origin` remote (via the same parser `fishhawk run start` uses). If
the repo cannot be resolved (no `github.com` origin), the onboarding rungs
degrade to a single **warning** prompting for `--repo` — they do not fail the
whole command.

### Onboarding rungs

The rungs below are read from the readiness endpoint
(`GET /v0/onboarding/readiness?repo=owner/name`) — they are server-side-only
checks the CLI cannot perform locally. The endpoint is forge-family-aware
(E45.43 / #3348): for a GitLab project `repo` is the `namespace/project` path
(nested groups allowed, e.g. `group/subgroup/project`) and `forge=gitlab`
selects the family explicitly (otherwise the account registry decides,
defaulting to GitHub); there the **app installed** rung means the project is
resolvable with the deployment GitLab credential (no App installation
applies), and the `merge_gate` field is omitted entirely because branch
protection and rulesets are GitHub-only surfaces — so no merge-gate rung
exists on GitLab:

| Rung | Fails when | Remediation |
|---|---|---|
| **app installed** | the Fishhawk GitHub App is not installed on the target repo | install the App: `https://github.com/apps/fishhawk/installations/new` |
| **reviewer available: `<provider>`** (one per spec-declared reviewer) | the reviewer's backend is not wired on this deployment, OR the resolved model was authoritatively rejected against the deployment's model snapshot (#3578) | the adapter's missing-env hint (e.g. set `FISHHAWKD_ANTHROPIC_API_KEY`), or — for a rejected model — the did-you-mean naming a served model |
| **reviewer available: `<provider>`** (warn) | the resolved model is `unverifiable` (no live snapshot to check against) or `unpriced` (its family is unknown to the pricing table, so usage books at $0) (#3578) | the `model_hint` sentence; the detail is marked `(unverified)` / `(unpriced)`. A legacy backend serving neither field renders `ok` |
| **token scope adequate** | the caller token lacks a run-driving scope. The verdict is for the subject and credential kind the **token valid** rung names (`scopes.subject` / `scopes.credential_kind`, #5227) | reissue with the named missing scope(s) via `fishhawkd token issue --subject <login> --scopes …` |
| **workflow spec (committed) valid** | the spec on the repo's default branch fails to parse/validate (`source==fetched && !valid`); **warns** when the spec is unavailable (App not installed / no spec on the default branch) | run `fishhawk validate` for details |
| **work-item provider registered** (#3646) | the work-item provider this repo's `.fishhawk/work-management.yaml` conventions resolve to is **not registered** on the deployment — so campaigns, `fishhawk_file_issue` and the backlog-grooming loop all respond `501 provider_unimplemented`. **Warns** (never fails, never passes) when the conventions could not be resolved at all: that is read FAIL-CLOSED and is *not* evidence the provider is unregistered. Draws **no rung** against a fishhawkd that does not serve the key | configure the named provider's credentials on the fishhawkd deployment and **restart** it — a provider registers only when its client is configured at startup, so a credential set after boot changes nothing until the restart. The rung's `missing_hint` names the actual variables (`FISHHAWKD_GITHUB_APP_ID` + `FISHHAWKD_GITHUB_APP_PRIVATE_KEY_FILE`, `FISHHAWKD_GITLAB_BASE_URL` + `FISHHAWKD_GITLAB_TOKEN`, or the three `FISHHAWKD_JIRA_*`), or says no provider is wired at all |

One further rung is checked **client-side** against the discovered
`.fishhawk/workflows.yaml`:

| Rung | Fails when | Remediation |
|---|---|---|
| **execution path configured** | *any* stage in the **resolved** spec declares no executor (a spec that looks onboarded but wedges on the first unconfigured stage) | add an executor to each named stage (see `docs/spec/workflows-v0.md`) |

The execution-path rung reports `ok` **only** when *every* stage declares a
non-empty executor (`agent`, `human`, or a `delegate`). It checks the
**resolved** document (same-document reuse resolved first, #2340), so a
workflow-v2 stage that omits its own executor and inherits one from a
`defaults` block or an `extends` base counts as configured — the rung sees the
same document the validator does. A mixed workflow — some stages configured, at
least one not — **fails**, and the remediation names the unconfigured stage(s).
It warns (rather than fails) when no spec is found or the spec cannot be
resolved; the local-loop **workflow spec present** rung is the authority on a
hard-missing or schema-invalid spec.

### Degradation

The onboarding rungs never crash the doctor. A transport error, a non-200
response (401/403/5xx), or an unparseable body from the readiness endpoint
degrades to a single **warning** naming the failure, so a backend that does not
yet serve `/v0/onboarding/readiness` (or a token that is rejected) leaves the
rest of the preflight intact.

Only an authoritative readiness answer — HTTP 200 **with** a decodable body —
grants the readiness endpoint authority over the local token rung (the cascade
break above). A transport error, a non-200, or a malformed 200 body leaves the
token rung free to fail on a genuine credential rejection: the relaxation is
scoped to a positive server-side signal, never inferred from a status code
alone. A `403 repo_forbidden` (below) is one such non-200: it degrades to the
same single warning rather than crashing the doctor.

### Repo read-visibility gate (#1512)

Since #1512 (ADR-057 Amendment A2 / #2071), the readiness endpoint applies the
repo-scoped read-visibility gate the product already owns: a **non-admin cookie
session** that holds no forge `read` on the queried repo is denied `403
repo_forbidden` **before** any installation resolve or spec fetch, so verbatim
`spec.Error` text and installation state never reach that caller. That caller
class is the ONLY one the gate can deny — the three unfiltered classes below
(bearer/MCP tokens, workspace admins including admin cookie sessions, no-mirror
deployments) keep the exact pre-gate surface and never see the `403`. A `503
service_unavailable` is returned instead when the visibility mirror cannot be
resolved (a store / provider-resolution / role-resolution fault) — deliberately
distinct from the `403` permission-denied class, never a silent allow.

**Three identity classes are UNFILTERED and keep the exact pre-gate surface:**

1. **Bearer / MCP token identities** — `repoFilterFor` returns nil for any
   identity with `TokenID != ""`. *Rationale:* bearer identities are bounded by
   token ownership and scope, and a repo-permission mirror keyed on a human
   forge subject has nothing to say about them. This is what keeps `fishhawk
   doctor` and the `fishhawk_doctor` MCP tool working — they authenticate with a
   bearer token.
2. **Workspace admins** — `RoleAdmin` bypasses the filter, INCLUDING admin
   **cookie** sessions.
3. **Deployments with no repo-ACL mirror wired** — `Config.RepoVisibility ==
   nil` is `repoFilterFor`'s first early return, so the endpoint keeps its exact
   pre-change surface.

**Who CAN see the `403`:** a **non-admin** browser cookie session on a
mirror-wired deployment. (Not "a browser cookie session on a mirror-wired
deployment" — that would be overbroad and wrong, because an admin cookie session
bypasses filtering.)

The concern's **cookie-session half is CLOSED** by this gate. Its
**bearer-token half is deliberately closed** with the recorded #2071 rationale
above (bearer identities are bounded by token ownership and scope), not left as
an unexamined gap.

## `fishhawk init`

`fishhawk init` (E29.3, extended by E74.3 / #3718) is the primary onboarding
surface. It scaffolds a repo for Fishhawk in one command: it writes a
schema-valid `.fishhawk/workflows.yaml` from an autonomy preset, a charter
skeleton, the operator overlay and the work-management config; ensures the
managed agent-docs bridge (AGENTS.md + CLAUDE.md); registers the Fishhawk MCP
server with a detected agent CLI (or prints the exact command); prints the
next steps it cannot perform, local execution path first; and runs the
`doctor` preflight above as a closing step.

```
fishhawk init [--preset low|medium|high] [--shape app|config-only] \
              [--working-dir D] [--budget-usd N] [--single-reviewer] \
              [--human-gates ids] [--force] [--repo owner/name] \
              [--project-number N] [--project-owner login] \
              [--gitlab-project group/project] [--skip-mcp-register] \
              [--backend-url URL]
```

### What it does

1. **Resolves the repo root** by walking up from `--working-dir` to the
   directory containing `.git` (falling back to `--working-dir` when no `.git`
   is found), then targets `<root>/.fishhawk/workflows.yaml`.
2. **Writes the workflow spec** from the chosen `--preset` (default `medium`)
   and `--shape` (default `app`) plus optional structured deltas, reusing the
   E29.1 preset generator — which validates its own output and fails closed on
   a delta that would break schema validity:
   - `--shape config-only` selects the config- or docs-only base document (no
     test entrypoint): the implement stage omits `verify`, drops
     `tests_added_or_updated`, keeps `ci_green` and raises `max_files_changed`.
     Shape is chosen explicitly, never inferred from the working directory.
   - `--budget-usd N` overrides the `feature_change` weekly advisory cost
     ceiling (`budgets[0].limit_usd`).
   - `--single-reviewer` drops the second agent reviewer, leaving one per stage
     on every stage.
   - `--human-gates id,id` keeps the human gate only on the named stages; any
     stage with a gate whose id is not listed has it removed (omit the flag to
     leave every gate as authored).
   The generated spec is a **generic template**: it carries no
   fishhawk-repo-specific defaults. Its approval gates use the
   forge-neutral `approvals` block (`approvals: {count: 1, not: [author,
   agent]}`), so there is **no** `@your-github-handle` handle and **no**
   top-level `roles` map to fill in. One value is a placeholder you must
   replace before your first run:
   - the implement stage's `executor.verify.command: "make test"` → your
     repository's test command (run via `sh -c` after the agent exits), or
     remove the whole `verify` block if your project has no test entrypoint.
     It runs in a **fresh worktree**, so gitignored build artifacts and
     downloaded dependencies will not be present — a command that needs
     `node_modules/`, a downloaded toolchain, or a generated file must fetch or
     build it itself. `fishhawk doctor --run-verify-command` proves this by
     executing the command in a throwaway worktree before any run is started;
     plain `doctor` only warns, because execution is opt-in (see the
     `verify command` rung above).

   The placeholder is schema-valid as shipped, so `fishhawk doctor
   --spec-only` passes on the freshly-scaffolded spec before you customize
   it. See `docs/spec/workflow-preset.md` for the placeholder table and
   `docs/spec/workflow-v1.md` for the `approvals` predicate.
3. **Ensures the agent-docs bridge** via the E29.2 `bridge` package: the
   Fishhawk managed block in AGENTS.md and the `@AGENTS.md` import in CLAUDE.md.
   Both are idempotent and preserve content outside the managed markers, and
   `init` reports each file's per-file status (created / updated / unchanged).
4. **Writes the governance documents** via `cli/internal/scaffold`, each only
   when absent, reported `created` or `skipped-existing` per file:
   - `.fishhawk/charter.md` — a **skeleton**: the section structure the
     content contract requires (north star, current phase + themes + what the
     phase does not require, non-goals) and a prioritization rubric of stable
     ids `V1`–`V5`, `R1`–`R5`, `U1`–`U4`, `S1`–`S5`, every body a
     `<!-- fill me in -->` marker. The charter is **human-authored**: `init`
     writes no direction text, and never rewrites an existing charter — not
     even under `--force`.
   - `.fishhawk/operator.yaml` — the thin operator overlay: `spec_version`,
     `knob_presets.autonomy` (from `--preset`), fill-me-in `conventions`, and
     the `work_management` pointer. No procedure field.
   - `.fishhawk/work-management.yaml` — a complete config (a repo-level file
     REPLACES the shipped default rather than merging with it) carrying the
     provider connection, the mandatory `required_fields` trio, states,
     transitions, the feature/bug/chore/adr types, and the `charter:` block
     backlog grooming requires. The provider is derived from `git remote
     get-url origin`: a github.com origin selects `github_projects` with its
     owner (`--project-owner` overrides it); a GitLab-host origin, or
     `--gitlab-project`, selects `gitlab`; an absent or unrecognised origin
     degrades to `github_projects` with the owner as a fill-me-in marker and
     says so. `init` cannot know a GitHub Project number, so without
     `--project-number` the `project:` block is written **commented** with a
     required-fill marker and `init` names the missing field — grooming and
     filing fail closed until it is filled, rather than pointing at an
     unrelated board.
5. **Registers the MCP server** over the HTTP transport at `<backend-url>/mcp`
   (`--backend-url`, default `$FISHHAWK_BACKEND_URL` then
   `http://localhost:8080`, like every other command). With Claude Code
   detected and fishhawk not yet registered it runs `claude mcp add --transport
   http fishhawk-http <url>/mcp` (only from the repo root: Claude Code's default
   scope is keyed to the current directory, so from anywhere else `init` prints
   `cd <root> && …` and neither adds nor claims a registration status — a list
   read elsewhere describes that directory, not this repository); an existing
   registration at the root is left alone; a failed add is a warning, never a
   failure. With only Codex detected
   it prints `codex mcp add fishhawk-http --url <url>/mcp`; with neither, or
   under `--skip-mcp-register`, it prints the Claude Code command. Every branch
   prints the exact command.
6. **Prints the next steps**, local execution path first: fill in the charter
   (and any missing `project.*` field), run `fishhawkd` locally, issue an
   operator token, install the GitHub App (GitHub targets), then drive a run
   with `fishhawk run start --runner-kind local` + `fishhawk runner start` —
   with the GitHub Actions path (`.github/workflows/fishhawk.yml`,
   `vars.FISHHAWK_BACKEND_URL`, the reviewer API-key secrets) as the labelled
   alternative. That path is not usable yet: a GitHub Actions runner gets no
   signing key from the backend, with or without OIDC verification configured.
7. **Runs the `doctor` preflight** so `init` finishes by telling the operator
   exactly which first-run rungs still need attention.

### Non-destructive and idempotent

Every write is idempotent. An existing `.fishhawk/workflows.yaml` is reported
`skipped-existing (pass --force to regenerate from --preset/--shape)` and left
untouched, and `init` continues and exits 0 (before #3718 it exited non-zero
here). `--force` regenerates the spec and nothing else. The charter, operator
overlay and work-management config are written only when absent — the writer
has no force parameter at all, so no flag can overwrite a charter.

The bridge files are always merged idempotently (managed block / import line
only), so re-running `init` on an already-scaffolded tree reports every file
skipped or unchanged and changes no bytes.

### Guides, does not perform

`init` writes files in the working tree and, when Claude Code is detected, adds
the local MCP registration. It does **not** start the backend, install the App,
mint a token, or push the execution-path workflow — those cross an external
boundary and are the operator's to complete. The closing `doctor` run and the
printed checklist name each one. A `doctor` failure does not fail `init`: the
scaffold succeeded, so `init` reports the doctor issues and still exits 0.

## OAuth-based MCP onboarding (ADR-076 slice 3, #2391)

Connecting a spec-compliant MCP client to fishhawkd's `/mcp` surface is the
PRIMARY onboarding path (#2262): the client discovers where to authenticate
rather than being hand-fed a token. It walks RFC 9728 / RFC 8414 discovery:

1. **Unauthenticated `POST /mcp`** → `401` with a `WWW-Authenticate: Bearer`
   challenge carrying `resource_metadata="<PRM URL>"` (RFC 6750 §3 / RFC 9728
   §5.1).
2. **`GET` the PRM URL** (`/.well-known/oauth-protected-resource/<resource
   path>`) → the protected-resource metadata, whose `authorization_servers[0]`
   names the authorization server.
3. **`GET /.well-known/oauth-authorization-server`** → the RFC 8414 AS metadata
   (`authorization_endpoint`, `token_endpoint`, `code_challenge_methods_
   supported: ["S256"]`, …).
4. **Authorize** (`GET /v0/oauth/authorize`, authorization-code + PKCE) →
   consent → an authorization code. The signed-in user needs the `admin` role in
   their workspace.
5. **Token** (`POST /v0/oauth/token`) → an audience-bound `fho_` access token.
   Exchange and refresh check that role again
   ([who can create credentials](deploy/self-hosted.md#who-can-create-credentials)).
6. **Authenticated `POST /mcp`** with `Authorization: Bearer fho_…` → the tool
   surface.

This loop is served only when the OAuth AS is ENABLED (`--oauth-issuer` set,
plus a wired store and CIMD fetcher). A DISABLED or MISCONFIGURED AS answers the
discovery routes `503 oauth_as_unconfigured`, and the `/mcp` `401` degrades to
the realm-only challenge — the client then falls back to an operator-issued
`fhk_` bearer, which `/mcp` accepts only on a direct request from the server's
own machine.

### Bind address vs. the loopback lift

`FISHHAWKD_ADDR` MUST be a loopback address (e.g. `127.0.0.1:8080`) while the
lift condition is unmet — i.e. whenever no `--oauth-issuer` is configured. With
no OAuth AS, `/mcp` is bearer-only and loopback-only per ADR-033, so a
non-loopback bind answers `403 mcp_route_loopback_only`.

The bind MAY be non-loopback ONLY when the OAuth AS is enabled: enabling it lifts
the loopback refusal into authenticated-only mode, where `/mcp` accepts ONLY an
audience-validated `fho_` identity and a bare `fhk_`/`fhm_` token is refused
off-host. Network exposure and auth tightening land together — you do not get one
without the other. `--oauth-require-loopback` (default off) forces BOTH the AS and
`/mcp` back to loopback-only even with an issuer configured.

A request that reaches `/mcp` through a proxy needs OAuth too, also when the
server listens only on a loopback address (ADR-189 D7).
