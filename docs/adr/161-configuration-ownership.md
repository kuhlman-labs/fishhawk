---
id: ADR-161
title: "Configuration ownership: repository demand in the spec, runner supply, tenant entitlement"
status: accepted
date: 2026-12-03
issue: https://github.com/kuhlman-labs/fishhawk/issues/5994
supersedes: []
superseded_by: []
amends: ["ADR-063", "ADR-154"]
applies_to: []
---

# ADR-161: Configuration ownership: repository demand in the spec, runner supply, tenant entitlement

## Context

On 2026-12-03 the Captain set a principle (D15 A):

> All repo-specific configuration needs to live in the workflow spec (`.fishhawk/`). Env vars are fine for fishhawkd server-specific configuration. The trickier part is host capacity: env vars are fine while everything runs locally, but we need to think about how we do this in a hosted environment as well.

The trigger was the acceptance preview provisioner. Its command lived only in runner-host environment (`FISHHAWK_ACCEPTANCE_PROVISIONER_<NAME>_CMD`, ADR-086 D4). Repositories can select different registered names, but a shared name resolves to one host-wide command, and every host must learn each repository's command out of band. ADR-160 (#5986) replaces it with a spec field and splits consent between fishhawkd and the runner. This record states the general rule behind that case.

**What is already decided.**
- **ADR-110 rule 1.** A repository-specific value, "its verify command and its knobs" among them, is declared on a repository configuration surface. "Deployment configuration and credentials stay where ADR-072/074/075 put them" (`docs/adr/110-repository-agnostic-product-features.md:58-64`). The rule governs product surfaces; it does not say which runner-host values are deployment configuration.
- **ADR-154 D1.** For concurrency limits, the workflow owns repository policy and the execution environment owns its resource and target limits. D3 reports which side governed.
- **ADR-094 A1 item 6, A5, A6; ADR-104 A3, A4.** A host's limits are declared by one declarer per (account, host label) on the authenticated dispatcher heartbeat. A repository spec cannot size a host-scoped group.
- **ADR-088.** Gate services are a closed `gate_container.services` schema in the spec. Service images follow the gate image policy, and per-service memory sits under a runner ceiling. `FISHHAWK_GATE_SERVICES=postgres` becomes its built-in entry, and "the spec can never set gate env" (`docs/adr/088-declarative-gate-services.md:53-64`, `:92`). It is unbuilt (#4043).
- **ADR-063 #2136.** Gate image precedence is stage, then workflow, then `FISHHAWK_GATE_IMAGE`, then the clone fallback. A declaration the selected path cannot honour runs the host fallback in `local` and `self-hosted` (`docs/adr/063-isolate-untrusted-gate-command-execution.md:141`, `:146`).

**Related records this one is consistent with.**
- **ADR-158 (#5880).** Runner placement as account policy: an account default, an allow-list and per-repository overrides, set by an account admin and audited. On a single-account deployment the existing flags seed it (D5).
- **ADR-160 (#5986).**
  - D3: entitlement to run a spec-declared provisioner is per repository in fishhawkd, seeded on a single-account deployment from `FISHHAWKD_ACCEPTANCE_SPEC_PROVISIONER_REPOS`. Supply is one runner switch.
  - D7: the runner advertises the `spec-provisioner` capability on `X-Fishhawk-Runner-Capabilities`, and fishhawkd refuses the prompt fetch with 409 without it.
  - D4: a declared source never falls back after a refusal or a failure.
  - D3 leaves the medium of the runner's supply switch to this record.

**What is not decided.** No rule says which owner a configuration value gets, so values have landed on whatever surface was nearest. Appendix A classifies every `FISHHAWK_*` and `FISHHAWKD_*` name in non-test Go under `backend/`, `runner/` and `cli/`, and fishhawkd's flags. 20 names or prefix families are repository demand held on a host-global surface. Examples:
- **Gate resource bounds.** `FISHHAWK_GATE_MEMORY` / `_CPUS` (#5663; `runner/cmd/fishhawk-runner/gateisolation.go:568`, `:572`) set one `--memory` / `--cpus` for every repository's gate containers.
  - How much a gate needs is demand: this repository's overlapped verify measured a 10.3 GiB peak (`docs/deploy/self-hosted.md` § "Gate container bounds").
  - How much a host grants one gate is supply.
  - Admission reads neither.
- **Test-lane mode.** The runner pins `FISHHAWK_TEST_OVERLAP` into every gate on every path (`gateisolation.go:578`, `:707`). Only this repository's `scripts/test` reads it.
- **Server-side demand.**
  - `FISHHAWKD_WORKMGMT_CONVENTIONS` is "served for every repo" (`backend/cmd/fishhawkd/serve.go:2059`).
  - `FISHHAWKD_CAMPAIGN_DRIVER_WORKFLOW_ID` and a non-empty `_REF` pick one workflow and one ref for every repository's campaigns (`serve.go:2144`, `:2147`).
- **A server value that replaces demand.** `FISHHAWKD_BUDGET_LIMIT_OVERRIDE_USD` replaces every repository's spec `budgets[].limit_usd` in advisory budget display and alerting (`serve.go:2436`). It exists because the implement stage may not edit `.fishhawk/workflows.yaml`.

**Constraints from hosted operation.**
- A hosted control plane never executes an agent or a hook, holds no checkout and never reads a run's `working_dir` (ADR-074; ADR-147 D1, D2).
- The host dispatcher declares on a heartbeat. Which process declares for a hosted pull backend is open (ADR-154 Directions, "Hosted capacity"). Push backends (`github_actions`, `gitlab_ci`) do not declare: the repository's own CI configuration chooses their machine, and host-scoped groups are inert there (`docs/spec/workflow-v2.schema.json:479`).
- A run's spec is pinned on the run row at creation. It is not necessarily default-branch content: the run's creator can supply it inline or from the bound checkout (ADR-160 Context).

## Options

- **A. Everything in the workflow spec.** One place to read. A host's size and a tenant's caps are not the repository's to choose, and a spec value sizing a shared host group reverses ADR-094 A1 item 6. ADR-154 rejected this for concurrency (its Option A).
- **B. Case by case, as today.** No new rule. Each knob keeps whichever surface it landed on, and two repositories on one host keep sharing host-global demand values.
- **C. Four owners, classified by authority, with fixed composition (recommended).**
  - Every value has exactly one owner, and a value two owners both need is split.
  - Supply and entitlement bound demand and never rewrite it.
  - New execution outside containment needs host consent through ADR-160 (#5986)'s mechanisms.

## Recommendation

Option C, as D1 to D7.

**D1. Four owners, classified by authority.**

| Owner | Authority it represents | Surface | Who sets it |
|---|---|---|---|
| **Tenant entitlement** | what an account admin authorizes or caps, including per-repository grants and restrictions | server-held account policy (D5) | a human account admin |
| **Runner supply** | what a host or runner process offers, or will agree to execute | the runner's launcher configuration (D4) | the runner's operator |
| **Repository demand** | the behaviour a repository requests, and its correctness policy | a `.fishhawk/` surface, under that surface's existing resolution and snapshot rules | whoever authors the spec the reader uses: the default branch, or the run's pinned snapshot, which a run creator can supply |
| **Server configuration** | how the control plane operates | fishhawkd flags and `FISHHAWKD_*` environment | the deployment operator |

- **The test, in order.**
  1. Does the value state what the account administrator authorizes or caps for the account's repositories and runs, independently of which runner executes them? Then it is entitlement, including per-repository grants and restrictions.
  2. Otherwise, does it state what an execution environment offers, or its operator's restrictions on execution, credentials or reach, whichever account or repository asks? Then it is supply, including restrictions applied per repository.
  3. Otherwise, would two repositories served by one host and one account need different values? Then it is demand.
  4. Otherwise it is server configuration. That includes a deployment default that applies only when no other owner set a value.

  The repository's author chooses neither entitlement nor supply. A setting that combines two authorities is split first, and the test is applied to each part.
- **A setting that combines two authorities is split** into separate inputs. One variable never carries two owners. `FISHHAWK_GATE_MEMORY` combines what a gate needs (demand) with the most a host grants one gate (supply). D6 splits it.
- **Server configuration holds no repository-keyed value,** except an entitlement seed under D5.
- **Outside this record:**
  - **Secret values.** Acceptance target credentials follow ADR-086 D2. Other credentials keep their owning contracts.
  - **Client configuration.** Which deployment a client talks to, and with what credential: `FISHHAWK_API_TOKEN`, `_BACKEND_URL`, `_TOKEN`, `_OAUTH_CLIENT_ID`.
  - **Plumbing.** Data Fishhawk supplies to its own child processes: run and stage identity, per-stage tokens and nonces, and derived values such as `FISHHAWK_TEST_P`. Also test hooks and development toggles. An operator-read switch is not plumbing: it is configuration and has an owner.
- **Relation to ADR-110.** ADR-110 rule 1 governs product surfaces and leaves deployment configuration in place. D1 adds the rule for deployment surfaces: a runner-host or MCP-process variable whose correct value is repository demand is migrated under D6. Reviewers apply D1 where they apply ADR-110 rule 6.

**D2. Supply and entitlement bound demand; they never rewrite it.**
1. **Each owner resolves first.** A demand resolves through its field's documented inheritance and default. During D6's migration it can also resolve through a retained host fallback, recorded with source `host_fallback`. Each bound resolves through its owner's existing ladder. ADR-094 A5 and A6, ADR-100's controller, ADR-154 D2 and D3, and the implement shorthand are unchanged. This record adds no inheritance level, and `host_fallback` is a demand source separate from ADR-154 D3's limit-source vocabulary.
2. **Ceilings clamp.** A limit, depth or cap composes with the bounds that apply to it as their minimum. It never raises the demand. Only comparable bounds compose: the same resource, unit, accounting scope and period, with documented "unlimited" and absent values normalized first. A per-repository clamp does not enforce an account-wide quota. That needs account-wide accounting (Direction (a)).
3. **Requirements refuse.** For something a stage needs in order to run correctly, such as a resource amount, a capability, a backend or an execution grant, the bound is satisfied or the operation is refused. It is never clamped. Each field's contract states whether it is a ceiling or a requirement. A fallback a decided record defines is unchanged. ADR-063's unhonoured-declaration fallback in `local` and `self-hosted`, recorded as `declared_unhonored`, is one.
4. **No owner replaces another's value.** Server configuration and supply never replace a demand. A fishhawkd setting that does is deprecated under D6 and replaces nothing once removed.
5. **No fallback after a refusal.** For every source this record adds, a declared source never falls back to another after a refusal or a failure (ADR-160 D4).
6. **Refusal point and content.**
   - The refusal comes before the operation whose requirement is unsatisfied.
   - Checks that do not depend on candidate content run before agent execution where they can. Candidate-dependent checks, such as a gate image build, run before the affected gate or build.
   - A refusal before run creation uses that admission API's error contract.
   - A refusal of an existing stage is category C and never reaches a fix agent.
   - A missing runner capability uses the 409 prompt-handshake contract (ADR-160 D7; `stage-environment`, `backend/internal/server/prompt.go:1760`), in ADR-160 D7's capability-before-entitlement order.
   - The diagnostic names the field path, the required capability or a safe scalar value, the governing owner and source, and a remedy. It never echoes command text, environment values or secrets. A placement remedy respects ADR-158's binding of a backend for a run's life.

**Examples.**
- A spec's gate demands 16 GiB and the runner's per-gate maximum is 8 GiB. That is a requirement, so the gate is refused before it runs. The refusal names the spec field, both sizes and the runner's maximum as their source.
- An implement stage declares `concurrency: {limit: 3}` and the host declares an implement limit of 2. That is a ceiling, so the stage admits at 2 and reports `declaration` (ADR-154 D3).

**D3. Execution-bearing demand.** Fields are classified by their effect, not their syntax. A field is execution-bearing when it changes what the runner host executes, which credentials or isolation apply, or what the run reaches. A boolean or mode can be execution-bearing. Other fields are values, which need no consent and are bounded by D2.

- **(a) Gate fields run under the runner's gate-isolation selection.** `executor.verify.command`, `diff_coverage.command`, `gate_container` and gate services run on the path the runner selects (ADR-063): a container, a clone sandbox, host execution in `local` and `self-hosted`, or refusal.
  - The selection, the profile, `FISHHAWK_GATE_IMAGE_ALLOWLIST` and `FISHHAWK_GATE_BUILD` are runner supply, and this record does not change them.
  - Where the selection is host execution, a pinned spec's gate command already runs on the host with no entitlement. That is ADR-063's stated posture for those profiles.
  - ADR-088 bounds declared gate services by the runner's image policy and resource ceiling.
- **(b) New execution outside that selection needs feature-specific consent.** A field the runner executes on the host by design, outside the gate-isolation selection, needs both a server entitlement and a runner capability, each scoped to that feature. It may reuse ADR-160 (#5986)'s entitlement check and capability handshake (D3, D7). `spec-provisioner` and its repository entitlement authorize only `target.provision`. Each new feature names its own entitlement scope, capability and refusal.
- **(c) Moving a value into the spec does not widen its reach.** A new declaration never overrides runner identity, credential isolation, proxy routing, fixed service bindings or containment controls. This record authorizes no new mount type, host path or process environment. Spec-declared process environment is Direction (e).
- **Residuals.**
  - The pinned spec can be inline or checkout content, not reviewed default-branch content (ADR-160 D2 item 2). Default-branch provenance (ADR-160 Direction (b)) applies to every execution-bearing field.
  - `egress.target_hosts` is reach the spec chooses. The ADR-050 proxy enforces the spec's list, and no runner-side list bounds it. The dispatch verb and the runner also probe the first entry directly from their own host (`backend/internal/mcpserver/acceptance_target.go:17-24`). On the `/mcp` route, that process is fishhawkd. A supply-side bound is Direction (f).

**D4. How a runner declares supply.** Three kinds, each with one channel.
- **Shared admission quantities.** Capacity, the implement limit and `host_group_limits` keep the authenticated dispatcher heartbeat, under ADR-094 A5 and A6. Admission resolves the declaration for the run's account and host label, whichever process launches the runner, and the executing runner need not heartbeat. An absent, stale, dropped or omitted declaration follows the ADR-094 A5/A6 and ADR-154 D2 fallbacks.
- **Process-local limits and policy.** Per-container maximums, the deployment profile, the image allow-list and the build policy. The executing runner holds them and enforces them before the affected operation. Publishing per-container maximums for admission is Direction (c).
- **Capabilities.** What a runner process can or will do: `stage-environment`, `spec-provisioner`, and future feature tokens (D6 step 1). Each process advertises them on `X-Fishhawk-Runner-Capabilities` at prompt fetch. They belong to a process, not a host: two runner configurations can share one host, and a CI runner never heartbeats.

**The medium: launcher configuration.**
- **Definition.** Launcher configuration is what the launching process holds when it starts the runner: its own environment and the flags it passes. It is never tracked repository content, and never a file under the run's worktree.
- **Execution consent.** A new input that consents to execution under D3 (b), `FISHHAWK_RUNNER_SPEC_PROVISIONERS` included, comes from the operator-supplied launcher environment. `scripts/dev` and the shim preserve its original presence and value, unset or empty included, when they import checkout configuration. A dispatch checkout, a run worktree or a candidate-controlled file cannot supply or overwrite it. The shim's checkout `.env` import list (`backend/cmd/fishhawk-mcp-shim/envfile.go:21-40`) carries two host settings and the deprecated provisioner registry family, whose sourcing ADR-160 (#5986) makes transitional. It carries no consent input and is not extended to carry one.
- **ADR-160 (#5986) D3.** This is the medium D3 leaves to this record: `FISHHAWK_RUNNER_SPEC_PROVISIONERS=1` in the operator-supplied launcher environment. An absent value, or any other value, does not enable it.
- **Untracked `.env` files.** An operator-controlled file outside those checkouts may populate the launcher environment before launch. The existing checkout `.env` imports of `scripts/dev` (`scripts/dev:3642-3646`) and the shim are compatibility behaviour for their existing inputs. They do not authorize importing a new consent input. None of these files is isolated from host code running as the same OS user, and an edit takes effect at the next start.
- **Where a number comes from** is the launcher's business: an operator's environment locally, or instance metadata in a cluster. The contract is the declaration, not its source.

**Push backends.**
- On `github_actions` and `gitlab_ci`, launcher configuration is the repository's own CI job definition. It is repository-authored, so it is not independent host consent.
- ADR-160 D6 refuses spec-declared provisioning there. Other execution keeps its existing backend contract.
- On a self-hosted CI runner shared by several repositories, every supply input is repository-authored. This record gives that host no consent gate; the CI platform's runner-group policy is the only one.

**Hosted pull runners.** A declaration governs a tenanted run only when it comes from a credential registered to that account (ADR-094 A5 item 7). What registration binds and carries, which process declares, and how its credential is minted and registered are beta-readiness work (Direction (b)).

**Slots are not resources.** Host group limits count slots per (account, label). A declared `verify=N` encodes the operator's assumption about each gate's size. It is not an aggregate physical-host limit across accounts; one host serving several accounts needs external partitioning or a further design (Direction (c)).

**D5. Tenant entitlement is account policy held by the server.**
- It is read from the run record's account and repository, never from spec text or runner input.
- Its target shape follows ADR-158 (#5880) D1–D2: an account level and an optional repository override within the account's bounds. Only a human account admin sets it, never an agent, run-bound or delegated identity, and every change is audited.
- **Single-account seeds.** On a single-account deployment, fishhawkd configuration may seed the one implicit account. A seed is the only repository-keyed server configuration D1 allows. A seed is fishhawkd launch configuration. Where fishhawkd is launched from a checkout `.env`, as `scripts/dev` does, the seed shares that file's exposure, as ADR-160 (#5986) D3 states for its entitlement: a process running as the host's OS user can edit it, and the edit takes effect at the next server start.
- **Candidates for account policy.** These are server-configuration values today (Appendix A, table A2). Each keeps its behaviour until its migration defines precedence, initialization and later updates.
- **Budgets.** An account budget cap does not exist today. A spec's `budgets` stay repository policy, and an account cap would bound them as a ceiling under D2 item 2, with account-wide accounting.
- **Hosted.** The store, its admin API and Web UI, account-scope quotas and an `entitlement` limit source are beta-readiness work for a follow-up ADR (Direction (a)).

**D6. Migrating each leaky value.** Each value in Appendix A table A1 migrates in its own implementation issue, in this order:
1. **Spec field and compatibility.** Add the demand field through the spec-change path: the canonical schema, both validators, `docs/spec/workflow-v2.md` and the generated site reference.
   - An execution-bearing field ships its consent with it (D3 (b)).
   - A requirement field (D2 item 3) ships a capability token. fishhawkd refuses the prompt fetch of a stage that declares the field from a runner that does not advertise it (409, category C), as ADR-160 D7 does.
   - A runner-enforced ceiling that must hold for correctness or authorization also ships a token and the same refusal. Only an explicitly advisory field may let an older runner proceed without one.
   - Each migration defines how support is detected and how the applied source is reported. An older runner applies its host value or its built-in default and reports no source. `host_fallback` is recorded only where legacy resolution is established; otherwise the applied source is reported as unavailable, never as honoured.
2. **The spec value wins.** The host or server variable becomes a fallback, used only when the spec is silent and recorded as `host_fallback`.
   - Each use logs `config_deprecated_source`, naming the spec field, and only where that runner can honour the field (ADR-160 D4).
   - `fishhawk_doctor` reports which deprecated variables a process sets.
   - A decided advisory or remedy that names the variable keeps its text until that value's migration amends it: ADR-094 A6 item 5 and ADR-063 #2136 for `FISHHAWK_GATE_IMAGE`, and ADR-102 A2 for `FISHHAWK_GATE_MEMORY`. Doctor does not report a variable as deprecated in the same result that advises setting it.
3. **This repository declares today's values.** An operator-authored `.fishhawk/` change declares the value its hosts apply today, so the move changes no behaviour. Any change of value is a separate, data-backed decision. The concurrency numbers wait on #5753, #5648 and post-landing data. The change lands after every runner the repository uses supports the field.
   - **Gate image.** Copying `FISHHAWK_GATE_IMAGE` into `gate_container.image` does not preserve behaviour: the environment image is exempt from declared-image policy, and a declared `image` must be registry-pullable. The fallback stays until the repository declares a supported image or build and verifies it under the existing runner policy. Any resulting change is stated explicitly, and this migration relaxes no image policy.
4. **Removal is a later decision per value.** It needs every repository a host serves migrated, and a policy for historical specs, retries, recovery and future admissions. The fallback stays for the whole rollback window. ADR-160 Direction (d) is the first such decision.
5. **Order and rollback.** fishhawkd is upgraded before any dispatcher or runner and reverted after them (ADR-094 A5). Heartbeat receivers are upgraded before senders. Reverting fishhawkd past a field's schema requires draining or cancelling every run pinned to a spec that declares it.

**Two cases differ.**
- **A value that combines two authorities** (`FISHHAWK_GATE_MEMORY`, `_CPUS`) is split. Its demand part moves to the spec under steps 1 to 5. Its supply part is a per-gate maximum in launcher configuration.
  - Until a launcher sets a new maximum, the existing variable is that maximum, and it stays a ceiling even when the spec declares demand. A demand above it is refused under D2 item 3 and never applied. An absent replacement never removes it.
  - While the spec is silent, the existing variable is still the bound applied, as today. With neither set, there is no bound, as today.
  - Where a launcher has set a maximum and neither the spec nor the existing variable states a demand, the gate is bound at the maximum. A silent spec never runs unbounded on a host that set one.
  - On a path that cannot enforce a bound (clone sandbox, clone), a declared demand is recorded as unenforced and the gate runs. `gate_bounds_ignored` stays the signal. It is not a refusal.
  - The implementing change states how gate-container and service-container bounds apply, or keeps today's per-container application.
- **A server value that replaces demand** (`FISHHAWKD_BUDGET_LIMIT_OVERRIDE_USD`) is deprecated with no successor variable. Until its removal under step 4 it keeps today's behaviour and logs `config_deprecated_source`. The remedy is a spec edit. An account cap (D5) is a separate entitlement and does not inherit the override's meaning.

ADR-088 governs gate services, and ADR-160 (#5986) D4 governs the acceptance preview families. They are listed in A1 for completeness and are not migrated again.

**D7. The rule is applied where values are added.**
- A new `FISHHAWK_*` or `FISHHAWKD_*` variable, flag or spec field states its owner (D1) in its owning README or spec section.
- `docs/` keeps a table of configuration values by owner. It starts from Appendix A and is updated in the same change that adds a value.
- Reviewers flag a runner or MCP-process variable whose correct value is repository demand.

### Directions (not decided)

- **(a) The entitlement store.** Storage, admin API, Web UI, audit categories, account-scope quotas with their accounting, and an `entitlement` limit source. It generalizes ADR-158's placement policy, needs its own ADR, and is beta-readiness work.
- **(b) Hosted runner registration.** Which process declares supply for a hosted pull backend, how its credential is minted and registered to an account, and whether registration carries a ceiling on declared quantities. Beta-readiness work.
- **(c) Resource-aware admission.** Admission that compares declared gate demand with declared host resources instead of operator-sized slots, including per-container maximums on the heartbeat, measured supply (ADR-154 "Derived local sizing"), and hosts shared across accounts.
- **(d) A lint.** An executable check that fails on a new `FISHHAWK_*` read with no owner entry in D7's table.
- **(e) Spec-declared process environment.** Whether a spec may set environment for a gate or an agent. It needs its own ADR amending ADR-088 invariant 3 and ADR-086. That ADR must define a runner-side allow-list of names, empty by default; a reserved set no spec can name (`FISHHAWK_*`, proxy, credential and loader variables); and the refusal. `FISHHAWK_TEST_OVERLAP`, non-secret `FISHHAWK_ACCEPTANCE_ENV_<NAME>` values and a repository's agent toolchain settings wait on it.
- **(f) A supply-side bound on declared egress hosts.** A runner allow-list or deny-list for `egress.target_hosts` (loopback, link-local and private ranges on a shared host), and whether a control-plane `/mcp` process may probe a spec-declared host at all.

## Decision

**Accepted 2026-12-03** by the Captain (1 of 1; manual ratification path, the ADR-113 D2 verb is not yet built; approver, errata and hashes in the ratification comment). **Option C**, i.e. D1 to D7 as stated in the Recommendation, with reviewer-supplied errata E1 to E3 (claude-fable-5-2 round-3 findings 1 to 3) and the operator's erratum E4 (D5, the exposure of a single-account seed launched from a checkout `.env`), accepted by the Captain at ratification. Every configuration value has one owner, classified by authority: tenant entitlement in server-held account policy, runner supply in the runner's launcher configuration, repository demand in `.fishhawk/`, and server configuration in fishhawkd flags and environment. Supply and entitlement bound demand and never rewrite it. The hosted entitlement store and hosted runner registration are taken up when hosted deployments are prepared for beta. The Directions are not decided.

## Consequences

- **The principle covers every value, not only concurrency.** ADR-154 D1's split extends to all configuration, with the tenant-entitlement owner added.
- **Implementation:**
  - one issue per value or family in table A1 that D6 migrates;
  - D7's table in `docs/`;
  - the `host_fallback` source and the `config_deprecated_source` log;
  - doctor's report of deprecated variables.
- **This repository.** After D6, its `.env` holds supply other than D3 (b) consent inputs (D4), server configuration, secrets and single-account seeds, plus the values that wait on Directions (e) and (f). The values D6 migrates move into `.fishhawk/` unchanged.
- **Numbers are unchanged.** This record decides where capacity and limits are declared and who owns them, not their values.
- **Residuals:**
  - A host declaration is still client-supplied (ADR-094 Q1).
  - Consent is not containment (ADR-160 Consequences).
  - Until D6 completes for a value, a host fallback applies one value to every repository on the host that declares nothing.
- **Relationships:**
  - This record amends ADR-154: D1's owner split now covers every configuration value. D3 is unchanged.
  - It amends ADR-063's #2136 addendum: the `FISHHAWK_GATE_IMAGE` precedence rung becomes a deprecated fallback under D6. Its position in the order and its exemption from the image policy are unchanged.
  - It applies ADR-088 to gate services and does not amend it.
  - It adds a rule beside ADR-110 rule 1 and does not amend it.
  - Related: ADR-030, ADR-050, ADR-074, ADR-086, ADR-094, ADR-100, ADR-102, ADR-104, ADR-115, ADR-147, ADR-158 (#5880), ADR-160 (#5986).
- **Record metadata.** amends: ["ADR-063", "ADR-154"]; supersedes: []; applies_to: []

## Appendix A: configuration inventory

Swept at `3c5eaca50` (2026-12-03). The grep matches 268 distinct strings: 245 names or prefix families, and 23 comment or example fragments. The counts below are of names and families, not of independently owned values; a family such as `FISHHAWK_AGENT_ENV_<NAME>` is a transport whose payload is classified by D1. The per-name table seeds D7's `docs/` table.

| Owner | Names | Held on a host-global surface against D1 |
|---|---|---|
| Repository demand | 20 | 20 (table A1) |
| Tenant entitlement | 8 | none on a single-account deployment (table A2) |
| Runner supply | 24 | none |
| Server configuration | 143 | none outside table A2's seeds |
| Client configuration | 4 | outside this record |
| Plumbing, test hooks, development toggles | 45 | outside this record |
| Runner secret (`FISHHAWK_GITLAB_TOKEN`) | 1 | outside this record |

**Table A1. Repository demand on a host-global surface.** The last column names a starting point for each implementation issue, not a field's name or shape. A migration that adds an execution-bearing field, or reverses a recorded decision, needs its own ADR or amendment first.

| Name | Reader | Surface in W / replacement contract | Starting point |
|---|---|---|---|
| `FISHHAWK_GATE_IMAGE` | `runner/cmd/fishhawk-runner/gateisolation.go:593` | `gate_container` (the spec wins) | D6 from step 2 (amends ADR-063 #2136) |
| `FISHHAWK_GATE_SERVICES` | `gateisolation.go:548` | ADR-088 `gate_container.services` (unbuilt, #4043) | ADR-088; not migrated again |
| `FISHHAWK_GATE_POSTGRES_IMAGE` | `gateisolation.go:552` | ADR-088 built-in entry | ADR-088; not migrated again |
| `FISHHAWK_GATE_MEMORY` | `gateisolation.go:568` | none | split under D6 |
| `FISHHAWK_GATE_CPUS` | `gateisolation.go:572` | none | split under D6 |
| `FISHHAWK_TEST_OVERLAP` | `gateisolation.go:578`, pinned at `:707` | none | Direction (e); stays a host variable until then |
| `FISHHAWK_GATE_SCOPED_PREPASS` | `runner/cmd/fishhawk-runner/main.go:439` | none | D6 |
| `FISHHAWK_ACCEPTANCE_PREVIEW_CMD`, `_TEARDOWN_CMD`, `_TIMEOUT_SECS`, `_READY_TIMEOUT_SECS` | `runner/cmd/fishhawk-runner/previewprobe.go:441-444` | W: none. Replacement: `target.provision` (ADR-160) | ADR-160 D4 |
| `FISHHAWK_ACCEPTANCE_PROVISIONER_<NAME>_*` | `previewprobe.go:137`, `:195`; `backend/internal/mcpserver/acceptance_preview.go:54` | W: `target.provisioner` selects a host registration. Replacement: `target.provision` (ADR-160) | ADR-160 D4 |
| `FISHHAWK_ACCEPTANCE_REPLAY_MAX_SCENARIOS`, `_TIME_CAP_SECS` | `runner/cmd/fishhawk-runner/acceptancecorpus.go:40-41` | none | D6 |
| `FISHHAWK_ACCEPTANCE_ENV_<NAME>` | `runner/internal/acceptenv/acceptenv.go:81` | `credentials` bindings (ADR-086 D2) | secret values: ADR-086 D2 bindings; non-secret values: Direction (e) |
| `FISHHAWK_PREVIEW_ADDR` | `backend/internal/mcpserver/acceptance_slot.go:112` | `egress.target_hosts` | stays until Direction (f) decides which process probes |
| `FISHHAWKD_CAMPAIGN_DRIVER_WORKFLOW_ID` | `backend/cmd/fishhawkd/serve.go:2144` | none | D6 |
| `FISHHAWKD_CAMPAIGN_DRIVER_WORKFLOW_REF` | `serve.go:2147` | none | D6, with the workflow id; empty stays the default-branch default |
| `FISHHAWKD_WORKMGMT_CONVENTIONS` | `serve.go:2059` | `.fishhawk/work-management.yaml` (ADR-110); loader #2022 | D6 from step 2 |
| `FISHHAWKD_BUDGET_LIMIT_OVERRIDE_USD` | `serve.go:2436` | `budgets[].limit_usd`, advisory evaluation | deprecated, no successor (D2 item 4, D6) |

The acceptance families count as 4 + 1 + 2 + 1 = 8 of the 20 names.

**Table A2. Candidates for account policy, held as server configuration (D5).** These are not leaky until a deployment serves more than one account.
- `FISHHAWKD_IMPLEMENT_ALLOWED_MODELS`, `_PLAN_ALLOWED_MODELS`, `_REVIEW_ALLOWED_MODELS` (`serve.go:2412-2424`).
- `FISHHAWKD_BUDGET_ACK_MULTIPLE`, `_PAGE_MULTIPLE`, `_TIMEZONE`, `FISHHAWKD_SPEND_ALERT_MULTIPLE` (`serve.go:2395-2448`).
- `FISHHAWKD_WORKMGMT_ALLOWED_DESTINATIONS` (`serve.go:2062`), already keyed by account.

Server-configuration names that are seeds for the same reason:
- `FISHHAWKD_SCHEDULER_REPOS`, `_SCHEDULER_RUNNER_KIND`, `_AUTO_START_RUNNER_KIND` (ADR-158 D5).
- `FISHHAWKD_OPERATOR_REPO`, `_OPERATOR_MIN_PERMISSION`.
- `FISHHAWKD_ALERT_SOURCES_FILE` (each source's repository and `auto_start`, `serve.go:2165`) and `FISHHAWKD_OPS_MONITOR_NOTIFY_ISSUE`.
- `FISHHAWKD_NOTIFY_*` destinations.
- `FISHHAWKD_ACCEPTANCE_SPEC_PROVISIONER_REPOS` (ADR-160).

**Runner supply (24).**
- **Gate selection and policy:** `FISHHAWK_GATE_ISOLATION`, `_DEPLOYMENT_PROFILE`, `_GATE_IMAGE_ALLOWLIST`, `_GATE_BUILD`, `_GATE_CACHE`, `_GATE_DOCKER_CONFIG`.
- **Heartbeat quantities and identity:** `FISHHAWK_HOST_CAPACITY`, `_HOST_IMPLEMENT_LIMIT`, `_HOST_GROUP_LIMITS`, `_HOST_LABEL`.
- **Paths and binaries:** `FISHHAWK_HOST_DISPATCH_STATE_DIR`, `_MCP_SHIM_STATE_DIR`, `_MCP_ALLOWED_ROOTS`, `_RUNNER_BIN`, `_AGENT_BIN`, `_CODEX_BIN`, `_STAGE_PORT_POOL`.
- **Sandbox postures:** `FISHHAWK_ACCEPTANCE_CREDENTIAL_ISOLATION`, `_ACCEPTANCE_NET_SANDBOX`, `_IMPLEMENT_SIGNAL_SANDBOX`.
- **Operator switches:** `FISHHAWK_ORPHAN_SWEEP` (`runner/cmd/fishhawk-runner/orphansweep.go:87`), `_FIXUP_RESUME`, `_LINEAGE_SEED_FROM_HEAD`.
- **`FISHHAWK_AGENT_ENV_<NAME>`, a transport family.** Its payload is classified by D1. Model authentication and proxies are supply. A repository's toolchain setting, such as `GOFLAGS`, is demand and waits on Direction (e).

**Server configuration (143).**
- **Process and storage:** fishhawkd's listen address, database, storage and URLs.
- **Identity and integrations:** forge App, OAuth and OIDC settings, and integration credentials.
- **Models and review:** model gateways and the ADR-072 deployment model defaults; review-adapter settings and budgets.
- **Defaults and loops:** host-limit fallbacks (`FISHHAWKD_DEFAULT_HOST_*`); loop enables and cadences.
- **Merge and detectors:** merge-queue and merge-window bounds, and the precedent-divergence detector.
- **Ops monitor and profile:** the ops monitor, and the single-tenant profile. The ops monitor's host probes (`_DISK_PATH`, `_GOCACHE_DIR`, `_HOST_LABEL`, `_DISPATCH_HOLD`) are fishhawkd observing a colocated runner host. They apply only when the resolved deployment is `local`, including when `auto` resolves to `local`.
- **Flags.** Nearly every `serve` flag defaults from its `FISHHAWKD_*` twin, so a flag and its variable are one row.

**Plumbing (45), outside this record.**
- Run and stage identity passed to children (`FISHHAWK_RUN_ID`, `_STAGE_ID`, `_WORKFLOW_ID`, `_REPO`, …).
- Gate and provisioner inputs (`FISHHAWK_TEST_P`, `_GATE_CONTAINER`, `_VERIFY_*`, `_STAGE_PORT_BASE`, `_STAGE_NAMESPACE`, `_PREVIEW_SHA`, …).
- Per-stage tokens and nonces.
- The `agenteval` harness.
- The `FISHHAWKD_DEV_*` development toggles.

**Findings outside this record**, to be filed as issues:
- `FISHHAWK_HOST_DISPATCH_MAX_IN_FLIGHT` has no Go reader. `scripts/dev` maps it to `--max-in-flight`, so the prerequisite comment in `.fishhawk/workflows.yaml` names the wrong surface.
- A comment at `backend/internal/mcpserver/client.go:7981` names `FISHHAWK_MAX_PARALLEL_CHILDREN`. The variable that is read is `FISHHAWKD_MAX_PARALLEL_CHILDREN`.
- The doctor's gate-image advisory reads the MCP process's environment (`backend/internal/mcpserver/onboard.go:446-452`), as ADR-094 A6 item 5 decides. Moving it to a runner declaration needs an amendment of that item.
- `FISHHAWK_GITLAB_TOKEN` is one host-wide runner push credential for every repository. Per-run minting would retire it.
