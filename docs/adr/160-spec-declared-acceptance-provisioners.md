---
id: ADR-160
title: "Spec-declared acceptance provisioners, with server entitlement and runner supply"
status: accepted
date: 2026-12-03
issue: https://github.com/kuhlman-labs/fishhawk/issues/5986
supersedes: []
superseded_by: []
amends: ["ADR-086"]
applies_to: []
---

# ADR-160: Spec-declared acceptance provisioners, with server entitlement and runner supply

## Context

On 2026-12-03 the Captain directed (D14 B) that an acceptance stage's preview provisioning command be declared in the workflow spec. Today one runner host cannot provision the right preview for two repositories. The command lives in runner-host environment keyed only by a name (`FISHHAWK_ACCEPTANCE_PROVISIONER_<NAME>_CMD`, ADR-086 D4), so a host's `dev_preview` means the same command for every repository it serves. He also asked why two host-environment families exist for one hook, and put collapsing them in scope.

This reverses ADR-086 D4 and the recorded #1953 decision: "deployment-side operator config, never a workflow-spec/repo-committed surface; the agent must not be able to edit a host command". ADR-086 rejected option C, inline commands in the spec, as "an agent-editable host command running pre-containment on the runner host".

Current state (verified at `3c5eaca50`, 2026-12-03):

- **Two families, one hook.** `FISHHAWK_ACCEPTANCE_PREVIEW_CMD` / `_TEARDOWN_CMD` predate ADR-086. D4 added the named registry and kept the legacy pair for a stage with no declaration ("Absent → today's `FISHHAWK_ACCEPTANCE_PREVIEW_CMD` behaviour"), because run specs are pinned and runs admitted before a declaration must drain. Resolution order is declared name → `none` → legacy pair → `unconfigured` (`backend/internal/mcpserver/acceptance_preview.go:124`, `runner/cmd/fishhawk-runner/previewprobe.go:431`).
- **This repository declares no `target`.** `.fishhawk/workflows.yaml` resolves through the legacy pair. `scripts/dev` defaults both the legacy pair and the `dev_preview` registration into the host dispatcher's environment (`scripts/dev:3138-3144`). The interactive MCP process gets only the `FISHHAWK_ACCEPTANCE_PROVISIONER_*` family from the checkout `.env` through `fishhawk-mcp-shim` (#5885; `backend/cmd/fishhawk-mcp-shim/envfile.go:40`), not the legacy pair. So an interactive `auto_preview` on this repository resolves `legacy_env` only when the MCP registration environment carries `FISHHAWK_ACCEPTANCE_PREVIEW_CMD`, and otherwise refuses `preview_unconfigured`.
- **Where the spec comes from.** A run's spec bytes are pinned on the run row at creation and fixed for the run's life (`backend/internal/server/runs.go:1694`, `:1749`, `:2060`). There are three sources: an inline `workflow_spec` from the run's creator (required for GitLab), MCP auto-discovery from the bound `working_dir` checkout, and a forge fetch at `workflow_sha` (the webhook and scheduler paths read the default branch). No stage agent can change its run's pinned spec. The pinned spec is not guaranteed to be default-branch content: an inline or checkout spec is whatever the run's creator supplied.
- **Agent edits to the spec.** This repository's implement stages forbid `.fishhawk/**` (`.fishhawk/workflows.yaml:755`, `:1023`, `:1166`). That is this repository's configuration, and a diff check after execution, not write isolation (`runner/internal/constraint/constraint.go:164`). An agent's spec edit reaches the default branch only through a merged pull request.
- **Where the hook runs.** The runner execs the command through `sh -c` (`previewprobe.go:547`) in the dispatch `working_dir` (`runner/cmd/fishhawk-runner/main.go:1620`), or in its own cwd when none was dispatched. It does not use the run's worktree or the acceptance tree. The dispatch directory is checked only for being absolute and inside an allowed root; it can be a dirty or off-base checkout (`backend/internal/server/runs.go:1239`, `backend/internal/mcpserver/checkout_hygiene.go:14`).
- **What the hook reaches.** Its environment is the credential-stripped gate allow-list (`runner/cmd/fishhawk-runner/gateenv.go:228`). Nothing else is contained. `HOME` is kept, the checkout's untracked `.env` is readable (this repository's `scripts/dev preview` reloads it), and the host network is open. By design the hook builds and serves the merge candidate, agent-authored code, before the ADR-050 egress proxy contains anything (`docs/acceptance-preview.md` § Injected environment).
- **Spec-declared execution already exists, with different containment.** `executor.verify.command` and `diff_coverage.command` run commands from the pinned spec against a disposable checkout of the committed candidate tree. They pass through the runner's gate-isolation policy, which can select a container, a clone sandbox, host execution or refusal (`runner/cmd/fishhawk-runner/gateisolation.go:33`). Preview hooks bypass that policy and run directly on the host. The gate commands are precedent for spec-declared execution, not proof that a spec-declared preview grants no further authority.
- **On a CI runner the registry is already repository-committed.** For `runner_kind: github_actions`, the runner host's environment is the job's environment, which the repository's own `.github/workflows/*.yml` declares.
- **Placement.** A hosted control plane never executes an agent or a hook and holds no checkout (ADR-074; ADR-147 D1, D2). A hook runs where the run's runner runs. ADR-158 (#5880) covers how a tenant chooses that runner.
- **Identity.** A target whose `/healthz` reports a different `git_sha` fails the identity gate. A target that reports none is unverifiable: the gate warns and proceeds, including after the readiness budget expires (`previewprobe.go:712`).
- **Collisions.** Host-dispatched acceptance stages that ADR-094 A8 classifies as local, and that have not opted into a per-stage environment, hold `host:<label>:preview-target`. They serialize across repositories while its governing limit is 1. A stage that opts into `target.stage_environment` (ADR-115, #4019) gets a leased port block and a `FISHHAWK_STAGE_NAMESPACE` derived from its stage id, and is admitted beside other repositories' stages, subject to host capacity and its other groups.

## Options

A. **Status quo, keyed by repository.** Key the registry as `FISHHAWK_ACCEPTANCE_PROVISIONER_<REPO>_<NAME>_CMD`. This fixes the collision but keeps the command off the spec, contrary to the direction, and every host must still learn every repository's commands out of band. Rejected.

B. **The spec declares the commands; consent is split between the server and the runner.** The spec carries argv, teardown argv and budgets: repository demand. The run's pinned spec is the only command source. fishhawkd holds which repositories may run spec-declared provisioners: entitlement. Each runner states whether it executes them at all: supply. Secret values stay on the runner (ADR-086 D2). Both host-environment families are deprecated. Recommended.

C. **As B, with no host consent.** A provisioner runs on the host's own filesystem and network, outside the gate-isolation policy. On a shared host, a repository's command authors and run creators would get host execution without the host operator's consent. Rejected.

D. **A container-declared preview** (an image or compose file in the repository, which the runner starts). Strongest containment, and portable to hosted runners. It needs a contract that does not exist yet: the published port the identity probe and egress proxy reach, network mode, lifecycle, and backing services. Deferred as Direction (a).

## Recommendation

Option B, as D1 to D7.

**D1. The spec declares the provisioner.** An acceptance stage's `target` declares exactly one of `provisioner` and a new `provision` block. `target.provisioner` is no longer required within the block; a block with neither, or both, is refused. R1 to R3 for `stage_environment` apply to `provision` as they do to a name. A stage declaring `target.provision` must resolve exactly one egress target host; both validators refuse any other count, at the stage's `target/provision`.

```yaml
target:
  provision:
    argv: ["scripts/dev", "preview"]                # required, non-empty
    teardown_argv: ["scripts/dev", "preview-down"]  # optional
    timeout_secs: 900        # optional; the provision budget, also bounding teardown
    ready_timeout_secs: 300  # optional; the readiness budget
```

- **Argv, not a shell string.** The runner execs `argv` directly, with no `sh -c`. A repository that wants a shell writes `["sh", "-c", "…"]` itself. Each element is a non-empty string; the total size is capped at 4 KiB at validation.
- **Inputs through the environment only.** The SHA, target host and per-stage port base reach the hook as today: `FISHHAWK_PREVIEW_SHA`, `FISHHAWK_PREVIEW_TARGET_HOST`, and the `FISHHAWK_STAGE_*` variables of an opted-in stage. Argv is not templated.
- **Defaults** for the two budgets are today's legacy defaults.

**D2. The command text is pinned; its execution is trusted host code.** This is the answer to #1953.

1. **Text.** The runner executes only argv the backend serves from the run's pinned spec (`runs.workflow_spec`) on the acceptance prompt response. Neither the candidate tree nor runner environment can supply or change it, and no stage agent can change the spec already pinned on its own run.
2. **Authorship.** Repository review and merge policy governs commands admitted from merged default-branch content, as it does for `verify.command`. Inline specs, checkout-discovered specs (the working-tree bytes of the dispatch checkout) and specs fetched at other refs can carry agent-authored commands without that review. This record trusts authorized run creators for enabled repositories; it does not establish human approval of their commands. It adds no validator rule. Spec-edit diagnostics are Direction (f), and provenance enforcement is Direction (b).
3. **Working directory.** Provision and teardown use the dispatch `working_dir`; the runner does not switch them to its separately provisioned acceptance tree. Before either hook executes, the runner checks that the directory is a git checkout whose `origin` remote names the run's repository path (`owner/name`, case-folded; the forge host is not compared until ADR-105 gives the run record one). A missing directory, or a mismatch, fails pre-spawn, category C, reason `acceptance_provisioner_checkout_mismatch`. A runner dispatched with no `working_dir` refuses a spec-declared provisioner the same way. A relative `argv[0]` containing a slash resolves against that directory, an absolute path stays absolute, and a bare name resolves through the runner's `PATH`. Matching `origin` detects a misbound checkout. It does not authenticate the checkout's contents or exclude candidate content: the remote configuration and the scripts are both mutable, and D3's consent covers that risk.
4. **Reach.** The hook contract is unchanged: the credential-stripped gate environment, its own process group, the timeout with a group kill, and teardown detached from cancellation and bounded (`docs/acceptance-preview.md` § The two hooks). These remove inherited secret variables and bound execution. They provide no filesystem or network isolation. A hook can read what the runner's OS user can read, including the checkout's `.env` and credentials under `HOME`, and a failing hook's output tail is recorded. ADR-086 D2's credential scoping does not restrict those reads.
5. **Identity.** For a stage declaring `target.provision`, an unverifiable probe fails pre-spawn, category C, reason `acceptance_target_unverifiable`. A repository that declares its own provisioner serves `git_sha` on `/healthz`. A named provisioner and `none` keep today's warn-and-proceed.
6. **Logging.** The resolution logs the source and never the argv, as today.

Residual, stated: a caller authorized to create a run can supply inline or working-tree spec bytes and so choose the provisioner command for a repository D3 enables. On a host that contains verify commands, that is direct host execution the caller did not have before. Pinning prevents later replacement of the bytes; it does not establish their authorship or approval. Default-branch provenance is Direction (b).

**D3. Consent has two parts: server entitlement and runner supply.** Repository-keyed policy lives in fishhawkd, not in runner environment. A spec-declared provisioner executes only when both parts allow it.

- **Entitlement (fishhawkd).** fishhawkd authorizes spec-declared provisioning per repository. On a single-account deployment the source is server configuration, `FISHHAWKD_ACCEPTANCE_SPEC_PROVISIONER_REPOS`: a comma-separated list of repository names, parsed as `FISHHAWKD_SCHEDULER_REPOS` is (`owner/name`; a malformed entry fails server start). An entry matches when it equals the run record's `repo` after case folding. When ADR-105's resolver ships, these entries resolve through it as an authority-bearing read (ADR-105 D3: a superseded or stale name claim is re-verified at the forge before the entitlement answers); this record adds no identity model of its own. There is no wildcard. Unset or empty authorizes none. The variable is fishhawkd launch configuration. Where fishhawkd is launched from a checkout `.env`, as `scripts/dev` does, that file is the entitlement's source and shares its exposure with every other `FISHHAWKD_*` control: a process running as the host's OS user can edit it, and the edit takes effect at the next server start. fishhawkd evaluates entitlement against the run record's repository when it builds the acceptance prompt, never against spec text or runner arguments. A stage declaring `target.provision` for a repository that is not entitled fails, category C, reason `acceptance_provisioner_not_enabled`, naming the repository and the variable. The MCP dispatch surfaces read the same verdict before spawning a runner.
- **Supply (runner).** A runner executes spec-declared provisioners only when its operator turns them on with one boolean in operator-controlled runner launch configuration. Its medium follows the configuration-ownership record; until that record names one it is `FISHHAWK_RUNNER_SPEC_PROVISIONERS=1`. It is not repository-keyed. It advertises D7's capability only when it is on. Importing it from a checkout `.env` is outside this decision; the shim and `scripts/dev` keep the launcher's value and never let checkout configuration supply or overwrite it.
- **What it means.** Entitlement is consent to execute the provisioner of any run recorded against that repository, on any runner that supplies the capability. It carries no command. For a forge-fetched default-branch spec that is the repository's committed command. For an inline or checkout spec it is whatever the run's creator pinned, so the consent is as narrow as run-create authority on that repository (Direction (b)). Name-keyed entitlement can be inherited by a different repository created under the configured name, and until ADR-105's resolver ships a repository with the same `owner/name` on another forge the deployment serves matches too. ADR-105 integration must use its authority-bearing resolver, including freshness checks, but resolving the configured name to its current holder does not itself bind consent to the previous holder's immutable identity. This record accepts name-based consent; eliminating that inheritance requires an explicit identity-bound entitlement migration.
- **Hosted.** Hosted entitlement, as account or repository policy, is Direction (c). ADR-158's runner-placement policy does not itself authorize provisioner execution.

**D4. One command source; both host families deprecated.** Resolution for an acceptance stage becomes:

| Declaration | Source | Logged `source` |
|---|---|---|
| `target.provision` | the pinned spec | `spec_argv` |
| `target.provisioner: none` | nothing is provisioned; the identity gate still probes | `none` |
| `target.provisioner: <name>` | the host registry `FISHHAWK_ACCEPTANCE_PROVISIONER_<NAME>_*` (**deprecated**) | `spec` (unchanged) |
| absent | the legacy `FISHHAWK_ACCEPTANCE_PREVIEW_*` pair (**deprecated**) | `legacy_env`, else `unconfigured` |

- `target.provision` ignores both host families. `none` executes neither. A name reads only its registry entry and ignores the legacy pair. An absent declaration uses the legacy pair when set. A declared source never falls back after a refusal or a failure. Shadowing diagnostics name the ignored variables, never their values.
- Each resolution through a deprecated source by a runner dispatched with a `working_dir` logs `acceptance_provisioner_deprecated_source`, naming the replacement. `fishhawk_doctor` warns when a host that dispatches local runners sets either family. A CI runner logs nothing: the named registry stays its supported source until Direction (e).
- **Deprecation, not removal.** An operator may unset a host's legacy pair after migrating every repository that host serves and draining the runs that depend on it. Removing either family from the product needs a later decision covering future admissions, historical specs, retries and recovery, and mixed deployments: Direction (d).

This makes the spec the one place a repository declares its provisioner, and begins the migration off both host families.

**D5. Collisions use the existing admission and isolation.** No new mechanism.

- Fixed-target stages keep the admission described in Context. A target reporting a different head fails the identity gate. On a `target.provision` stage an unverifiable target also fails (D2 item 5). A named or `none` stage whose target reports no `git_sha` can still be validated against another repository's stale preview, as today.
- A stage that opts into `target.stage_environment` with `target.provision` is admitted beside other repositories' stages. `FISHHAWK_STAGE_NAMESPACE` derives from the stage id, so it is unique across repositories; the project prefixes every database, container, pid file and worktree name with it, as ADR-115 already requires.
- The documentation recommends `stage_environment` for host-local resources on shared hosts. Other shared environments still need ADR-115 A3's coordination; this record adds none. Existing declaration groups do not cover an environment shared across both repositories and hosts.

**D6. Placement follows the runner.** A spec-declared provisioner runs only in the runner that runs the acceptance stage. The control plane validates, stores and serves the argv, and never executes it. A hosted control plane never reads a run's `working_dir` (ADR-147 D2). A CI runner has no dispatch `working_dir`, so D2 item 3 refuses there; spec-declared provisioning on CI runners is Direction (e).

**D7. Old and unwilling runners fail closed.** A runner that implements D1 to D3 and whose operator turned on D3's supply advertises a `spec-provisioner` capability on the `X-Fishhawk-Runner-Capabilities` handshake. fishhawkd refuses the acceptance prompt fetch for a stage declaring `target.provision` from a runner that does not advertise it: 409 `spec_provisioner_capability_missing`, naming both causes, failing the stage category C. The capability refusal is evaluated before D3's entitlement, as the `stage-environment` arm is. This mirrors `stage-environment` (`backend/internal/server/prompt.go:1760`). Without it, an older runner would ignore the new block and follow its undeclared-stage path: run the host's legacy pair when set, or probe without provisioning.

### Directions (not decided)

- **(a) Container-declared previews.** An image or compose reference the runner starts, with a declared published port, network mode and backing services. It would replace the host command for repositories that can containerize, and is the natural hosted-runner form.
- **(b) Default-branch provenance for command-bearing specs.** Record each run's spec provenance at creation (`default_branch`, `ref`, `inline`, `checkout`), and refuse to execute `verify.command`, `diff_coverage.command` or `target.provision` from a spec that is not default-branch content, or require an operator-held scope to pin one.
- **(c) Hosted entitlement.** D3's entitlement as account or repository policy held in the control plane's database, for deployments serving more than one account.
- **(d) Retire the host families.** Remove the legacy pair, and `target.provisioner: <name>` with its registry at a workflow major.
- **(e) CI runners.** Which checkout a `github_actions` or `gitlab_ci` job runs a spec-declared provisioner in, and how the runner proves it is the run's repository and not the candidate tree.
- **(f) Spec-edit diagnostics.** A validator or lint that reports workflows whose implement stages may edit command-bearing configuration. It must define inheritance, glob semantics, alternate spec files and invoked scripts. It is neither isolation nor proof of review.

## Decision

**Accepted 2026-12-03** by the Captain (1 of 1; manual ratification path, the ADR-113 D2 verb is not yet built; approver, errata and hashes in the ratification comment). **Option B**, i.e. D1 to D7 as stated in the Recommendation, with reviewer-supplied errata (claude-fable-5-2 and gpt-6-astra round-3 findings, E1 to E7) accepted by the Captain at ratification. A repository declares its acceptance provisioner in the spec; fishhawkd holds the per-repository entitlement and each runner states whether it executes spec-declared provisioners at all; both host-environment families are deprecated. The entitlement's launch-configuration exposure is disclosed, not blocked in the launcher. Container-declared previews stay Direction (a), to be taken up when hosted deployments are prepared for beta. The Directions are not decided.

## Consequences

- **Spec change.** `target.provision` is an additive, optional workflow-v2 field, and `target.provisioner` becomes optional within `target`: no major bump. It touches the canonical schema and `scripts/sync-schemas`, both validators (the backend typed structs with `DisallowUnknownFields`, and the CLI raw-map checks), `docs/spec/workflow-v2.md` § "Acceptance target (target)" (`TestMissingSchemaFieldNames`), and the generated site reference (`scripts/gen-site-reference`).
- **Wire.** The argv, teardown argv, budgets and the repository path the checkout check compares cross backend → runner on the acceptance prompt response, which needs a `backend/internal/wirecontract` manifest update and a golden.
- **Server.** The D3 entitlement check at prompt build, `FISHHAWKD_ACCEPTANCE_SPEC_PROVISIONER_REPOS`, its verdict on the stage read for the MCP surfaces, and the D7 refusal.
- **Runner.** Direct exec of argv, the checkout check, the D3 supply switch, the `spec_argv` source value, `acceptance_target_unverifiable`, the deprecation log and the D7 capability.
- **MCP.** `acceptance_preview.go` resolves `target.provision`, the checkout check and the entitlement verdict before spawning, and refuses when the runner it would spawn has the supply switch off, and its `run_preview` actions name the spec field. `scripts/dev` sets the runner supply switch for the host dispatcher from launcher configuration; the shim's sourcing of the registry family becomes transitional.
- **This repository.** An operator-authored `.fishhawk/workflows.yaml` change declares `target.provision` with `scripts/dev preview` / `preview-down`. It lands after every local runner advertises `spec-provisioner` and the local fishhawkd entitles the repository. Runs pinned before it keep the legacy pair until they drain. Once they have, `scripts/dev` stops defaulting `FISHHAWK_ACCEPTANCE_PREVIEW_*` and the `DEV_PREVIEW` registration into the host dispatcher.
- **Rollback** must drain or cancel every run pinned to a spec declaring `target.provision`: a reverted backend's schema rejects the field.
- **Documentation.** `docs/acceptance-preview.md` (its Scope and Trust paragraphs state #1953 as current and are rewritten), `runner/README.md` § Acceptance, `backend/internal/mcpserver/README.md`, `docs/ARCHITECTURE.md` §10 pointer rows, and the site guide #3799.
- **ADR-086** keeps D1 to D3 and D5. Its D4 and its rejection of option C are amended by this record. This reverses #1953's command-source restriction. D3 is explicit consent to host execution by an entitled repository's command authors and its authorized run creators. It does not establish that agents cannot author commands, or that one enabled repository cannot reach another repository's files or credentials on the same host.
- Residuals, stated:
  - On a host where fishhawkd and the runner share an OS user, the two halves of D3 are not independent: host code that can write fishhawkd's launch configuration can entitle a repository at the next restart.
  - Consent is not containment. An enabled repository's provisioner runs with the host's filesystem and network, as a registered command does today.
  - The previewed application the hook starts also reaches the host network and local services. ADR-050's egress containment applies to the acceptance agent, not to the hook or the preview.
  - Until Direction (a), an operator-trusted hook can contain the previewed application in appropriately restricted containers. Invoking `docker compose` alone guarantees nothing: the host hook stays unrestricted, and the container configuration decides what of the host it reaches.
  - A failing hook's output tail may echo its argv or files it read, as today. Never put a secret in argv; reach it through environment indirection.
- **Record metadata.** amends: ["ADR-086"]; supersedes: []; applies_to: []
