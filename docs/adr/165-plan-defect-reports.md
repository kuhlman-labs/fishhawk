---
id: ADR-165
title: "A working agent can report that the approved plan is wrong, with evidence"
status: accepted
date: 2026-12-11
issue: https://github.com/kuhlman-labs/fishhawk/issues/6221
supersedes: []
superseded_by: []
applies_to: []
---

# ADR-165: A working agent can report that the approved plan is wrong, with evidence

## Context

On 2026-12-11 the Captain directed agent-experience changes for alpha. This record covers one: an agent executing an approved plan has no way to say that the plan is wrong. Sibling records: ADR-163 (#6219) on alpha exit, ADR-164 (#6220) on receipts and the situation read, ADR-166 (#6222) on behaviour-changing plan choices, and ADR-167 (#6223) on context manifests and hazard notes.

**Local stage agents are not confined.** Every decision below must hold without confinement.
- ADR-028 chose detection-only for the local runner. Its accepted residual is that "a local agent can still write outside the tree (including via Bash)" (`docs/adr/028-agent-filesystem-confinement-os-level-sandbox.md:43`). Bash-mediated writes are "neither prevented nor surfaced" (`:51`). ADR-149 restates this as its premise (`docs/adr/149-confinement-before-charter-operation.md:23-24`).
- ADR-066 `permissions:` is "declared and audited, NOT enforced" (`docs/adr/066-workflow-declared-autonomy-tier.md:103`). The same record calls path containment post-hoc only (`:26`).
- `forbidden_paths` is checked against the diff after the agent exits. The runner builds that diff "after the agent has finished writing files" (`runner/internal/constraint/constraint.go:9-11`). `Evaluate` (`:174`) runs from `enforceConstraints` (`runner/cmd/fishhawk-runner/main.go:5459`), and a violation fails the stage category B (`:2703-2714`). An undeclared path is left out of the commit as `scope_drift` (`:5232-5251`). The implement-stage Seatbelt profile confines signals only (`runner/cmd/fishhawk-runner/implementsandbox.go:12-19`).
- Anything the agent can reach, it can bypass. It holds the run-bound token in its environment (`main.go:1430-1431`), so every check in a runner helper is a convenience.

**What exists (origin/main 1030d9c5b).**
- **How a stage agent reaches the server.** Stage agents cannot be relied on to have MCP tools. They reach fishhawkd over REST with the run-bound token (`docs/adr/081-crew-messages.md:32`).
  - Acceptance gets no token (`main.go:1409-1418`; ADR-050, `docs/adr/050-acceptance-agent-egress-credential-posture.md:58`).
  - Token scopes follow the type of the executing stage. Implement gets `write:scope-amendments`; only plan and review get `write:messages` (`backend/internal/server/mcptoken.go:108-128`).
  - The minted token records only the run, a TTL and its scopes (`:129-133`). It names no stage or attempt, so a server check cannot tell an earlier attempt's bearer from the current one.
  - The runner's only subcommands are `version`, `specialist-job` and `lineage-lock-status` (`main.go:358`, `:384`, `:389`); no agent invokes them.
- **Mid-stage scope amendments** are the only round trip from implement to the operator.
  - The prompt tells the agent to POST paths and a reason (`backend/internal/prompt/prompt.go:4029-4034`). A stage may make two requests (`backend/internal/server/scope_amendment.go:39`). After that the instruction is "adapt within the approved scope or fail loud" (`:395`).
  - An agent phase that ends with an amendment pending parks the stage in `awaiting_scope_decision`. The tree is pinned to a checkpoint ref, and the stage re-runs from base once the amendment is decided (`backend/internal/server/amendment_park.go:20-29`).
  - Decomposition children and fix-up passes do not park; they keep the withheld-reinvoke path (`:158-187`).
  - Parks are protected from the reaper by a closed list of five states (`backend/internal/server/reap_failure.go:79-90`).
  - The approved-amendment fold selects rows by stage and approval status (`backend/internal/server/stage_scope_amendment.go:37-46`). No amendment is bound to a plan revision.
- **Stage advancement.** `Orchestrator.Advance` records a non-terminal, non-pending stage as `gated` and keeps walking to the first `pending` stage. Only a deploy stage holds the stages behind it (`backend/internal/orchestrator/orchestrator.go:599-604`, `:647-659`). Approving a plan that declares `acceptance_surface: none` deletes the acceptance stage (`backend/internal/server/approvals.go:1620-1622`).
- **Parked states.** The parked states are `awaiting_input` and `awaiting_scope_decision` (`backend/internal/run/run.go:98-101`). Neither one records a claim that the plan is wrong.
- **Plan revision** happens only at the plan gate.
  - `revise` answers 409 `revise_not_applicable` for a plan stage that is not at `awaiting_approval` (`backend/internal/server/revise.go:131`, `:299-302`).
  - It requires `write:approvals` (`:126`). It allows one pass by default and three at most (`:39`, `:48`).
- **Plan-ingest checks.**
  - `runScopePrecheck` checks `scope.files` against `forbidden_paths`, `allowed_paths`, `max_files_changed` and `agent_instruction_paths`. It uses the post-implement matcher, but it is "advisory-only and fail-open" (`backend/internal/server/scope_precheck.go:127-158`).
  - Its path constraints come from the first implement stage only, and its instruction-path policy is the strictest across stages (`:243-250`).
  - A criterion that names a forbidden path draws a finding (`backend/internal/server/forbidden_criterion_sweep.go:15-34`).
  - Four gates are server-authoritative:
    - the undeclared-narrowing refusal (`backend/internal/server/plan.go:737`);
    - the generated-surface refusal, which re-dispatches the planner once and feeds the findings back (`:751-775`);
    - the over-cap reject (`:810`);
    - the `applies_to` `paths` refusal (`:864`).
- **Plan approval channels.** A plan can be approved through REST (`backend/internal/server/handlers.go:370`), by an issue comment (`backend/internal/server/issue_approval.go:63`), or by auto-drive (`backend/internal/server/autodrive.go`). ADR-123 admits only forge-verified credentials on stage approval gates (`docs/adr/123-forge-verified-stage-approvals.md:53`).
- **Eligibility and supply.**
  - ADR-069 makes a deliverable in a forbidden path human-authored, and a change that mixes agent and human work keeps its human-authored portion (`docs/adr/069-separate-execution-eligibility-from-autonomy.md:91-95`). Its `execution:` namespace is not built. Campaigns still divert work on `autonomy:low` (`backend/internal/server/campaigns.go:325`).
  - Provisioner entitlement (ADR-160 D3, `docs/adr/160-spec-declared-acceptance-provisioners.md:75`) is checked only when the acceptance prompt is fetched (`backend/internal/server/acceptance_provision.go:27`).
  - Whether a runner supplies the provisioner is known only at dispatch (ADR-160 D7, `:105`).
- **How plan parts are addressed.**
  - A criterion `id` is the join key (`docs/spec/plan-standard-v1.md:182`).
  - An approach step has a `step` number (`:132`).
  - A plan artifact has an id (`plan.go:604`).

**What is missing.** An implement agent that finds the plan's premise false can comply, and reviewers may miss the defect. It can work around the plan, which reviewers flag as scope drift (`docs/spec/plan-standard-v1.md:126`). Or it can fail, spending a retry and leaving the evidence in free text. The plan-ingest checks that would catch deterministic failures are advisory.

## Options

- **A. Prompt guidance only.** Tell the agent to fail loudly with reasons. The failure still spends a retry, the evidence stays unstructured, and nothing routes it to the plan.
- **B. Extend crew messages to implement.** ADR-081 rule 3 forbids delivering any message to implement (`docs/adr/081-crew-messages.md:71`). The token grant leaves out implement because the same scope opens read routes (`mcptoken.go:117-125`). A finding is advice and never parks a stage.
- **C. An outbound plan-defect record, a deterministic executability check, a live scope check, and per-plan counts (recommended).**

## Recommendation

Option C.

**D1. The `plan_defect` record (new).**
- **Binding.** The reporting credential is bound to its stage and stage attempt when it is issued. This is new; today's token names only the run. The server binds the record to the run, that stage and that attempt. It also records the approved plan artifact id and the stage's base commit. The checkpoint commit is added when the stage stops.
- **Content.** The agent supplies:
  - the affected approach `step` or acceptance criterion `id`, at least one;
  - the failed assumption, stated once;
  - evidence, at least one item: a repository `path:line` range, or a command with its exit status and an output excerpt;
  - a remedy class: `scope`, `contract` (existing code does not provide the interface, type or behaviour the plan relies on) or `criterion` (a criterion cannot be met, or it contradicts another criterion or the code).
- **Server-authoritative ingest.** fishhawkd does the following before the audit append:
  - It checks that the credential's stage and attempt are the stage's current executing attempt. A mismatch is refused.
  - It validates the byte caps. An over-size record is refused, never truncated, as a revise constraint is (`revise.go:75`).
  - It applies the `redaction` patterns to every persisted caller-supplied field: the assumption, the cited paths and lines, the command and the output excerpt.
  - Its path check is lexical, because fishhawkd has no working tree. A cited path that is absolute or contains a `..` segment is refused. A path is stored as data; the server never resolves or executes it.
- **Storage.** Storage follows ADR-081 D2: the audit chain is authoritative and a table is derived from it.
- **Outbound only.**
  - The implement prompt never re-ingests untrusted text (`docs/ARCHITECTURE.md:430`). No message is delivered to an implement stage (ADR-081 rule 3).
  - The planner receives a defect's text only through a `prompt`-package render inside an untrusted-data envelope. The operator and the Captain read it as data.
  - A re-run implement stage receives only the decider's own text.
- **Validation.** The server validates shape and binding, not truth. The decider judges the claim (D2).

**D2. Raising a defect, stopping the stage, and the decision.**
- **Surface.** The agent runs a new runner subcommand, `fishhawk-runner stage report-defect`. The runner gives the agent its executable path alongside the token.
  - The subcommand sends `POST /v0/runs/{run_id}/plan-defects` (new) with the run-bound token. That needs a new scope, `write:plan-defects`, granted to implement only. There is no MCP sidecar.
  - It resolves each cited path to a tracked file inside the repository root, refuses a symlink that leaves the root, and attaches the cited lines. The tracked-file and symlink checks exist only here. They are a convenience and guarantee nothing; D1's ingest is authoritative.
  - Command evidence is recorded as reported by the agent.
- **Stages.**
  - Implement can raise a defect.
  - Acceptance cannot. It holds no token (ADR-050), and its verdict already reports a criterion it cannot decide.
  - Plan, review and deploy stages execute no plan. The plan stage keeps `clarification_request`.
- **Bounds.** A stage has at most one open defect and two in total, the same cap as scope amendments.
- **When the stage stops.** After raising a defect, the agent ends its turn. When the agent phase ends with a defect open, the runner pins the tree to a checkpoint ref, skips the committed gates and reports.
- **First implement attempts park.** This follows the amendment-park precedent.
  - The stage moves to `awaiting_plan_decision`, a new state that is settled and not terminal. It is added to the reaper's protected parks.
  - The park spends no retry and no fix-up pass. Pending scope amendments can still be decided.
- **Fix-up passes and decomposition children do not park.**
  - The defect is recorded, and the stage fails with a new typed cause, `plan_defect_reported`. It spends no retry and is escalated to the operator and the Captain.
  - When the stage fails, the record closes as `reported_undecided`. It is not an open objection.
  - A later retry of that stage carries nothing from the defect.
  - The stage is not resumed, and the defect cannot be confirmed in place (Direction (c)).
- **Decision.**
  - The verb is `fishhawk_decide_plan_defect` (new). It is one atomic call that carries the disposition and its text: a binding constraint for `confirmed`, a reason for `rejected`.
  - **`confirmed`** requires the plan gate's approval predicate:
    - `write:approvals`;
    - ADR-121's non-agent approval for a tier-I plan;
    - ADR-123's forge-verified credential where the gate configures members.

    In alpha, "non-agent" is a credential-kind guarantee under ADR-163 (#6219) D5, not proof of presence.
  - If the plan stage's revise allowance remains, the same call re-opens the plan stage with the constraint, and the defect goes to the planner as enveloped evidence. The revised plan passes plan review and the plan gate.
  - If the allowance is spent, the defect is `confirmed_unrevisable`. The park ends and the parked implement stage is cancelled, not resumed. The cancellation has a typed cause and spends no retry, and the defect counts as confirmed.
  - **`rejected`** requires `write:stages` from a token that is not run-bound. The stage re-runs from the attempt's pre-attempt head on the same plan, and the reason reaches it as an operator instruction, as an amendment decision reason does today.
- **Holding later stages.** While a `plan` or `implement` stage is not `succeeded`, no stage sequenced after it may advance or be host-dispatched. This extends `Advance`'s deploy-only hold (`orchestrator.go:647-659`) to these two stage types.
- **Amendments.**
  - Each scope amendment is bound to the plan revision it was requested against (new).
  - On `confirmed`, a pending amendment against the superseded revision closes as `superseded_by_replan` (new).
  - A grant made earlier carries into the replacement revision only when that revision's approval explicitly includes the path.
- **Resume.** A parked stage resumes exactly once, and only after every obligation has settled.
  - **After `rejected`**, it resumes once every pending amendment has settled.
  - **After `confirmed`**, it resumes against the approved replacement revision.
    - Rejecting the revised plan ends the park and cancels the parked implement stage without resumption.
    - Approving the revised plan restores an acceptance stage that was omitted earlier, when the new plan requires one.
    - A revision that introduces `decomposition` or a `split_proposal` after implement has parked is refused.
- **Stale evidence.** Evidence recorded for an earlier plan revision or head is judged stale by ADR-164 (#6220) D3's definition.
- **Visibility.** The park and the stop appear where other settled parks do: in the digest, the attention queue, the `fishhawk_await_stage` release and `next_actions`.

**D3. An executability check at plan ingest.**
- **Findings.** A shipped plan is checked before review. Every result is a typed finding with a new closed code, evaluated against the responsible implement stage's own constraints:
  - `scope_forbidden`, `scope_not_allowed` and `scope_agent_instruction`: a scoped path that the post-implement gate would refuse. The check uses the same matcher.
  - `no_agent_deliverable`: the gate would refuse every scoped path. The remedy is human-authored work, ADR-069's rule.
  - `acceptance_provisioner_not_entitled`: the plan will dispatch acceptance to a stage declaring `target.provision` for a repository fishhawkd does not entitle. "Will dispatch" means `acceptance_surface` is not `none` and not every criterion is skipped. Runner supply is reported `unknown`.
- **Existing gates.** The four server-authoritative gates are unchanged and report into the same result.
- **Blocking is limited to proven conflicts.**
  - Only a path finding on `scope.files` or `decomposition.sub_plans` is a proven conflict for the stage that will run it.
  - For those, the server re-dispatches the planner once with the findings fed back, spending no reviewer pass. This follows the generated-surface refusal.
  - If the next plan the planner ships still has one, the plan reaches the gate with the finding marked blocking.
  - Approval is refused with `plan_not_executable` (new) while the finding holds against the effective scope, scope edits made at approval included. This applies on every approval channel: REST, issue comment and auto-drive. The remaining remedies are revise and reject.
- **Advisory findings.**
  - A path finding on a `split_proposal` phase stays advisory, and the phase is tagged human-led when it is filed. This preserves ADR-069's human-authored portion.
  - The provisioner finding stays advisory, because entitlement can change before acceptance runs.

**D4. A read-only live scope check.**
- **What it checks.** A new subcommand, `fishhawk-runner stage check-scope`, diffs the working tree against the post-exit base. It reports two things:
  - the paths that scope-bounded staging would leave out;
  - the `constraint.Evaluate` violations, with `ApplyImplementDefaults` applied (`runner/internal/constraint/agentpaths.go:72`). `ci_green` is reported unknown.
- **What it may touch.** It changes no index, working tree or ref, and it calls no server.
- **Inputs.** It reads a copy of the constraints and effective scope that the runner writes for it. Editing that copy misleads only the agent's own advisory.
- **Authority.** The check is advisory. The post-exit check remains the gate.

**D5. Per-plan counts.**
- **What is counted.** For each approved plan artifact, the product records:
  - plan defects raised, confirmed (including `confirmed_unrevisable`) and rejected. A `reported_undecided` defect counts as raised only, neither confirmed nor rejected;
  - executability findings at ingest;
  - scope amendments requested and approved;
  - fix-up rounds;
  - failed acceptance verdicts.
- **Where they appear.** The plan gate of a revised plan shows the counts for the revision it replaces.
- **Limits.** This is measurement only. Nothing changes a prompt, model or routing automatically; such a change is an ordinary change under ADR-121 and ADR-122. Comparison across planners is Direction (f).

### Directions (out of scope here; require an amendment)

- **(a) An agent pre-flight before implement.** Rejected for now: a pass before the code meets the compiler mostly yields agreeable prose. An agent that has evidence at the start of the stage raises a D1 defect instead.
- **(b) Compile-checked contract stub commits for decomposed runs.**
- **(c) Parking and confirmation for fix-up passes and decomposition children.** This must settle three things:
  - the run branch under ADR-035's sole-writer rule;
  - the open pull request and in-flight review and acceptance;
  - the slice pre-attempt head, and replanning the parent while sibling slices run.
- **(d) Runner-attested command evidence.** The runner would re-execute the cited command.
- **(e) More plan-gate advisories as executability findings.** Candidates are `criterion_requires_database` and gate services under ADR-088.
- **(f) A planner scorecard.** Per-plan counts would be compared per planner model and workflow, beside ADR-117 D4's reviewer scorecard and under its statistics rules. Rejected defects would be reported per implementer model.

## Decision

**Accepted 2026-12-11** by the Captain (1 of 1; manual ratification path, the ADR-113 D2 verb is not yet built; approver and hashes in the ratification comment). The Recommendation's D1 to D5 are adopted as written. The Directions are not decided.

## Consequences

- **Positive.** An agent stops on evidence without spending a retry, the plan gate's authority judges the defect, and deterministic path failures are fixed before approval.
- **Surfaces.**
  - A migration for the record table and the new stage state. It covers the transition table, the settled set, the reaper's protected parks, the digest, the notifier, the attention queue and `next_actions`.
  - REST routes in `docs/api/v0.openapi.yaml` and `v0.md`.
  - The `write:plan-defects` scope, which follows the handler-authorization checklist, and a credential bound to stage and attempt at issuance.
  - The `Advance` hold behind a non-`succeeded` plan or implement stage.
  - Amendments bound to their plan revision, and the `superseded_by_replan` close.
  - The acceptance-stage restore and the decomposition and `split_proposal` refusal on a post-park revision.
  - Registered audit categories, the decide verb, its re-open of the plan stage, and the `plan_defect_reported` cause.
  - An implement-prompt section beside the scope-amendment block.
  - The planner envelope, with an `agenteval` injection channel and its row in `docs/compliance/prompt-injection-evidence.md`, shipped with the envelope (ADR-081 rule 5 precedent).
  - The runner subcommands and their `wirecontract` manifest entries.
  - D3's per-stage constraint resolution. It replaces the first-stage limitation in `scope_precheck.go` for blocking findings, and `plan_not_executable` is checked on all three approval channels.
- **Residuals.**
  - Local agents stay unconfined (ADR-028).
  - `check-scope` informs and does not contain.
  - A compromised implement agent can stop its own stage. The cap bounds this, a decision clears it, and it never advances work.
  - Command evidence is the agent's own report.
  - Only the subcommand checks that a cited path is a tracked file and is not a symlink. A direct REST call skips both checks; the server's path check is lexical.
  - Redaction removes known secret shapes only.
  - D3 covers a fixed set of failures.
- **Relationships.**
  - Consistent with ADR-081 rule 3, ADR-050's credential posture, ADR-066 fork 3, ADR-121 D4 and ADR-123.
  - Fix-up and decomposition handling stays inside the amendment-park eligibility rule.
- **Record metadata.** amends: []; supersedes: []; applies_to: []
