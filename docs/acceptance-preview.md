# Acceptance preview provisioning — hook contract

Build-system-agnostic reference for the acceptance-stage preview provisioning hooks (E31.18 / #1569, E36.2 / #1640, named provisioners #3796, spec-declared provisioners ADR-160 / #5990). This repository registers its own `scripts/dev preview` / `scripts/dev preview-down` as one named provisioner; this document specifies the contract independent of any build system, so an operator running a non-fishhawk stack can provision a verifiable preview instance.

Scope: each acceptance stage takes its hook commands from exactly one source (§ Named provisioners has the resolution table). Since ADR-160 (D1, D2) the workflow spec may declare the commands themselves: `target.provision` carries the provision and teardown **argv**, pinned with the run's spec and executed by the runner that runs the stage (§ Spec-declared provisioner). That reverses #1953's rule that hook command text is never declared in the spec, never repository-committed and never agent-editable. Execution needs consent from both fishhawkd and the runner (§ Trust). The older sources keep working and are **deprecated** (ADR-160 D4): a provisioner **name**, `target: {provisioner: <name>|none}` (ADR-086 decision 4), resolved against commands registered in the runner-process environment, and the undeclared legacy pair. Schema and validation: `docs/spec/workflow-v2.md` § "Acceptance target (target)". The runner-internal narrative lives in `runner/README.md` ("Acceptance target-identity gate + preview provisioning") and `docs/ARCHITECTURE.md` §7/§10; this file is the external-operator contract.

## Why the gate exists

The acceptance stage validates a **running instance** at the first spec-declared `egress.target_hosts` entry. Without provisioning, that is whatever build happens to answer there — typically the orchestrating deployment on current `main`, not the run's merge candidate. Before the acceptance agent spawns, the runner provisions the preview (optional), waits for it to become ready, and verifies its build identity against the merge-candidate head SHA. Stale and unreachable targets fail before spawn. A spec-declared provisioner also requires verifiable identity. Other sources allow admission with a warning when the build cannot be identified.

## Spec-declared provisioner (`target.provision`, ADR-160 / #5990)

The acceptance stage declares the argv in the workflow spec:

```yaml
- id: acceptance
  type: acceptance
  egress:
    target_hosts: [localhost:8090]   # exactly one host for a provision stage
  target:
    provision:
      argv: ["./scripts/preview", "up"]          # exec'd directly, no shell
      teardown_argv: ["./scripts/preview", "down"]
      timeout_secs: 900          # optional; default 300; also bounds teardown
      ready_timeout_secs: 120    # optional; default 60
```

```sh
# runner launch configuration, never a checkout .env
FISHHAWK_RUNNER_SPEC_PROVISIONERS=1
```

fishhawkd serves the block to the runner as `acceptance_provision`, with the run's recorded repository as `repo`, only when the repository is entitled and the runner advertises the `spec-provisioner` capability (§ Trust). The runner then:

1. **Refuses when its supply switch is off.** `FISHHAWK_RUNNER_SPEC_PROVISIONERS` enables spec-declared provisioners only at the exact value `1`; unset, `0`, `true` or a padded ` 1` leave them off. With it off the stage fails **pre-spawn**, category C, reason `spec_provisioner_capability_missing` (the server's code for the same fact), naming `FISHHAWK_RUNNER_SPEC_PROVISIONERS=1` as the remedy. This runs before every other gate branch, the no-hosts skip included, and does not rely on the server having refused first.
2. **Checks the checkout.** The dispatch `working_dir` must be a git work tree whose `origin` remote names the run's repository path (`owner/name`, case-folded; the host, any userinfo and one trailing `.git` are ignored; a local-path or `file://` origin never matches). The comparison uses the origin URL as written in the checkout's own `.git/config`: the two git probes run with ambient `GIT_DIR` / `GIT_WORK_TREE` / `GIT_CONFIG*` variables removed and the global and system git config pinned to `/dev/null`, so no host-wide `url.<base>.insteadOf` rewrite applies. A runner dispatched with no `working_dir` (a CI runner, ADR-160 D6), a missing directory, a non-checkout, no `origin`, or a different repository fails **pre-spawn**, category C, reason `acceptance_provisioner_checkout_mismatch`, before either hook runs. The detail names the expected repository and at most the parsed origin path, never the remote URL.
3. **Runs the argv directly** in that checkout (§ The two hooks). An absolute `argv[0]` runs as given, one containing `/` resolves against the checkout, and a bare name resolves through the runner process's `PATH`.
4. **Requires a verifiable target.** An unverifiable probe fails **pre-spawn**, category C, reason `acceptance_target_unverifiable` (ADR-160 D2 item 5): a repository that declares its own provisioner serves `git_sha` on `/healthz`. The provisioned target is torn down. A named or `none` stage keeps warn-and-proceed.

- **One source, no fallback.** `target.provision` is the stage's only command source. The runner never reads the named registry or the legacy pair for it, and no refusal or failure falls back to them. Set host-family variables are logged `acceptance_provisioner_legacy_ignored` by name, never by value.
- **Argv is never logged by the runner.** `acceptance_provisioner_resolved` carries `source: "spec_argv"` and an empty `provisioner`. A hook that cannot start (missing, not executable, not on `PATH`) is reported without its path. **Residual:** a hook that starts and then fails has its own output tail recorded, which may echo its argv or files it read. Never put a secret in argv; reach it through environment indirection.

### Rollout and local dispatch (#5991)

1. Upgrade fishhawkd first. Include the run repository's `owner/name` in
   `FISHHAWKD_ACCEPTANCE_SPEC_PROVISIONER_REPOS`.
2. Upgrade MCP and every runner that can serve this repository. Set
   `FISHHAWK_RUNNER_SPEC_PROVISIONERS=1` in each launcher's environment.
   The switch alone cannot establish binary compatibility. The stdio shim
   never sources it or the legacy preview variables from a checkout `.env`.
3. Check `fishhawk_doctor` on operator stdio. Its `acceptance_provisioning`
   sibling shows `interactive` supply from this process and `dispatcher`
   supply from the latest usable local tick. An older writer yields
   `unknown`. The entitlement entry is setup guidance only. Nested paths
   report `owner_name_required` because the server list accepts `owner/name`.
4. Only then declare `target.provision`. Keep both deprecated families
   available until pinned runs drain. The shim still sources missing named
   registrations, with explicit launcher values taking precedence. To roll
   back, pause launches and drain or hold runs pinned to the new block first.

The three interactive launchers and the host dispatcher allow server
settlement before checking provisioning. Existing directory guards still
apply. If a runner is needed, a nonempty stage entitlement selects
`spec_argv` before any host hook. MCP checks launch supply, server entitlement,
then the first host and expected head when admission requests a target,
then the explicit or bound Git checkout against the run repository. With
no declared host, admission normally requests no target and the runner
reports the missing host. The runner receives the checked directory and
performs provisioning and identity verification. Interactive slot waiters
recheck supply, the same stage's declaration and entitlement, the original
target facts and the checkout before launch.

**First-read limitation ([#6648](https://github.com/kuhlman-labs/fishhawk/issues/6648)).**
A server projection failure can omit both acceptance fields. When the
selected row lacks a verdict, MCP refreshes that stage ID once before
admission. A verdict on that read or an admission-error reread governs
preflight. If none reaches the launcher, including a failed refresh or a
verdict seen only by a sibling guard, MCP can still give legacy advice,
probe or launch without spec preflight. The signed prompt enforces both
consents and the runner rechecks the checkout. Neither falls back to a
legacy hook for a known spec declaration.

## Trust (ADR-160 D2, D3)

A run's spec can come from a caller-supplied inline spec, a working-tree checkout or the forge. What it can make the runner host execute depends on the declaration:

- **`target.provision`: the spec supplies the command.** The runner executes only argv the backend serves from the run's pinned spec (`runs.workflow_spec`): neither the candidate tree nor the runner environment can supply or change it, and no stage agent can change its own run's pinned spec. Pinning does not establish authorship or approval: an inline or checkout spec carries whatever the run's creator pinned, possibly agent-authored. So execution needs **two consents**, and each refuses on its own:
  - **Entitlement (fishhawkd).** `FISHHAWKD_ACCEPTANCE_SPEC_PROVISIONER_REPOS` lists the repositories, matched case-folded against the run record's repository, never against spec text or runner input. Unset entitles none. A stage of an unlisted repository fails `acceptance_provisioner_not_enabled`.
  - **Supply (runner).** `FISHHAWK_RUNNER_SPEC_PROVISIONERS=1` in the runner's launch configuration. Only then does the runner advertise `spec-provisioner`; without it fishhawkd refuses the prompt (`409 spec_provisioner_capability_missing`) and the runner refuses a served block itself.
- **The checkout check is a misbinding detector, not authentication.** It confirms the dispatch checkout's `origin` names the run's repository, so a runner bound to the wrong checkout fails closed. The remote configuration and the scripts are both mutable, and the check says nothing about the checkout's contents; the two consents cover that risk.
- **The hook is trusted host code.** The credential-stripped environment removes inherited secret variables and the timeout bounds execution, but there is no filesystem or network isolation: a hook, and the preview it starts, can read what the runner's OS user can read (the checkout's `.env`, credentials under `HOME`) and reach the host network and local services. ADR-050's egress containment applies to the acceptance agent, not to the hook or the preview. Invoking `docker compose` contains nothing by itself; the container configuration decides what of the host the preview reaches.
- **Residuals.** On a host where fishhawkd and the runner share an OS user the two consents are not independent: code that can edit fishhawkd's launch configuration can entitle a repository at the next restart. Name-keyed entitlement follows the `owner/name`, so a repository later created under that name inherits it. A failing hook's output tail may echo its argv.
- **A name: the host supplies the command.** The spec can only choose among the provisioners the host operator registered, choose `none`, or name an unregistered provisioner (which fails closed). On a shared host any run can select any registered provisioner, and per-repository scoping of the registry is not implemented; a host's `dev_preview` means one command for every repository it serves, one reason the registry is deprecated.

## Named provisioners (ADR-086 decision 4 / #3796)

The acceptance stage names its provisioner in the workflow spec; the runner host registers the commands under that name:

```yaml
- id: acceptance
  type: acceptance
  target:
    provisioner: dev_preview   # or `none` for an externally managed target
```

```sh
# runner host env — never committed
FISHHAWK_ACCEPTANCE_PROVISIONER_DEV_PREVIEW_CMD="scripts/dev preview"
FISHHAWK_ACCEPTANCE_PROVISIONER_DEV_PREVIEW_TEARDOWN_CMD="scripts/dev preview-down"
```

The backend serves the declared name to the runner as `acceptance_provisioner` on the acceptance stage's prompt response (and to the MCP side on the stage read). The runner resolves a stage's provisioning like this (ADR-160 D4):

| Declared `target` | Provision / teardown commands | Logged `source` |
|---|---|---|
| `provision: {argv, …}` | the served `argv` / `teardown_argv` from the run's pinned spec, exec'd directly; both host families are ignored (§ Spec-declared provisioner) | `spec_argv` |
| `provisioner: <name>`, e.g. `dev_preview` (**deprecated**) | `FISHHAWK_ACCEPTANCE_PROVISIONER_<NAME>_CMD` / `_TEARDOWN_CMD`, with `NAME` uppercased (`dev_preview` → `DEV_PREVIEW`); budgets from `_TIMEOUT_SECS` / `_READY_TIMEOUT_SECS` | `spec` |
| `provisioner: none` | none: nothing is provisioned, and the identity gate still probes the target | `none` |
| absent (**deprecated** legacy pair) | the legacy `FISHHAWK_ACCEPTANCE_PREVIEW_CMD` / `_TEARDOWN_CMD` pair, exactly as before #3796 | `legacy_env` when `FISHHAWK_ACCEPTANCE_PREVIEW_CMD` is set, else `unconfigured` |

- **Deprecated, not removed.** A resolution through `spec` or `legacy_env` on a runner dispatched with a `working_dir` logs `acceptance_provisioner_deprecated_source`, naming `target.provision` as the replacement and, when the runner's supply switch is off, `FISHHAWK_RUNNER_SPEC_PROVISIONERS=1` as its precondition. A CI runner (no `working_dir`) logs nothing: the named registry stays its supported source. Both families keep working; an operator may unset a host's legacy pair once every repository it serves has migrated and the runs that depend on it have drained.

- **Name shape.** A name matches `^[a-z][a-z0-9_]{0,31}$` and must not end in `_teardown` or `_ready`: `x_teardown`'s `_CMD` would be `x`'s `_TEARDOWN_CMD`, and `x_ready`'s `_TIMEOUT_SECS` would be `x`'s `_READY_TIMEOUT_SECS`. The schema and both validators reject such a name; the runner re-checks it and reads no registry variable for it.
- **Unregistered fails closed.** A declared name whose `_CMD` is unset on the runner host (or a malformed name) fails the stage **pre-spawn**, category C, reason `acceptance_provisioner_unregistered`; the detail names the exact missing variable. The legacy pair is never used as a fallback.
- **A declaration takes precedence.** A declared name or `none` ignores the legacy `FISHHAWK_ACCEPTANCE_PREVIEW_CMD` / `_TEARDOWN_CMD`, and logs `acceptance_provisioner_legacy_ignored` naming the shadowed variables (never their values). Keeping the legacy pair set beside a declaration is therefore safe.
- **Runs admitted before the declaration.** Run specs are pinned at run creation, so a run admitted before its workflow declared `target` has none in its pinned spec. It resolves through the legacy pair for its whole life; keep that pair set on the runner host until those runs finish. This repository's `scripts/dev` defaults that pair (and the `dev_preview` registration) in its host dispatcher's environment when `.env` leaves them unset, so pre-declaration runs drain with no `.env` step; retire that default once they have. The interactive MCP process's environment is separate, and gets no default: under `fishhawk-mcp-shim`, setting `FISHHAWK_ACCEPTANCE_PROVISIONER_DEV_PREVIEW_CMD` and `_TEARDOWN_CMD` in the checkout `.env` covers the interactive session, because the shim sources that family into `fishhawk-mcp` at each child spawn ([#5885](https://github.com/kuhlman-labs/fishhawk/issues/5885)); without the shim, register them in the `fishhawk-mcp` registration env (`claude mcp add ... -e`, then `/mcp`). Do one or the other before the `target` declaration merges, or an interactive acceptance dispatch refuses `acceptance_provisioner_unregistered`.
- **`none` and identity.** `none` skips provisioning only. The verdict is bound to the expected head only when the target exposes `git_sha` on `/healthz`: a stale or unreachable target still fails pre-spawn, but an **unverifiable** probe (no build identifier) warns and proceeds, as it always has. A declared `none` also overrides the host's legacy command: the legacy pair is not run.
- **The resolution is logged, never the command.** `acceptance_provisioner_resolved` carries the provisioner name and `source` (`spec_argv` | `spec` | `legacy_env` | `none` | `unconfigured`) and no command text or argv, including when the hook it resolved later fails.
- **Residual: a failing hook's own output.** When a registered hook exits non-zero or times out, the `runner_failed` detail (`acceptance_preview_provision_failed`) or the `acceptance_preview_teardown_failed` record carries a bounded tail of that hook's own stdout/stderr, which may echo its command (a shell's "command not found", `set -x`). So never put a secret inline in a registered command: reach it through env indirection (the hook reads a variable the runner host sets), and remember the hook env is credential-stripped (below).
- **Trust.** Under a name or `none` the spec cannot supply a command; it chooses among what the host operator registered (§ Trust).

The registry variables are runner-process config like the legacy pair: they never reach the acceptance agent (acceptenv's default-deny allow-list drops them by omission).

## The two hooks

Both hooks run in the operator's dispatch `working_dir`, the checkout the run was dispatched from (e.g. the one carrying the untracked `.env`). How they are started depends on the source:

- **Host commands** (a named provisioner or the legacy pair) run via `sh -c`, falling back to the runner's current working directory when no `working_dir` was dispatched. Anchoring to the dispatch checkout means a **relative** provision command (this repository registers `scripts/dev preview`) resolves the operator's checkout even when the driving session launched from a git worktree, rather than the runner-inherited process cwd (#1746).
- **A spec-declared `argv` / `teardown_argv`** is exec'd directly: no `sh -c`, no word splitting, globbing or `$(…)` expansion, no templating. A repository that wants a shell writes `["sh", "-c", "…"]` itself. It runs only in a `working_dir` that passed the checkout check (§ Spec-declared provisioner), made absolute once, and never in the runner's cwd. `argv[0]` resolves against that same absolute directory when it contains `/`, stays as given when absolute, and resolves through the runner process's `PATH` when it is a bare name.

| Hook (spec / named / legacy) | Role | When it runs |
|---|---|---|
| `target.provision.argv` / `FISHHAWK_ACCEPTANCE_PROVISIONER_<NAME>_CMD` / `FISHHAWK_ACCEPTANCE_PREVIEW_CMD` | **provision** — build and serve the merge candidate | once, before the identity gate |
| `target.provision.teardown_argv` / `FISHHAWK_ACCEPTANCE_PROVISIONER_<NAME>_TEARDOWN_CMD` / `FISHHAWK_ACCEPTANCE_PREVIEW_TEARDOWN_CMD` | **teardown** — stop and remove the preview instance | synchronously **after the target watch stops, before trace or verdict delivery**; deferred as the fallback on every other post-provision return (#4308) |

Which hook of each row applies is decided by the stage's declaration (§ Named provisioners); everything below holds for all three sources, because the shell and argv paths share one hook body.

After the final agent attempt and any final target check, the runner runs the teardown hook **synchronously before the first terminal egress** (the trace upload, the transcript and the verdict ship) — and logs `acceptance_preview_released` with its `outcome` ([#4308](https://github.com/kuhlman-labs/fishhawk/issues/4308)). Any terminal egress can settle the stage, which frees the shared local-acceptance concurrency slot; the next queued acceptance's provision hook must find the shared fixed preview worktree (this repository's `scripts/dev preview` uses one) already removed, not mid-removal (`go: cannot load module backend listed in go.work` was the symptom). The hook is also deferred the moment it is configured, so it still runs on every pre-spawn failure that occurs after provisioning began (readiness timeout, stale/unreachable target, any gate failure) **and** on a stage cancelled or killed mid-validation (the SIGTERM chain from the MCP verb); it is idempotent, so on the spawn path the defer is a no-op. It is best-effort: a non-zero teardown exit logs `acceptance_preview_teardown_failed` and never changes the stage outcome.

The teardown is **detached from the runner's cancellation** and **bounded by the provision timeout** (`_TIMEOUT_SECS`) ([#3394](https://github.com/kuhlman-labs/fishhawk/issues/3394)). The deferred closure runs *after* a cancelled stage's context is already done, and `exec.CommandContext` refuses to start a process on a done context — so a teardown bound to the runner context was refused before it forked and the preview leaked on exactly the cancel path. It now runs under `context.WithoutCancel` re-wrapped in the provision timeout, so it outlives the cancellation that triggered it without being able to stall runner exit indefinitely. Because the teardown now gates the verdict ship, it is **hard-bounded** (#4308): the hook runs in its own process group, SIGKILLed as a group at the timeout, and a 5s `WaitDelay` closes the output pipe a backgrounded grandchild still holds — so the worst case is the timeout plus 5s, never "until that grandchild exits" (a hook that exits but leaves such a holder is reported `failed`). The residual is a `SIGKILL` of the runner process itself, which no defer survives; it is covered only when the provision hook reclaims its slot on the next provision (this repository's `scripts/dev preview` does, below).

### `auto_preview`: the loop-side entry point to the same contract (E68.43 / [#3321](https://github.com/kuhlman-labs/fishhawk/issues/3321), #4659)

`fishhawk_dispatch_stage(stage:"acceptance", auto_preview:true)` injects **nothing**: there is no built-in default command. The spawned runner inherits the dispatch host's environment and resolves its provisioning exactly as § Named provisioners describes. A `target.provision` verdict selects the checks above with either flag value.
For other sources when admission requests a target and supplies a head, the verb uses this order.

1. **Declared provisioner.** A registered name proceeds without a probe (the runner provisions). An unregistered name refuses `needs_target` with code `acceptance_provisioner_unregistered`, naming the missing variable, whatever `auto_preview` says, because the runner would fail on the same fact.
2. **Legacy variable.** With no declaration, a set `FISHHAWK_ACCEPTANCE_PREVIEW_CMD` on the dispatch host proceeds as source `legacy_env`.
3. **Otherwise `preview_unconfigured`.** Under `auto_preview`, an undeclared stage with no legacy variable refuses `needs_target` with code `preview_unconfigured` and no probe. The remediation names the `target.provisioner` declaration and the `FISHHAWK_ACCEPTANCE_PROVISIONER_<NAME>_CMD` registration, or bringing the target up by your own means and re-dispatching without `auto_preview`.

`none` makes `auto_preview` inert: the verb probes the target only. When present, `run_preview` names the provisioning source. A named hook includes its registry variable. For `spec_argv`, the action gives `acceptance_provision_entitlement` and `runner_supply` instead. A future launcher has unknown supply. No action contains command text. See `backend/internal/mcpserver/README.md`.

**Migration note (#4659).** Before #4659, `auto_preview` injected this repository's `scripts/dev preview` / `scripts/dev preview-down` into every repository. Now:

- **Pinned runs with a named provisioner.** For `target: {provisioner: <name>}`, retain `FISHHAWK_ACCEPTANCE_PROVISIONER_<NAME>_CMD` (and `_TEARDOWN_CMD`) on the dispatch host. The host dispatcher runs under its own environment, so the registration must reach that process too. In this repository `scripts/dev` registers `dev_preview` and defaults the legacy pair there when unset; the interactive MCP process's environment is separate and needs the same two registrations until those runs drain: under `fishhawk-mcp-shim`, set them in the checkout `.env`, which the shim sources with no default ([#5885](https://github.com/kuhlman-labs/fishhawk/issues/5885)); without the shim, use the registration env (`claude mcp add ... -e`, then `/mcp`).
- **Your target is externally managed** (a fixed staging deployment, a preview your CI deploys). Declare `target: {provisioner: none}`: nothing is provisioned and the identity gate still runs.
- **Undeclared stages.** When admission requests a target and supplies a head, the host dispatcher uses `auto_preview` rules. Without a declared source or legacy hook it refuses `preview_unconfigured`. Preserve the legacy settings for pinned runs and migrate new runs to `target.provision` or an externally managed target.

### Injected environment

At call time the runner adds two variables to each hook's environment (an opted-in stage gets three more, see "Per-stage environment" below):

| Injected var | Value |
|---|---|
| `FISHHAWK_PREVIEW_SHA` | the expected merge-candidate head SHA (the identity the preview must serve) |
| `FISHHAWK_PREVIEW_TARGET_HOST` | the first declared `egress.target_hosts` entry (host or `host:port`, scheme-less) |

The hook runs under the credential-stripped `sanitizedGateEnv` allow-list (ADR-029 item 4, shared with the compile/test/verify gates): `PATH`, `HOME`, and the Go toolchain vars (an explicit Go-name set, `gateEnvAllowGo` — NOT a bare `GO*` prefix, which also admitted `GOOGLE_*` credentials, #2504) survive so a Go build works, but the runner's secrets do **not** reach the hook. `FISHHAWK_GITHUB_TOKEN` / `GITHUB_TOKEN` / `GH_TOKEN`, `ANTHROPIC_API_KEY` / `OPENAI_API_KEY`, and `FISHHAWK_API_TOKEN` are all absent. The provision hook builds and runs untrusted, committed, agent-authored merge-candidate code before the ADR-050 acceptance egress proxy contains anything, so it must never inherit the runner's credentials.

### Per-stage environment (`target.stage_environment`, ADR-115 / [#4019](https://github.com/kuhlman-labs/fishhawk/issues/4019))

An acceptance stage whose target declares `stage_environment: true` (`docs/spec/workflow-v2.md` § "Acceptance target (target)") gets its own instance instead of the fixed declared port. The validators require a named provisioner (not `none`) and exactly one egress target host, `localhost:<port>` or `127.0.0.1:<port>`. Before the egress proxy starts, the runner leases a host-local block of 10 ports and adds three variables to **both** the provision and the teardown hook, appended after the two above so they win over any same-named entry:

| Injected var | Value |
|---|---|
| `FISHHAWK_STAGE_PORT_BASE` | the first port of the stage's block; the hook serves the target on it, and may use `base+1`…`base+9` for its own backing services |
| `FISHHAWK_STAGE_NAMESPACE` | `fh` + 16 hex characters derived from the stage id |
| `FISHHAWK_STAGE_ID` | the acceptance stage id |

`FISHHAWK_PREVIEW_TARGET_HOST` is then `<declared host>:<port_base>`. **The project owns isolation:** every database, schema, container, pid file, worktree and cache name the hooks create must be prefixed with `FISHHAWK_STAGE_NAMESPACE`, because two opted-in stages run concurrently on one host. The agent receives the same three variables as fixed values; a `FISHHAWK_ACCEPTANCE_ENV_` passthrough of any of the three names is refused on **every** stage, including one that has not opted in (the one intended exception to "unchanged when not opted in").

The runner also rebinds the egress allow-list, the macOS Seatbelt profile, the identity probe and the prompt to `<declared host>:<port_base>`:

- **Target-line guard.** As the last prompt mutation before spawn, the prompt must carry the rendered `Target instance URL: http://<declared host:port>` line. If it does not, the stage fails pre-spawn, category C, `acceptance_stage_environment_unbound`. The runner then rewrites every occurrence of the declared authority not followed by another digit to the allocated one.
- **Persisted scenarios.** Scenario rows written to `acceptance/scenarios/` are rewritten back (allocated to declared), so the corpus stays port-stable. The shipped verdict and its `target_url` keep the allocated authority, as driven.
- **Release after teardown.** The block's lock is released only after the teardown hook has run, on every exit.
- **Failures.** A target host other than `localhost` / `127.0.0.1`, or not exactly one host, fails `acceptance_stage_environment_unbound` with no allocation. A pool misconfiguration, an unsafe lock directory or lock file, or an exhausted pool fails `acceptance_stage_environment_unallocated`. Both are category C and pre-spawn, before any hook runs.
- **Minimum runner.** The backend refuses an opted-in stage's prompt fetch from a runner that does not advertise the `stage-environment` capability: it answers 409 `stage_environment_capability_missing` and fails the stage category C, so an older runner never provisions the opted-in stage at the fixed port. **Do not opt a repository's `.fishhawk/workflows.yaml` in (removing its `{group: preview-target, scope: host}` declaration) until every runner on the host carries the capability.**
- **One lock domain per host.** Blocks are serialized through lock files under `$TMPDIR/fishhawk-stage-ports`, so every runner on one host must resolve the same `TMPDIR`. Runners with different `TMPDIR`s cannot see each other's leases; they fall back only on the bind check. On Linux `/tmp` is shared between users: if another user owns `/tmp/fishhawk-stage-ports`, allocation is refused and the detail names the offending uid or mode. The remedy is a per-user `TMPDIR` shared by every runner of that user. Pool and lock-directory rules: `runner/README.md` § "Per-stage environment".

#### Limits

1. The reverse mapping restores **only the exact declared authority**. Other ports of the block (`base+1`…`base+9`), bare port numbers, the alternate loopback spelling (`127.0.0.1:<P>` for a declared `localhost`, or the reverse) and namespace-prefixed names stay stage-specific in persisted scenario rows; a later replay then names a stale value that the next run's rewrite does not fix.
2. Only `<declared host>:<port_base>` is reachable by the agent: the allow-list carries that one target host. A preview whose agent must reach a second port of the block is a deliberate v1 limit.
3. Rollback must drain or cancel every run pinned to an opted-in spec before reverting: run specs are pinned at start, and a reverted backend's schema rejects `target.stage_environment`.
4. The stage-environment wire golden (`testdata/wire/acceptance_stage_environment_prompt.json`) uses fixed ids, SHAs and timestamps, so it is deterministic and regenerable with the backend test's `-update-stage-env-golden` flag.

## Timeouts

| Spec field / env var (named / legacy) | Default | Governs |
|---|---|---|
| `target.provision.timeout_secs` / `FISHHAWK_ACCEPTANCE_PROVISIONER_<NAME>_TIMEOUT_SECS` / `FISHHAWK_ACCEPTANCE_PREVIEW_TIMEOUT_SECS` | 300 | per-command budget for **both** the provision and teardown hooks (the provision command typically includes a build) |
| `target.provision.ready_timeout_secs` / `FISHHAWK_ACCEPTANCE_PROVISIONER_<NAME>_READY_TIMEOUT_SECS` / `FISHHAWK_ACCEPTANCE_PREVIEW_READY_TIMEOUT_SECS` | 60 | post-provision readiness-poll budget |

Each accepts a positive integer number of seconds; an unset, unparsable, or non-positive value falls back to the default (the spec fields are validated to 1–86400). A `target.provision` stage reads only its served fields, a declared provisioner only its own pair, and the legacy pair applies only to an undeclared stage.

## Readiness contract

After a successful provision, the runner polls `<scheme>://<host>/healthz` every 2 seconds until the served build identity is **verified** or the ready budget expires. Scheme order is http-first for loopback and IP-literal hosts, https-first otherwise, always falling back to the other scheme. The `/healthz` response must be `200` with a JSON body carrying a `git_sha` field:

- **verified** — `git_sha` is a ≥7-character prefix of `FISHHAWK_PREVIEW_SHA`. The gate proceeds and the agent spawns.
- A `-dirty`-suffixed `git_sha` is treated as **stale** (fail-closed): a dirty build is not the committed merge candidate, even when the prefix matches.

**The target MUST expose `git_sha` on `/healthz` to be verifiable.** A target that answers but exposes no build identifier (missing/`unknown`/too-short `git_sha`, non-200, or non-JSON) is classified **unverifiable** → the runner warns and proceeds at admission on a named, `none`, legacy or unconfigured stage. A `target.provision` stage is the exception: there it fails pre-spawn, category C, reason `acceptance_target_unverifiable`. If you want acceptance to actually gate on identity, serve `git_sha`.

**A missing EXPECTATION is different, and fails closed.** When the backend sends no `acceptance_expected_head_sha` at all (an older backend, or backend-side ledger resolution failure) there is nothing to compare the target against, so the gate fails the stage pre-spawn with `acceptance_expected_head_unresolved` — before any provision command runs — rather than validating whatever build answers at the declared host (#3091).

Without a provision command the admission gate retries only connection failures (up to 3 quick attempts). A stale or unverifiable response settles admission immediately. Later watch samples use the confirmation rule below.

## If the target changes during acceptance

After admission the runner watches the same first target (including any leased port) against the expected candidate or deployed SHA. A skipped or refused gate starts no watch. One watch spans all agent attempts, including self-retries.

- The first periodic `/healthz` sample starts after 5 seconds. Each cycle finishes before the next 5-second wait starts.
- An unreachable target or a stale build (including `-dirty`) always warrants confirmation. An **unverifiable** response, including HTTP 502 or 503, warrants confirmation only after a match at admission or on any later sample, including a confirmation.
- The runner waits 500 ms after a suspect sample and probes once more. Two consecutive suspect results confirm loss even if the causes differ. A good confirmation clears a single miss. Recovery cannot erase the first confirmed loss.
- After the last agent attempt the runner cancels and joins the worker before teardown. On success, with the stage still live and no confirmed loss, it finishes a pending confirmation at its original deadline or runs one final cycle, even for a short run. Cleanup, cancellation and agent failure start no final cycle.

Each sample can try both schemes for up to 5 seconds each. A fresh final cycle can therefore add **20.5 seconds** (two samples plus 500 ms), apart from cancellation, scheduling and the separate teardown budget. A pending confirmation needs only its remaining delay and one sample.

**Sampling limits.** A brief outage between samples, recovery before confirmation or a connection failure confined to the agent can escape detection. A reachable target that never identifies itself can remain unverifiable throughout a permissively admitted stage. A quiet watch proves neither continuous availability nor the build identity of such a target.

### Reading the evidence and recovering

Look for `acceptance_target_lost` in the runner log and as a non-violation `policy_event` in each signed trace. It records only bounded run and stage IDs, UTC confirmation time, phase (`periodic` or `final`), confirming outcome and `demoted_count`. This independent event survives elision of an oversized evidence line. Zero means no passes were successfully rewritten, including when there was no usable report.

On confirmed loss the runner changes **every** passing criterion and replay row to `undecidable`, even those observed before the loss. The model history and descriptive transcript may still show passes. Use the runner's scrubbed `acceptance_evidence` and the signed verdict for the revised rows. The reported top-level verdict stays intact. Read `acceptance_outcome_recorded` for the backend's decision after exclusions and failure handling. A surviving failure can still mean rejection. A surviving undecidable row without a failure can yield `undecidable`. If all rows are skipped or excluded, or there are none, the backend can record `not_validated`. Neither outcome is a pass.

A confirmed loss recorded as `undecidable` does not block merge or require arbitration. Rerun acceptance or acknowledge in your merge verdict which criteria remain unvalidated and why you are merging anyway.

If the runner cannot decode, rewrite or revalidate an initially valid verdict, it exits 1 with category B and `acceptance_verdict_demotion_failed`. Only traces and any armed retirement-drop notification ship. There is no acceptance evidence, transcript delivery, verdict, recorded outcome or corpus update. Check the runner completion for the category. A trace alone does not record a backend category-B transition.

Restore the expected clean build at the effective target, verify that `/healthz` returns 200 with its matching `git_sha`, and rerun acceptance. If demotion failed, retain both traces and the runner diagnostic, correct the runner fault and rerun against that healthy build. Check the new outcome and any pending retirement before relying on the result.

## Exit-code semantics

| Path | Outcome |
|---|---|
| provision exits non-zero **or** times out | stage fails **pre-spawn**, category C, reason `acceptance_preview_provision_failed` (exit state + a bounded output tail in the detail) |
| provision succeeds, target verified | agent spawns |
| provision succeeds, target stale | stage fails pre-spawn, category C, reason `acceptance_target_stale` (expected-vs-got in the detail); teardown runs |
| provision succeeds, target never ready | stage fails pre-spawn, category C, reason `acceptance_target_unreachable` (`not ready within <budget>` in the detail); teardown runs |
| provision succeeds, target unverifiable | warn `acceptance_target_unverified`, agent spawns; on a `target.provision` stage the stage fails pre-spawn, category C, reason `acceptance_target_unverifiable`, and teardown runs |
| `target.provision` served, runner supply switch off | stage fails pre-spawn, category C, reason `spec_provisioner_capability_missing` (the detail names `FISHHAWK_RUNNER_SPEC_PROVISIONERS=1`); **no hook runs**, before every other branch including the no-hosts skip |
| `target.provision` served, no egress target host | stage fails pre-spawn, category C, reason `acceptance_target_unverifiable`; **no hook runs** |
| `target.provision` served, `working_dir` absent, not a checkout, or its `origin` names another repository | stage fails pre-spawn, category C, reason `acceptance_provisioner_checkout_mismatch`; **no hook runs**, no fallback to a host command |
| stage cancelled after provision (SIGTERM chain, mid-validation) | runner exits `130` with `runner_cancelled`; **teardown runs** — it is detached from the runner's cancellation and bounded by the provision timeout (#3394) |
| declared target, backend sent NO expected head SHA | stage fails pre-spawn, category C, reason `acceptance_expected_head_unresolved`; **no provision command runs** and no teardown is returned |
| declared `target.provisioner` not registered on the runner host (or not a valid name) | stage fails pre-spawn, category C, reason `acceptance_provisioner_unregistered` (the detail names the missing variable); **no hook runs**, the legacy pair is not a fallback |
| declared `none` | no hook runs; the identity gate probes the fixed target (verified / stale / unreachable / unverifiable as above) |
| teardown exits non-zero | logged `acceptance_preview_teardown_failed`; **stage outcome unchanged** |
| teardown wedged (never exits, or leaves a pipe-holding child) | process group SIGKILLed at the provision timeout (`_TIMEOUT_SECS`) / output pipe closed after 5s; `acceptance_preview_released` carries `outcome:"timed_out"` / `"failed"`; the trace and verdict still ship; **stage outcome unchanged** (#4308) |

A category-C admission failure occurs before spawn, so the acceptance agent never runs and no verdict ships.

### Leaked previous-run preview

Two controls already hold, so a preview that outlived its run (a `SIGKILL`ed runner, or a pre-#3394 `auto_preview` dispatch) can never silently become the next run's validated target:

- **This repository's `scripts/dev preview` reclaims the port before provisioning.** It runs the same `_down_port_fallback` reclaim `scripts/dev down` uses ([#1675](https://github.com/kuhlman-labs/fishhawk/issues/1675)): a stale `fishhawkd`-named listener on the preview port is `TERM`→`KILL`ed and provisioning proceeds; a **foreign** holder fails loud — `preview port <port> already has a foreign listener — run 'scripts/dev preview-down', or kill the pid, then retry` — and is never killed.
- **The identity gate fails closed on a SHA mismatch.** A squatter serving a different `git_sha` (or a `-dirty` one) is classified `stale` and the stage fails pre-spawn, category C, `acceptance_target_stale` (`TestAcceptanceTargetGate_Stale`), never validated.

The first is a property of this repository's registered hook (a custom provision command should reclaim its own slot the same way); the second is the runner gate's. There is no separate reclaim step in the verb.

### Shared-slot lock (#4308)

`scripts/dev preview` and `scripts/dev preview-down` share one fixed preview worktree (`.fishhawk/cache/preview-worktree`), so they serialize on a kernel fcntl lock (`zsystem flock`) on `.fishhawk/cache/preview.lock`. A provision takes it after ref resolution and before its deterministic-restart teardown and holds it to exit; a teardown takes it before it touches the pid file or the worktree. A contended acquire prints `preview: waiting for the preview lock (<file>, held by pid N)…` and waits up to `FISHHAWK_PREVIEW_LOCK_TIMEOUT` seconds (default 240, `.env` honored by both verbs); a timeout **fails closed** (exit 1). An unsupported or unopenable lock **fails open** with a warning — the runner's teardown-before-egress ordering above is the primary control. Long-form: `scripts/README.md` § "Preview lock (#4308)".

## Event vocabulary

The runner logs these JSON events (one per line) to its log sink:

| Event | Meaning |
|---|---|
| `acceptance_provisioner_resolved` | the gate resolved its provisioning (past the no-hosts and no-expectation skips, before any hook); carries `provisioner` (the declared name, `none`, or empty) and `source` (`spec_argv` \| `spec` \| `legacy_env` \| `none` \| `unconfigured`), **never a command or argv** |
| `acceptance_provisioner_legacy_ignored` | a declared name or `none` shadowed a set legacy `FISHHAWK_ACCEPTANCE_PREVIEW_CMD` / `_TEARDOWN_CMD`, or a `target.provision` shadowed any set `FISHHAWK_ACCEPTANCE_PREVIEW_*` / `FISHHAWK_ACCEPTANCE_PROVISIONER_*` variable; carries the variable **names** in `variables`, never their values |
| `acceptance_provisioner_deprecated_source` | the provisioning resolved through a deprecated source (`spec` or `legacy_env`) on a runner dispatched with a `working_dir`; carries `provisioner`, `source`, `replacement` (`target.provision`) and `precondition` (`FISHHAWK_RUNNER_SPEC_PROVISIONERS=1` when this runner's supply switch is off, else empty). Advisory; never logged by a CI runner, for `none` / `unconfigured`, or with a command, argv or value |
| `spec_provisioner_capability_missing` | a `target.provision` block was served but this runner's `FISHHAWK_RUNNER_SPEC_PROVISIONERS` is not exactly `1` (pre-spawn category-C fail, before every other branch; the same code fishhawkd answers with 409 for a runner not advertising `spec-provisioner`) |
| `acceptance_provisioner_checkout_mismatch` | a `target.provision` stage's dispatch `working_dir` is absent, missing, not a git checkout, has no `origin`, or its `origin` names another repository (pre-spawn category-C fail, before either hook); the detail names the expected repository, never the remote URL |
| `acceptance_target_unverifiable` | a `target.provision` stage's target exposes no comparable `git_sha`, or the block was served with no target host (pre-spawn category-C fail; teardown runs if provisioning began) |
| `acceptance_provisioner_unregistered` | the declared provisioner has no registered `_CMD` on this runner host, or is not a valid name (pre-spawn category-C fail, before any hook); the detail names the missing variable |
| `acceptance_stage_environment_allocated` | an opted-in stage leased its port block (before the proxy and any hook); carries `stage_id`, `port_base`, `namespace` and the rebound `target_host` |
| `acceptance_stage_environment_unbound` | an opted-in stage's target cannot be rebound: not exactly one `localhost` / `127.0.0.1` target host (no allocation), or the prompt lacks its rendered target line (pre-spawn category-C fail) |
| `acceptance_stage_environment_unallocated` | an opted-in stage could not lease a port block: pool config, unsafe lock directory or file, or exhaustion (pre-spawn category-C fail, before any hook) |
| `acceptance_preview_provisioned` | provision command succeeded; carries `expected_sha` |
| `acceptance_target_lost` | first confirmed loss after admission, with the number of passes withdrawn |
| `acceptance_verdict_demotion_failed` | post-validation rewrite failed, check the runner completion and rerun after repair |
| `acceptance_target_verified` | target serves the expected build; carries the observed `git_sha` |
| `acceptance_target_unverified` | target reachable but identity not comparable (proceeds); carries a `reason` |
| `acceptance_preview_provision_failed` | provision hook non-zero exit / timeout (pre-spawn category-C fail) |
| `acceptance_target_stale` | target serves a different (or `-dirty`) build (pre-spawn category-C fail) |
| `acceptance_target_unreachable` | no scheme reached the target, or it never became ready (pre-spawn category-C fail) |
| `acceptance_expected_head_unresolved` | a target is declared but the backend resolved no merge-candidate head, so identity cannot be verified against anything (pre-spawn category-C fail, before provisioning) |
| `acceptance_preview_released` | the post-agent synchronous teardown finished, before the first terminal egress (#4308); carries `stage_id` and `outcome` (`ok` \| `failed` \| `timed_out`). A runner-log line, not an audit category |
| `acceptance_preview_teardown_failed` | teardown hook non-zero exit (advisory; outcome unchanged) |
| `acceptance_preview_teardown_missing` | **advisory**: a provision command is configured but no teardown command is — the provisioned instance will not be torn down; the reason names the source's own teardown variable or field (`target.provision.teardown_argv`, `FISHHAWK_ACCEPTANCE_PROVISIONER_<NAME>_TEARDOWN_CMD` or `FISHHAWK_ACCEPTANCE_PREVIEW_TEARDOWN_CMD`) |
| `acceptance_tree_provisioned` | the merge-candidate checkout was created; carries `path` + `head_sha` (see below) |
| `acceptance_tree_skipped` | merge-candidate checkout skipped — empty expectation, no dispatch dir, or a non-git dispatch dir (warn-and-proceed) |
| `acceptance_tree_stale_swept` | a leftover checkout dir from a crashed prior run was removed before provisioning (the keyed path is then deregistered before every add, whether or not a dir was there, so a registration whose dir is gone cannot block the add) |
| `acceptance_tree_fetch_failed` | the head SHA was absent locally and the bare-SHA fetch failed (may still `worktree add` from a reachable object) |
| `acceptance_tree_failed` | `git worktree add` failed (unfetchable/invalid SHA); the agent spawns unprovisioned (warn-and-proceed) |
| `acceptance_tree_removed` | teardown removed the checkout (a `"fallback":"rm_deregister"` field marks the `os.RemoveAll` + targeted-deregister path) |
| `acceptance_tree_teardown_failed` | teardown could not remove or deregister the checkout even via the fallback; the detail carries `; deregister: <err>` (advisory; outcome unchanged) |

`acceptance_preview_teardown_missing` is a misconfiguration warning, not a failure: it fires only on the path where provisioning actually runs (past the no-hosts and no-expectation skips), and it does **not** block provisioning — an operator whose provision command tears itself down is not affected.

## No-acceptance-stage path

These hooks are invoked **only** by the acceptance stage's pre-spawn gate. A `.fishhawk/workflows.yaml` that declares no acceptance stage never reaches the gate, so `FISHHAWK_ACCEPTANCE_PREVIEW_*` and `FISHHAWK_ACCEPTANCE_PROVISIONER_*` env — set or unset — is inert: no provision, no teardown, no dangling preview instance, no gate events. Setting these variables in an environment that also runs non-acceptance stages (plan, implement, review) is harmless; those stages structurally skip the gate.

## Merge-candidate tree for repository-content criteria

The acceptance agent spawns in a fresh **empty** temp dir (diff-withholding, ADR-049 #4): it has no repository checkout. Some acceptance criteria are nonetheless repository-content criteria — a `verify_hint` naming an in-repository check (Posture B in the acceptance prompt). To evaluate those correctly the runner provisions, after the identity gate passes and **before** the agent spawns, a disposable read-only checkout of the merge candidate:

- **What.** A `git worktree add --detach` of the same `acceptance_expected_head_sha` the identity gate verified, at the run/stage-keyed path `/tmp/fishhawk-acceptance-tree-<run>-<stage>`. The path format is mirrored byte-for-byte between the backend prompt (`prompt.AcceptanceTreePath`) and the runner (`acceptanceTreePath`), so the tree the prompt names is the tree the runner creates.
- **Source.** The checkout is taken against the operator's dispatch `working_dir` — the repo the run's lineage worktrees already hang off — so no network clone is needed on the common path. If the head object is not present locally the runner attempts a bare-SHA `git fetch origin <sha>` first.
- **Why.** Without this tree a Posture B check greps whatever checkout it finds on the host — the dispatch checkout or a lineage worktree — either of which `working_tree_restored` may have detached back to `main`. A reference the PR deletes then appears to remain and a criterion the PR head satisfies false-fails `assertion_fail` (`#1881`). The prompt names this checkout as the ONLY sanctioned tree, forbids evaluating a repository-content criterion against any other checkout, and instructs the agent to mark the criterion `skipped` when the sanctioned tree is absent.
- **Warn-and-proceed.** Provisioning **never** fails the stage. An empty expectation (a pre-#1569 backend), a non-git dispatch dir (e.g. a CI runner with no local checkout), or an unfetchable SHA emits `acceptance_tree_skipped` / `acceptance_tree_failed` and the agent spawns unprovisioned — an honest skipped criterion beats a false `assertion_fail`, and the preview-target criteria are unaffected.
- **Teardown.** The checkout is removed on **every** post-provision return (`git worktree remove --force`, with an `os.RemoveAll` + targeted `git worktree remove --force --force <path>` fallback that clears a locked entry and an already-missing tree, and matches the registration through the macOS `/tmp`→`/private/tmp` alias). It never runs a repo-wide `git worktree prune`, which would deregister any worktree invisible to the runner (#4281). It emits `acceptance_tree_removed` or, when the entry is still registered, `acceptance_tree_teardown_failed`; teardown runs on a detached, bounded context, is best-effort and never changes the stage outcome.

The agent's `WorkingDir` is unchanged — it remains the fresh empty temp dir. The merge-candidate checkout is a separate, sanctioned tree the agent is pointed at only for repository-content criteria. "Read-only" here is a **prompt-directed convention** the agent is instructed to honor, not a mechanically enforced property: the checkout is a `git worktree` sharing the dispatch repo's git admin dir and object store, so it is not an isolated clone. This does not widen the ADR-050 containment boundary (credential-free env + no MCP token + egress proxy — filesystem isolation was never part of it); pointing the agent at this tree just replaces a wrong-checkout grep with the right one.

## Seeded fixtures (E72.2 / #3326)

A freshly provisioned preview is EMPTY: no runs, no stages, no audit history. Criteria that need "a run parked at the plan gate" or "a trace upload that trips `spend_alert`" therefore cannot be driven from the preview's public surface alone (`POST /v0/runs` needs `write:runs`, which the credential-free acceptance agent does not hold). The dev-only seeded-fixture surface closes that gap:

- **Flag.** The preview binary runs with `--dev-fixtures` / `FISHHAWKD_DEV_FIXTURES=1` and a database (`scripts/dev preview` passes it on the serve line). The flag registers three routes; without it the mux never learns the paths. Under the same flag with `FISHHAWKD_S3_BUCKET` unset the daemon also selects an **in-memory trace store**, so `POST /v0/runs/{id}/trace` → `cost_recorded` → `unpriced_model_alert` / `spend_alert` is drivable on the preview (#1874; previously `503 trace_upload_unconfigured`). **The same flag also puts the daemon in DEV MODE** (E72.13 / #3500, see below): forge writes are DENIED and host-dispatch is refused for every caller, which a one-line `DEV MODE ACTIVE` `WARN` names at boot (E45.76 / #3601). If the in-memory trace store is the only thing you want, `--dev-trace-store` / `FISHHAWKD_DEV_TRACE_STORE=1` selects it WITHOUT mounting a dev surface, so forge writes stay live. Never enable either on a production deployment.
- **Routes.** `GET /v0/dev/fixtures` lists the catalog (`{scenarios: [{name, description}]}`); `POST /v0/dev/fixtures {"scenario": "<name>"}` materializes one scenario through the run / artifact / audit / approval repositories and answers `201 {scenario, runs: {<run-key>: {run_id, stages: {<stage-key>: <stage_id>}}}}`; `POST /v0/dev/sign` signs a raw bundle body with the base64 `private_key` from `POST /v0/runs/{id}/signing-key` (header `X-Fishhawk-Dev-Private-Key`) and returns the hex `signature` for `X-Fishhawk-Signature` — the sandbox is not assumed to carry Ed25519 tooling. All three are loopback-only (`403 dev_surface_loopback_only` otherwise; the runner's egress proxy dials the preview from 127.0.0.1, so the sandbox qualifies) and credential-less (no cookie, no bearer, no CSRF token — the csrf middleware passes a session-less identity, so there is no exemption entry to maintain).
- **Catalog examples** (see the [catalog](../backend/internal/devfixtures/catalog/catalog.go) for all names): `grooming-confirm-gate` (a `backlog_grooming` run with groom succeeded and confirm parked at `awaiting_approval`), `plan-gate-parked` (a `feature_change` run with the plan stage parked at `awaiting_approval` carrying a valid `standard_v1` plan artifact), `trace-upload-target` (a `feature_change` run with the plan stage `dispatched` plus a four-row backdated `cost_recorded` spend baseline), `acceptance-dispatched` (a `feature_change` run with plan/implement/review `succeeded` and the acceptance stage `dispatched` behind a `pull_request_opened` head and an `acceptance_dispatched` anchor; it carries an approved `standard_v1` plan whose `verification.acceptance_criteria` declares two drivable criteria plus a `pull_request` artifact, so the acceptance prompt serves real criteria ids and a signed transcript + verdict shipped to `/acceptance/transcript` then `/acceptance` record a resolvable head — E72.5 / #3329, #3397), [`implement-running`](#implement-running) (first-attempt park and two unsettled fix-ups), `acceptance-rebased-head` (three `feature_change` runs with the acceptance stage `dispatched` after the head moved: `rebased-run` behind `pull_request_opened` then a clean `branch_rebased`, `rebased-parent` behind `integration_commit_recorded` then a clean `branch_rebased`, and `late-integration-parent` behind `fixup_pushed` then a later `integration_commit_recorded`; the acceptance prompt names the advanced head and each parent the server-derived consolidated branch — #4874), `acceptance-vouched-head` (five `feature_change` runs with the acceptance stage `dispatched` around `operator_commit_vouched` rows: `vouched-run` behind a server-verified vouch S → V (the prompt names V), `vouched-then-rebased-run` behind a verified vouch then a clean `branch_rebased` from it (the merge commit), `unverified-vouch-run` behind a legacy vouch (S), `vouched-parent` behind `integration_commit_recorded` then a verified vouch (the vouched head, on the consolidated branch), and `vouched-after-dispatch-run`, whose verified vouch lands AFTER the anchor, so the prompt names V while a signed verdict binds S — #4874). Neither `acceptance-rebased-head` parent serves an `acceptance_pull_request_number`: a fixture run has no `pull_request_url` and the fixture schema is not extended, so the field is omitted by design and is not a defect. Criteria reference a scenario by its CATALOG NAME in `verify_hint`.
- **Fresh ids per apply.** Every POST mints NEW rows and returns their ids — read them from the 201 body; never assume stable ids, and never grep for a seeded run in a list.
- **A plan stage past its first attempt needs the attempt number.** After a refused plan, a revision or a retry, send `X-Fishhawk-Stage-Execution: <n>` (2 for the second attempt) with the signed `GET /v0/stages/{id}/prompt`, `POST /v0/runs/{id}/plan` and `POST /v0/runs/{id}/trace`. Without it all three answer `409 stage_attempt_required`.
- **The spend baseline ages with wall-clock time.** `trace-upload-target`'s four rows are aged 1h5m / 2h / 3h / 4h from apply time. Guaranteed at every seed clock: the 2h / 3h / 4h rows populate three distinct prior hour buckets inside `spendalert`'s 24h window, so a ~$5 upload in the seed hour or the hour after trips (ratio ≈ 3750–5000 against the ≈$0.001 rows). Bucket distinctness beyond that depends on where in the hour the seed lands: the 1h5m row occupies seed-hour minus one only when the seed is at or past :05; an earlier seed (10:02 → 08:57) folds it into the 2h row's bucket, so the youngest populated bucket is then seed-hour minus two — the alert still trips, only the ratio moves. Seed and upload **contiguously** — a long gap moves the baseline out of the comparison. `unpriced_model_alert` dedups once per window across ALL runs, so an exactly-one assertion holds on a fresh preview target only.
- **404 ⇒ not provisioned ⇒ Posture A skip.** A `404` on `GET /v0/dev/fixtures` means the target was NOT started with the surface (an older `scripts/dev`, or a custom provision command that omitted the flag). The acceptance agent marks every seeded criterion `skipped`, never `failed`: the absence of the dev surface is a provisioning fact, not evidence against the change.

Long-form contract (scenario schema, validator refusals, the applier's exact stage walk): `backend/internal/devfixtures/README.md`. Route contract: `docs/api/v0.md` § "Dev fixtures (preview only)".

### plan-defect-ready

Use the loopback preview for [plan defect reporting](../backend/internal/run/README.md#plan-defect-reports-adr-165-d1-6241).
The [fixture](../backend/internal/devfixtures/README.md#plan-defect-ready)
provides an approved generation and two independent controls. Work only
with disposable credentials. Keep private keys, signatures, tokens and
report contents out of argv, logs and recorded steps. Dev mode refuses
runner launches. The automated runner test uses a separate normal mux on
the seeded database with dev routes disabled.

1. Send `{"scenario":"plan-defect-ready"}` to `POST /v0/dev/fixtures`.
   Read `run_id` and `stages.implement` from `runs["target-run"]` in the
   201 response. Its gated plan generated a `standard_v1` artifact, received
   one human API approval and succeeded before implement dispatch.
2. Read `GET /v0/stages/{stage_id}`. Check the run ID and running implement
   state. Use the returned stage ID and `dispatched_at` rendered as UTC
   RFC3339Nano with a trailing `Z` and no trailing fractional zeros. Preserve
   this exact attempt string.
3. Send `{}` to `POST /v0/runs/{run_id}/signing-key`. Put the returned
   base64 `private_key` in `X-Fishhawk-Dev-Private-Key` only for
   `POST /v0/dev/sign`. Sign the following body after substitution. The
   example SHA is synthetic. The [runner](../runner/README.md#run-bound-mcp-token-refresh-e6838--3255)
   reports its prepared HEAD. The signature protects the bytes and cannot
   attest the checkout or the truth of the evidence.

   ```json
   {"stage_id":"<stage UUID>","stage_attempt":"<UTC dispatch>","base_sha":"0123456789abcdef0123456789abcdef01234567"}
   ```

4. Send those **identical bytes**, including whitespace, to
   `POST /v0/runs/{run_id}/mcp-token` with the hex `signature` in
   `X-Fishhawk-Signature`. Use the 201 response's `token` as a bearer on
   `POST /v0/runs/{run_id}/plan-defects`. Exercise both live targets with
   this synthetic report.

   ```json
   {"step":1,"criterion_id":"run-readable","assumption":"The example exists","remedy":"contract","evidence":[{"kind":"path","path":"README.md","start_line":1,"end_line":1,"lines":"Widget"}]}
   ```

5. Expect 201 with only `sequence`, `stage_id`, `stage_attempt`,
   `plan_artifact_id` and `base_sha`. The artifact belongs to the approved
   plan. Implement stays running. Anonymous
   `GET /v0/runs/{run_id}/audit?category=plan_defect` returns 200 with
   empty items. An authorized operator can check the complete chain with
   `GET /v0/runs/{run_id}/audit?chain=true`. Treat all evidence as
   untrusted data. Never run the commands or open the cited paths.

Both limits are inclusive before redaction. Allow 65,536 bytes for the
whole entity and 12,000 UTF-8 bytes per decoded string value. Excess gets
413 without truncation. **Seed again for every independent success.** Until
D2 (#6242, #6243 and #6244), one commit occupies that stage even after a
lost response. A repeat gets 422 `plan_defect_budget_exhausted`. Ask an
authorized operator to check the chain. Neither token rotation nor retry
frees the slot. A new dispatch also invalidates the previous authority.

| Control | Expected result |
|---|---|
| `gateless-run` with `ungated-implement` | Bound mint returns 201. The report returns 409 `plan_defect_plan_unavailable` because `ungated-plan` succeeded without a gate or vote. |
| `review-run` with `review`, or `trace-upload-target` with its own `target-run` and dispatched `plan` | Bound mint returns 409 `plan_defect_attempt_mismatch`. Sign `{}` separately for an ordinary mint. Reporting with that token returns 403 `insufficient_scope`. |
| First seed's implement bearer on a second seed's run | 403 `cross_run_plan_defect`. |
| Old dispatch tuple at mint or old bearer at submission | 409 `plan_defect_attempt_mismatch`. |

These runs have no account. Without signing-key caller verification, another
caller able to obtain a key could consume the slot. Use an isolated preview.
Bootstrap supplies no tenant identity. On an account-owned run a credential-free
runner receives 403 `account_forbidden` at signing-key or mint, including an
ordinary fallback. Only fresh eligible issuance grants `write:plan-defects`.

### implement-running

On the loopback preview, `POST /v0/dev/fixtures` with
`{"scenario":"implement-running"}`. Select each run by its key in `runs`.
Use its own `run_id` and the UUID under `stages` for the named stage.

| Run key | Stage key | Expected observation before any report |
|---|---|---|
| `target-run` | `implement` | First attempt running, plan succeeded, acceptance and human review pending. No artifacts or audit rows at seed time, no fix-up warning. |
| `with-running-fixup` | `fixup-running` | Running, triggered by agent `operator-agent/campaign` under `convergent_concerns` with 11 IDs. |
| `with-queued-fixup` | `fixup-queued` | Pending (queued), triggered by user `github:preview-operator` with 10 IDs and no delegation. |

1. For each run, `POST /v0/runs/{id}/signing-key` with `{}`. To sign a
   request, send its exact bytes to `POST /v0/dev/sign` with the returned
   `private_key` in `X-Fishhawk-Dev-Private-Key`. Send those same bytes
   to the destination with the returned `signature` in `X-Fishhawk-Signature`.
   Sign `{}` for `POST /v0/runs/{id}/mcp-token`. Use its `token` as a bearer
   for reads of that run only.
2. Compare `GET /v0/runs/{id}` and `GET /v0/runs/{id}/gate-view` with
   `GET /v0/runs/{id}/audit`. On each fix-up run, check `fixup_warning`
   and match `fixup_routes` to the `stage_fixup_triggered` row by stage UUID,
   trigger sequence, actor, delegation and exact `concern_ids` order.
   The IDs are audit data only. These runs have no seeded concern dispositions
   or PR, so use them for visibility checks only. A warning describes the
   observation at read time and cannot prevent a concurrent change.
3. On `with-running-fixup` only, sign
   `{"outcome":"fixup_no_changes","branch":"preview","base_sha":"2222222222222222222222222222222222222222"}`
   for `POST /v0/runs/{id}/pull-request?stage_id={stage_id}`. Repeat the
   reads. The later `fixup_no_changes` row settles the warning and route.
   The trigger stays in history. Leave the pending run queued.
4. For the #4426 park, use a fresh `target-run` and sign
   `{"outcome":"failed","category":"C","reason":"runner_lost"}` for the
   same report endpoint using its `implement` UUID. The run stays `running`.
   `GET /v0/runs/{id}/stages` shows implement `failed` (C) and acceptance
   `pending`.

## Stub forge (E72.3 / #3327)

Seeded fixtures supply Fishhawk-side state; they cannot supply a FORGE. A criterion like "closing the contract child closes the parent issue with a comment" needs a GitHub or GitLab that the preview's webhook receivers, watchers and forge adapters can talk to — and the acceptance sandbox is default-deny: it reaches only the spec-declared egress host (`localhost:8090`), holds no forge credential, and `.fishhawk/**` is in the implement stage's `forbidden_paths`, so a standalone stub on a second port would be unreachable by the very agent the surface exists for. The stub forge therefore lives IN-PROCESS, inside the preview's own `fishhawkd`:

- **Flag.** The preview binary runs with `--dev-stub-forge` / `FISHHAWKD_DEV_STUB_FORGE=1` (`scripts/dev preview` passes it on the serve line beside `FISHHAWKD_DEV_FIXTURES=1`, never on migrate). Under the flag the daemon serves the GitHub and GitLab API subsets the product calls from persistent in-memory state, wires `cfg.GitHub` and the registered `gitlab` forge to that state through an in-process round-tripper (no second port, no second binary), defaults the webhook secrets when the operator set none, and registers the control routes below. It refuses to coexist with a configured GitHub App or GitLab token. Never enable it on a production deployment.
- **Control routes** (loopback-only — `403 dev_surface_loopback_only` otherwise — and credential-less, the same posture as `/v0/dev/fixtures`): `GET /v0/dev/forge` snapshots state (`{github: {issues, pulls}, gitlab: {issues, merge_requests}, requests}` — the issues, pull/merge requests and comments the preview seeded or wrote, plus the arrival-ordered log of every forge API request the preview made); `DELETE /v0/dev/forge` resets to empty (204); `POST /v0/dev/forge/issues {forge, repo, project_id (gitlab only), number, state, state_reason, title, comments: [text]}` seeds an issue (201; `400 validation_failed` on an unknown forge, a non-positive number, or gitlab without `project_id`); `GET /v0/dev/forge/issues?forge=&repo=&project_id=&number=` reads one back with its comments in arrival order (`404 stub_issue_not_found`); `POST /v0/dev/forge/pulls` seeds a pull/merge request (same shape plus `merged`, `merge_commit_sha`, `merged_at`, `head_sha`).
- **Delivery contract.** `POST /v0/dev/forge/deliveries {forge: "github"|"gitlab", event, delivery_id (optional), payload: object}` builds the raw body from `payload`, mints a UUID delivery id when absent, signs it preview-side (`X-Hub-Signature-256` = HMAC-SHA256 over the bytes sent, hex, `sha256=` prefix — GitHub's documented format — plus `X-GitHub-Event` / `X-GitHub-Delivery`; or `X-Gitlab-Token` plus `X-Gitlab-Event` / `X-Gitlab-Event-UUID`), and dispatches the request IN-PROCESS through the preview's real receiver, answering `200 {delivery_id, status, body}` where `status` is the receiver's own HTTP status (202 = accepted; `503 stub_forge_webhook_unconfigured` when that family's secret is empty). The acceptance agent never holds a webhook secret. Because both receivers run their consumers synchronously before answering, every side effect — the parent close, the comment, the `split_parent_closed` audit row — has already happened when the 200 returns: read state immediately, no polling. Required payload fields: a GitHub `issues` payload needs `installation.id`, `repository.full_name`, `action` and `issue.number`; a GitLab `Issue Hook` payload needs `project.id`, `project.path_with_namespace`, `object_attributes.iid` and `object_attributes.action`. The payload bytes are signed and delivered VERBATIM — never re-marshaled — so key order and every numeric value (including identifiers above 2^53, which a float64 round-trip would silently alter) reach the receiver exactly as sent.
- **The `split-parent-linked` recipe.** The parent-close watcher acts only on a `split_children_filed` linkage row it can read, and a fresh preview has none. Seed the scenario first: `POST /v0/dev/fixtures {"scenario": "split-parent-linked"}` materializes two `feature_change` runs, each carrying one global-readable `split_children_filed` row (parent `stub/parent-close#100`, contract child `#103`, `parent_forge` `github` / `gitlab`). Then seed the parent open (`POST /v0/dev/forge/issues {"forge":"github","repo":"stub/parent-close","number":100,"state":"open"}`, or the gitlab twin with `project_id`), deliver the child close (`POST /v0/dev/forge/deliveries` with a GitHub `issues` / `closed` payload for `#103` under `repository.full_name` `stub/parent-close`, or a GitLab `Issue Hook` / `close` for iid 103), and read the parent back via `GET /v0/dev/forge/issues` — expect state `closed` (GitHub with `state_reason` `completed`), exactly one comment naming `#103`, and one `split_parent_closed` row on `GET /v0/audit?category=split_parent_closed`. A redelivery with a fresh `delivery_id` leaves one comment. Without the scenario the delivery is a correct no-op — a receiver 202 with nothing closed is the expected outcome, not a defect.
- **`DELETE /v0/dev/forge` between criteria.** The stub's state and request log persist for the life of the preview process; reset before a criterion whose exactly-one assertion would otherwise count a neighbour's comment or request.
- **404 ⇒ not provisioned ⇒ Posture A skip.** A `404` on `GET /v0/dev/forge` means the target was NOT started with the stub forge (an older `scripts/dev`, or a custom provision command that omitted the flag). The acceptance agent marks every criterion that depends on the stub `skipped`, never `failed`: the absence of the dev surface is a provisioning fact, not evidence against the change. The plan gate's `undecidable_criterion` classifier treats a `verify_hint` naming `/v0/dev/forge` or "stub forge" as sandbox-decidable evidence, so such criteria are not misjudged as needing a live forge.
- **Never in production.** The stub answers with dev constants for the installation token and both webhook secrets; a deployment that never sets the flag is byte-for-byte unaffected (routes unregistered, `cfg.GitHub` untouched, forge registry untouched, host-dispatch admits its normal auth ladder, `/healthz` carries no `dev_mode`, prompt responses carry no `forge_writes`). Either dev flag puts the daemon in **dev mode** (E72.13 / #3500, next section): its host-dispatch spawn marker refuses every caller, `/healthz` advertises `dev_mode: true`, and every prompt response carries `forge_writes: "deny"`.

## Dev-mode spawn refusal + `FISHHAWK_FORGE_WRITES` (E72.13 / #3500)

The preview binds `localhost:8090`, so its `/mcp` route and its `POST /v0/runs/{run_id}/stages/{stage_id}/host-dispatch` spawn marker are reachable from the sandbox — and a runner spawned from the preview pushes branches and opens PRs on the REAL forge with the operator's credentials, which is the #3500 escape. Three fail-closed layers close it, none depending on HOW the acceptance agent obtained a credential:

- **Server-side (authoritative).** A `fishhawkd` with either dev surface mounted (`FISHHAWKD_DEV_FIXTURES=1` / `FISHHAWKD_DEV_STUB_FORGE=1` — exactly what `scripts/dev preview` sets) is in dev mode. Its host-dispatch marker refuses EVERY caller — anonymous, an `fhm_` token, a `write:runs` operator token alike — with `403 host_dispatch_refused_dev_mode` (details `{reason: "dev_mode", dev_surfaces: [...]}`), checked before the auth ladder, and appends a `host_dispatch_refused` audit row to the run chain. All four MCP host-spawn verbs (`fishhawk_run_stage` / `dispatch_stage` / `run_children` / `drive_run`, the embedded `/mcp` route included) call that marker fail-closed before `cmd.Start`, so no runner is spawned. `/healthz` advertises `dev_mode: true`; every prompt response carries `forge_writes: "deny"`.
- **Runner-side.** A runner refuses pre-spawn (`runner_failed`, reason `forge_writes_denied`, category C — before any agent invocation, branch push, PR open or corpus push) when ANY of its env carrying `FISHHAWK_FORGE_WRITES=deny`, the fetched prompt carrying `forge_writes: "deny"`, or its backend's `/healthz` advertising `dev_mode: true` (probed once pre-spawn on both the `--fetch-prompt` and `--prompt-file` launch paths, so a direct launch that fetches nothing is covered; unreachable / non-JSON answers fail OPEN — E72.16 / #3510) holds. The acceptance invocation env ALWAYS carries `FISHHAWK_FORGE_WRITES=deny` (a fixed `acceptenv` injection; a `FISHHAWK_ACCEPTANCE_ENV_FISHHAWK_FORGE_WRITES` passthrough is refused), so every descendant runner the agent could spawn inherits the deny; `scripts/dev preview` sets the same variable on the preview daemon's serve line so runners its embedded `/mcp` verbs spawn inherit it too. Contract: `runner/README.md` § "Forge-writes gate".
- **Sandbox egress (defence in depth).** The egress proxy denies, on any admitted host, the plain-HTTP verbs that mint a run, spawn a runner or mint a token (`POST /v0/runs`, host-dispatch, auto-drive, campaign start/run/resume, `POST /v0/tokens`, `/v0/tokens/login`, and `POST /mcp` whose `Mcp-Name` names a spawn tool). Read it honestly: Go clients never proxy loopback targets and the `Mcp-Name` header is client-supplied, so this binds curl-shaped clients only — `runner/internal/egressproxy/README.md` states both bypasses.

For the acceptance agent this means: the preview's spawn verbs are NOT a drivable surface. A criterion that would need a real runner spawned from the preview is `skipped` with the refusal as evidence, never `failed`, and `403 host_dispatch_refused_dev_mode` on the preview is the expected, correct answer — not a defect in the change under test.

Long-form contract (state model, served API subsets, the in-process transport, faults): `backend/internal/forge/stub/README.md`. Route contract: `docs/api/v0.md` § "Stub forge (preview only)". The acceptance prompt's `### Stub forge` section (`backend/internal/prompt/README.md`) states the same rules to the validator.

### OAuth authorization server on the preview (E66.36 / #2473)

`scripts/dev preview` forwards exactly three preview-safe `FISHHAWKD_OAUTH_*`
keys (`FISHHAWKD_OAUTH_ISSUER`, `FISHHAWKD_OAUTH_RESOURCE`,
`FISHHAWKD_OAUTH_REQUIRE_LOOPBACK`) from the operator's `.env` onto the
preview's serve exec line — never a credential-bearing key. The AS is
enabled iff the operator's `.env` carries `FISHHAWKD_OAUTH_ISSUER`; a preview
started without it answers every `/v0/oauth/*` route with `503
oauth_as_unconfigured`, which is a target-capability skip, not a code
failure.

When the AS is enabled, drive the four routes on the **preview's own host**
(`localhost:8090`) directly rather than following the origins the metadata
document advertises — those are the operator's TLS front-end issuer (e.g.
`https://localhost:8443`), which the sandbox's default-deny egress would
refuse. The expected non-503 response per route is: `GET
/.well-known/oauth-authorization-server` → 200 (metadata); the protected
resource metadata route → 200 (PRM); `POST /v0/oauth/authorize` → a 4xx from
the request-validation ladder (malformed/missing parameters, unknown
client, …, never 503); `POST /v0/oauth/token` → a 4xx (invalid grant, unknown
client, …, never 503). Consent and code-binding criteria still need an
authenticated session the sandbox cannot obtain, and stay
`requires_live_validation`.

## Replayable scenario corpus (E72.4 / #3328)

On a reported `passed` verdict, a drivable criterion that still passes after the target check is eligible for persistence as a scenario under `acceptance/scenarios/issue-<N>/<criterion-id>.yaml` (id `scenario:issue-<N>/<criterion-id>`, origin `{issue, pr, run_id, head_sha, recorded_at}` — `pr: 0` means UNKNOWN, never the issue number) for replay against later preview heads. The runner processes the corpus in this order.

- **Prompt-served inputs.** The acceptance prompt response carries `acceptance_run_branch`, `acceptance_pull_request_number`, `acceptance_issue_number`, `acceptance_criteria` and the FULL `acceptance_retired_scenarios` entries (`{id, reason, run_id, pr, retired_at}`). The runner never derives any of these from prose.
- **Drop reporter armed at the fetch.** When retirements are served, a deferred reporter is armed from the PARSED wire response — the instant `FetchPrompt` succeeds, BEFORE the prompt temp file is created and before the version-skew check, the target gate and `provisionAcceptanceTree` (#3396: the prompt-file I/O window is covered; a network failure delivered nothing and arms nothing) — and disarmed ONLY by a successful `acceptance_scenarios_pushed` report (or by proving every served id already sits in `retired.yaml` at HEAD). Every other exit ships outcome `acceptance_scenario_retirement_dropped {retired, reason}` best-effort; the reason names the exit path (`fetch_prompt_failed`, `stage_exited_before_persist`, `acceptance_scenario_removed_without_retirement`, `acceptance_verdict_invalid`, `persist_skipped:no_run_branch`, `persist_refused:dirty_before_write: …`, `persist_refused:symlinked_corpus_path: …`, `persist_failed:scenario_write: …`, `persist_failed:push: …`, `push_report_failed: …`). The backend writes the same category itself, with reason `approval_chain_unreadable` and an EMPTY `retired` list, when the dispatch prompt's approval-chain read fails (the retirements that read would have named are not served that fetch; criteria still fail open) — see the event vocabulary below. A run CANCELLED before its acceptance stage ever fetched the retirements (`POST /v0/runs/{id}/cancel`, either budget tripwire, or a pull request closed without merge) has no runner to report anything, so the backend's cancel sinks write the row themselves with reason `run_cancelled_before_acceptance`, the FULL `retired` entries and a `cancel_source` (#3389; skipped once the acceptance stage is `running` or terminal, where this reporter owns it). Residual, stated: a runner SIGKILLed between the fetch and the deferred report emits nothing.
- **Removal guard (pre-spawn, category-B).** `git diff --name-status --no-renames <merge-base>..HEAD -- acceptance/scenarios/` in the provisioned tree: any status other than a pure addition (`A`) — DELETED, MODIFIED, or TYPE-CHANGED (`T`: the YAML replaced by a symlink, which would otherwise make `scenario.Load` fail and skip replay wholesale) — of a scenario whose id is in neither `retired.yaml@HEAD` nor the served retirements fails `acceptance_scenario_removed_without_retirement`; a `retired.yaml` entry new at HEAD whose id is not among this run's approved retirements fails `acceptance_scenario_retirement_unledgered`. `--no-renames` is load-bearing — rename detection pairs a deletion with a similar new file and would hide it. An unresolvable merge base emits `acceptance_scenario_guard_unresolved` and proceeds.
- **Corpus load + prompt section.** `loadReplayCorpus` reads the corpus and ledger from the provisioned tree, excludes ledger ∪ served retirements, samples with the run id as seed (`FISHHAWK_ACCEPTANCE_REPLAY_MAX_SCENARIOS`, default 25, `0` disables; `FISHHAWK_ACCEPTANCE_REPLAY_TIME_CAP_SECS`, default 600), appends the `### Regression corpus` section to the prompt and re-reads it into the invocation. That section also instructs the agent that every `steps_taken` — for a replayed scenario and for a criterion — must be a COMPLETE standalone recipe, never a back-reference to another listed scenario, because a re-record rewrites the referenced file and the referent disappears (#3412). The verdict is validated against criteria ids ∪ served scenario ids, then any target-loss rewrite is revalidated against the same IDs. The `replay` object `{cap, corpus_size, served, sampled_out, retired_excluded, seed, scenarios}` is injected AFTER validation and BEFORE redaction — only when the corpus held at least one scenario; an empty or absent corpus skips replay injection and the backend records `replay: null` (the runner log's `acceptance_replay_corpus_loaded` still carries the zero counts).
- **Persist after the ship.** After `acceptance_shipped` the runner composes scenarios from surviving passes in the full redacted report when its verdict is `passed` (skipped with `acceptance_scenario_record_skipped reason=no_issue_number` when the run has no issue trigger — the PR number is never substituted). A re-record of an existing scenario id AMENDS the prior file rather than replacing it (#3412): the richer prior `steps` recipe is kept (a `not recorded by the validator` fallback on either side never wins), the new pass supplies the whole `origin`, `statement`, `verify_hint`, `seed` and any non-empty `assertions`, and when kept prior steps displace genuine new ones the file discloses it via `steps_carried_from` so it cannot assert a fresh origin beside older steps (`acceptance_scenario_amended {steps_kept}`; an undecodable prior file is replaced as before, `acceptance_scenario_amend_skipped`). On either verdict the runner merges approved retirements into `retired.yaml`, preserving their reasons. After successful demotion an eligible push can update just this ledger. In that case the signed push report retains the full `retired` entries and omits `scenario_ids`. The audit records `scenario_ids: []` and `scenario_count: 0`. Only bytes the runner wrote this pass can enter the commit — the tree must be clean ANYWHERE before the first write (a planted corpus file or a hand-edited `retired.yaml` is `persist_refused dirty_before_write`, since the agent's WorkingDir is hygiene, not a filesystem boundary), a COMMITTED symlink at `acceptance/` or `acceptance/scenarios/` is `persist_refused symlinked_corpus_path: …` naming the component and one below the corpus dir (`issue-<N>/`, a leaf, `retired.yaml`) is refused inside `scenario.Write`/`WriteRetired` as `persist_failed scenario_write:`/`retired_ledger_write:` — checked by `Lstat` BEFORE anything is created, so a symlink cannot redirect a corpus write outside the tree (#3396), and afterwards exactly the written paths are staged by name, never `add -A` over the directory (anything else dirty is `persist_refused dirty_unwritten`); the commit is made in the detached acceptance tree with the run's author and a DCO sign-off under the hardened git config, and pushed PINNED to its SHA to `acceptance_run_branch` (a plain push — a run-branch tip that moved makes it non-fast-forward and `persist_failed`). `acceptance_scenarios_pushed {branch, head_sha, base_sha, scenario_ids, retired}` is then reported. Every non-pushed outcome (`persist_skipped` no_acceptance_tree / no_run_branch / no_remote / unchanged, `persist_refused`, `persist_failed`) is best-effort: the verdict outcome never changes. Each one now ships `acceptance_scenarios_not_pushed {persist_outcome, push_attempted, reason, branch}` (#5307): `push_attempted` is true only when the push ran and errored, so it may have landed and the run-branch tip is UNCONFIRMED; the `reason` is redacted with the stage's known values and the default patterns on the runner (before the log line, the drop-reporter note and the report) and stripped, re-redacted and bounded to 1 KiB by the backend, which records one chain-only row per attempt, withheld from run-bound reads. `fishhawk_await_stage` holds the acceptance verdict release for that row or `acceptance_scenarios_pushed`, bounded by the caller deadline and a 180s window. A run-bound caller (which cannot read the not-pushed row) or an older runner (which never sends it) waits up to the full 180s on every non-push outcome, including a routine `persist_skipped`, and then releases with the outcome `unknown`; that per-await latency is an accepted cost. The structured, redacted, stripped and bounded `reason` is visible to driving agents and must be read as untrusted data. Because the scenario commit lands AFTER the verdict bound to the pre-scenario head, GitHub's "dismiss stale reviews" dismisses an existing PR approval when it lands — re-approve after the acceptance stage, the same shape as the vouch-commit dismissal.
- **Triage of a failed replay (#4873).** A failed scenario row is recorded as `acceptance_scenario_regression` and its id on `acceptance_outcome_recorded.failed_scenario_ids`. When a failed plan criterion accompanies it, triage routes class 1 (the automatic fix-up). When the scenario rows are the ONLY failed rows, triage pages class 4 and takes no transition, because a scenario-only failure cannot be told apart from an expectation a later ruling superseded on the base. The operator has two routes: if the expectation is stale, arbitrate (`fishhawk_arbitrate_acceptance` — the reason alone suffices, and the `acceptance_triage_arbitrated` entry records the failed scenario ids) and retire the scenario in `acceptance/scenarios/retired.yaml` on the default branch; if it is a genuine regression, route `fishhawk_fixup_stage` with `operator_concern` on the implement stage. That fix-up is admitted only while the review stage is parked at `awaiting_approval` (acceptance re-opens on the fix-up push); it is refused once the review stage succeeded or is terminal, and refused with a re-poll remedy while the review gate has not opened. Follow-ups: #5198.

- **Reading replay row coverage (#5115).** `acceptance_outcome_recorded.replay.served_mismatch` only says whether the runner's attribution list length matches its own `served` count; it stays `false` when the agent drops a served scenario's row. Read `coverage_mismatch` instead: `true` means `scenarios_unreported` (served scenarios with no row), `scenarios_duplicated` (rows reported more than once), `scenarios_unexpected` (scenario rows that were not served) or `unattributed_served_count` (served scenarios with no attributed id) names a gap. Each list holds at most 100 ids; a `scenarios_*_total` above the list length means it was clipped. An unreported scenario is NOT a pass and NOT a skip — it is in none of the `scenarios_*` tallies and never moves the verdict, triage or the merge gate — so the FO treats it as UNVERIFIED and says so in the merge verdict. Nothing reads `coverage_mismatch` automatically yet (an accepted gap: audit and runner log only). The runner logs the same reconciliation before the ship as `acceptance_replay_coverage` (read from the redacted verdict).

Event vocabulary added: `acceptance_scenario_retirement_reporter_armed`, `acceptance_scenario_guard_passed` / `acceptance_scenario_guard_unresolved`, `acceptance_replay_inject_failed`, `acceptance_replay_coverage {served, complete, unreported, duplicated, unexpected, unreported_count, duplicated_count, unexpected_count, unattributed_served_count}` (#5115; a list key is ABSENT when its list is empty, the counts always render) / `acceptance_replay_coverage_unreadable {detail}`, `acceptance_scenario_record_skipped`, `acceptance_scenario_amended {scenario_id, prior_run_id, prior_head_sha, steps_kept}` / `acceptance_scenario_amend_skipped {scenario_id, detail}` (#3412), `acceptance_scenarios_persisted {outcome, reason, head_sha, base_sha, branch, scenario_ids, amended_ids, retired_ids, push_attempted}` (the reason redacted, #5307), `acceptance_scenarios_pushed`, `acceptance_scenarios_push_report_failed`, `acceptance_scenarios_not_pushed_report_failed {persist_outcome, detail}` (#5307), `acceptance_scenario_retirement_persisted {how}`, `acceptance_scenario_retirement_dropped` / `_drop_reported` / `_drop_report_failed` / `_drop_unreported`; backend-side (`fishhawkd` log, #3396): `acceptance_retirements_unserved {run_id, stage_id, error}` on either prompt path, with the dispatch path also appending the `acceptance_scenario_retirement_dropped` audit row `reason=approval_chain_unreadable, retired: []`; and (#3389) `acceptance_retirements_cancel_chain_unreadable {run_id, cancel_source, error}` when a run-cancel sink's approval-chain read fails, alongside the cancel sinks' own `acceptance_scenario_retirement_dropped` row `reason=run_cancelled_before_acceptance, cancel_source=operator_cancel | run_budget_exceeded | stage_budget_exceeded | stage_cancelled`. Long-form: `runner/cmd/fishhawk-runner/README.md` § "Replayable scenario corpus"; the YAML shape and sampler: `runner/internal/scenario/README.md`.

## Least-privilege guidance

The provisioned preview runs untrusted merge-candidate code. When the preview shares infrastructure with anything you care about — most commonly a shared Postgres — scope the preview binary's credentials to a throwaway resource, never an admin credential:

- Give the preview a database role that owns **only** a throwaway `<db>_preview` database and is denied `CONNECT` to your real database.
- Reserve the admin credential for the privileged provisioning step; never hand it to the branch binary.

This repository's registered `scripts/dev preview` implements exactly this (a normalized non-superuser `fishhawk_preview` role, E31.19 / #1577); mirror the posture in a custom provision command.

**The agent cannot signal the preview (macOS, #4855).** The acceptance agent runs under the runner's Seatbelt profile, which carries signal confinement: no process in its tree can signal a process outside its own sandbox instance, so a `kill`, `pkill` or `killall` aimed at the preview, the host `fishhawkd` or another stage's processes fails `EPERM` (the #4855 incident: a `pkill` by name from the agent's shell stopped the host `fishhawkd` and the stage's own preview mid-stage). Processes the agent itself started stay killable. Tearing the preview down stays the runner's job, through the teardown hook above. Linux has no equivalent; there the agent can still signal any same-user process. Contract, empirical matrix and residuals: `runner/internal/netsandbox/README.md` § "Signal confinement".

## Worked example: docker-compose

A self-contained provision/teardown pair using Docker Compose. It builds and serves the merge candidate at `FISHHAWK_PREVIEW_SHA` and exposes `/healthz` with a matching `git_sha`.

Declare the provisioner on the acceptance stage (`target: {provisioner: compose_preview}`) and register the hooks in the runner-process env:

```sh
export FISHHAWK_ACCEPTANCE_PROVISIONER_COMPOSE_PREVIEW_CMD="docker compose -p fishhawk-preview up -d --build"
export FISHHAWK_ACCEPTANCE_PROVISIONER_COMPOSE_PREVIEW_TEARDOWN_CMD="docker compose -p fishhawk-preview down -v"
# optional: widen the budgets if the image build is slow
export FISHHAWK_ACCEPTANCE_PROVISIONER_COMPOSE_PREVIEW_TIMEOUT_SECS=600
export FISHHAWK_ACCEPTANCE_PROVISIONER_COMPOSE_PREVIEW_READY_TIMEOUT_SECS=120
```

An undeclared stage can use the same commands through the legacy `FISHHAWK_ACCEPTANCE_PREVIEW_CMD` / `_TEARDOWN_CMD` / `_TIMEOUT_SECS` / `_READY_TIMEOUT_SECS` instead. Both host families are deprecated; the replacement declares the same pair in the spec (§ Spec-declared provisioner), on a runner launched with `FISHHAWK_RUNNER_SPEC_PROVISIONERS=1` for a repository fishhawkd entitles:

```yaml
  target:
    provision:
      argv: ["docker", "compose", "-p", "fishhawk-preview", "up", "-d", "--build"]
      teardown_argv: ["docker", "compose", "-p", "fishhawk-preview", "down", "-v"]
      timeout_secs: 600
      ready_timeout_secs: 120
```

The flow below is the same for either source. Compose isolates nothing by itself (§ Trust): the compose file decides what of the host the preview reaches.

`docker-compose.yml` — the build consumes `FISHHAWK_PREVIEW_SHA` (injected by the runner) as a build arg, and the served `/healthz` echoes it back as `git_sha`:

```yaml
services:
  preview:
    build:
      context: .
      dockerfile: Dockerfile
      args:
        # FISHHAWK_PREVIEW_SHA is injected into the provision hook's env by
        # the runner; stamp it into the binary so /healthz can serve it.
        GIT_SHA: ${FISHHAWK_PREVIEW_SHA:?provision hook must receive FISHHAWK_PREVIEW_SHA}
    ports:
      # FISHHAWK_PREVIEW_TARGET_HOST is <host>:<port>; publish that port.
      - "8090:8090"
    environment:
      APP_ADDR: ":8090"
    healthcheck:
      test: ["CMD", "wget", "-qO-", "http://localhost:8090/healthz"]
      interval: 2s
      timeout: 3s
      retries: 30
```

Contract the image must satisfy for the runner's identity probe to reach `verified`:

- `GET /healthz` returns `200` with a JSON body containing `git_sha`.
- That `git_sha` is the built commit — a ≥7-character prefix of `FISHHAWK_PREVIEW_SHA` — and is **not** `-dirty`. Build from a clean checkout of the exact SHA so the stamp is the committed identity.
- The service listens on the port named in `FISHHAWK_PREVIEW_TARGET_HOST` (here `8090`, matching the first declared `egress.target_hosts` entry).

Flow at run time: the runner runs the provision command (`docker compose … up -d --build`) with `FISHHAWK_PREVIEW_SHA` in its env → polls `http://<host>:8090/healthz` every 2s → reads `git_sha`, matches it against `FISHHAWK_PREVIEW_SHA` → `verified` → watches the target across agent attempts → after the watch stops and before the verdict ships, the teardown (`docker compose … down -v`) removes the containers and volumes.

`down -v` removes the named project's volumes so no preview state persists between runs; `-p fishhawk-preview` isolates the project name so teardown targets exactly what provision created.
