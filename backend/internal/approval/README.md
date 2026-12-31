# backend/internal/approval

Approval state management behind `POST /v0/stages/{id}/approvals` (with `backend/internal/server/approvals.go`).

## Core semantics

- approve → succeeded; reject → failed-D.
- Idempotent on (stage_id, approver_subject).
- SLA timeout via the `backend/internal/sla` ticker.
- Role-based authorization via `RoleResolver` (E4.4): the subject must be in the gate's `approvers` after expanding `@org/team` refs from the spec's `roles:` map. Falls back to "any authenticated subject" when no resolver is wired.

## Plan-approval budget gate (#994)

Plan-stage approvals are additionally gated on a budget check: when the plan's runtime estimate exceeds the resolved (p95-aware) implement-stage budget, approval is blocked (422 `plan_violates_budget`) unless the plan includes `decomposition.sub_plans` or the comment contains `--override-budget`.

- The resolved budget is `resolvePlanGateBudget`: max(spec-resolved implement timeout, calibration p95 × 1.5) clamped to spec × 2 — the same base the dynamic implement kill cap (`resolveImplementTimeout`) builds on, deliberately excluding the plan's own predicted×2 term so the gate cannot self-satisfy (#994).
- The estimate the gate reads is `plan.GateRuntimeMinutes()` — `max(predicted_runtime_minutes, raw_predicted_runtime_minutes)` — **not** the calibrated `predicted_runtime_minutes` alone (#2862). The plan prompt's calibration hint tells the planner to multiply its raw estimate by the fleet factor and write the product to `predicted_runtime_minutes`, so with a sub-1.0 factor a raw 90 lands at ~50 and a required decomposition dissolves silently. Reading the maximum means calibration may only ADD structure: a factor above 1.0 can still push a plan over the budget, but one below 1.0 can no longer pull it under. A plan that omits `raw_predicted_runtime_minutes` (absent or zero) is gated byte-for-byte as before, on the calibrated value alone.
- Outcomes emit `plan_violates_budget` or `plan_budget_override_acknowledged` audit entries carrying the resolved `budget_minutes`, `budget_source` (`spec`|`p95`|`ceiling`), the raw `spec_budget_minutes`, and (#2862) `raw_predicted_minutes` + `gate_predicted_minutes` so the entry says which number the gate actually read.
- `plan_budget_calibration_crossing` (#2862) is written when the two estimates STRADDLE the budget — i.e. calibration moved the estimate across the threshold in either direction. It is emitted on EVERY outcome branch, including the two that let the approval proceed, with `gate_outcome` one of `refused` / `decomposition_satisfied` / `override_acknowledged`. A crossing is always over budget by construction (the gate takes the maximum), so `within_budget` never appears. The payload also carries `implied_factor` (`predicted / raw`) and, best-effort, `fleet_calibration_ratio` — omitted rather than zeroed when the workflow has too little history for a hint. An append failure logs and never blocks the approval.
- The gate can only evaluate a raw estimate the planner REPORTS. A plan that ignores the prompt instruction is gated exactly as it was before #2862; the mitigation is visibility, not prevention — `runPlanWarnings`' unreported-raw advisory (`server/plan_warnings.go`) fires at the plan gate when the workflow HAS a resolvable calibration hint and the plan omits the field, so the absence is itself a trace the approver sees.
- The plan-review prompt's gate-evidence Budget check cites the same resolved number and evaluates the decomposition branch with the same predicate as the gate (#1029): an over-budget plan with a non-nil `decomposition` renders "gate satisfied without override" with the sub-plan count and per-slice minutes (flagging any slice that itself exceeds the budget), while the "will be refused" wording appears only on the genuinely refusable over+undecomposed branch.
- Reject submissions containing `--decompose` add `reject_reason=decompose_required` to the `approval_submitted` payload, which the next plan-stage prompt reads to inject a binding decompose instruction.

## Plan-approval completion gate (ADR-036 / #875)

`checkPlanReviewSettled` refuses a plan-stage approve (`409 agent_review_pending`) while the newest plan's own agent review round is open (the stage declares agent reviewers and fewer than the configured count of TERMINAL `plan_reviewed`/`plan_review_failed`/`plan_review_skipped` rows). It runs before `Submit`, so a poll-then-retry is idempotent.

A round without a `plan_review_started` row is waited for when a reviewer is wired: the row may be about to come, or it was lost and the number of reviewers at work is unknown. A `plan_review_failed` row with `no_round` ends that wait, because it was recorded before any reviewer was started. Without a wired reviewer no row will come, so the gate does not wait.

Every wait ends at a hard backstop (`ReviewBudget.Cap × agentCount` from the round's latest `plan_review_started`, or from the time the plan was stored when that row is missing), recording a `plan_review_backstop_elapsed` audit entry. Auto-drive is stricter: it approves only when the round is complete.

Each review row names its plan in `plan_artifact_id`, so a review that ends after its plan was replaced does not count for the replacement. A row without that key comes from an older server and counts when it follows the plan's `plan_generated` row.

Stages without an agent reviewer are unchanged; for the operator's approval all reads fail open, while auto-drive and a delegated approval refuse on a failed read and need a complete round of the newest plan. See `docs/ARCHITECTURE.md` §4.2.

## A plan decision names its plan

`SubmitParams.Observed` is the plan stage as the decision found it: its state, its attempt (`dispatched_at`) and the plan that was read. `Submit` locks the stage row, compares all three and inserts, in one transaction. If the stage moved it returns `StageMovedError`, if the plan is no longer the newest `standard_v1` plan `PlanChangedError`. Neither records anything, so the same person can decide again.

- **Another plan arrives at the gate.** The decision is answered `409 plan_changed` with the newest plan's id. Read that plan and its reviews, then decide on it.
- **Uploads.** The plan insert takes the same lock (`artifact.CreateParams.RefuseStageStates`) and is refused `409 stage_terminal` once the stage has finished. So the plan that opened the gate stays the newest one, which implement works from.
- **Lock order.** Both transactions lock only the stage row, first, and take no run lock: `approvals` and `artifacts` reference `stages` only. Audit rows, which lock the run, are appended after the commit.
- **Without an id** (`server/plan_binding.go`, `bindPlanDecision`). An approve is accepted when the current planning attempt stored exactly one plan, which the server then binds. Otherwise it answers `409 plan_artifact_id_required`. A reject without an id names no plan, but at an open gate it is bound to the attempt as well.
- **Clients never look the id up only to send it.** They send the id of the plan they showed.
- **Other states.** On a `succeeded` stage an approve repeats only the steps that follow an approval. A `running` stage takes one for a plan stored since its last dispatch, which recovers a failed move to the gate. In every other state an approve is refused. A reject without an id may stop the stage in any state.
- **A recorded reject stops the stage** (`run.FailStage`) in whatever state it is by then, unless it has already finished. A plan or a revision that arrives between the vote and the stop is stopped with it; no plan is approved that way.
- **The advance of an approve** is a second transaction (`run.StagePlanCASTransitioner`). It takes the same lock and is pinned to the same attempt and plan. If something came between the two, the vote stays on record and the stage does not move. An approver has one vote per stage (`approvals_unique_approver`), so neither a revision nor a retry gives that vote back: another approver decides, or the run is cancelled and started again.
- **The nil id** means the stage holds no plan. `Submit` refuses it when there is one.

## Deploy pre-execution gate (ADR-038 / #1384)

A `deploy`-stage approve is gated PRE-`Submit` by `checkDeployPreflight`, which resolves the deploy stage's pre-flight constraints from the run's cached spec and refuses `422` on violation, advancing the stage `awaiting_deploy_approval → dispatched` (NOT `succeeded` — the delegating executor still has to fire) on a pass.

`SubmitParams.Admit` runs in the transaction that records a new decision, before it is recorded. A `deploy` approve passes `run.AdmitStart` there: behind an unfinished implement stage nothing is recorded and the answer is `409 implement_not_finished`. The vote and the start are two transactions. If implement is reopened between them, the deploy does not start and the vote stays on record. The table is append-only and holds one decision per person, so another approver has to approve then; with a single approver, cancel the run and start a new one. Test: `TestPostgres_Submit_Admit`.

**Deploy-gate authorization (ADR-038 / #1390)**: a deploy-stage `approve` additionally requires the `write:deploy` scope on top of the handler's baseline `write:approvals` — an operator bearer holding `write:approvals` but missing `write:deploy` is refused `403 insufficient_scope` (`required_scope: write:deploy`) before `checkDeployPreflight` runs.

- Cookie sessions (no token scope list) are exempt, and the requirement is approve-only (a deploy `reject` and every plan/implement/review approval are unchanged).
- `write:deploy` is in `operatorDefaultScopes`, so freshly-issued and `token migrate --apply`'d operator tokens carry it.
- Deploy `all_of` approvers are enforced through the same `checkApproverAuthorization → RoleResolver.CanApprove` path every gated stage uses — the approving subject must belong to EVERY named role (else `403 approver_not_authorized`).

Two operator-facing **approval-comment flags** drive the pre-flight:

- **`--environment=<env>`** names the requested target environment checked against the stage's `allowed_environments` (a disallowed/missing env → `422 deploy_environment_not_allowed`).
- **`--override-freeze`** acknowledges an active `change_freeze` (its absence under a declared freeze → `422 deploy_change_freeze_active`).

`required_upstream` (`ci_green`/`review_merged`) unmet → `422 deploy_upstream_not_satisfied`.

Unlike the plan gates, this gate **fails CLOSED**: a can't-evaluate condition (nil repos, run-read failure, absent/unparseable spec, deploy stage not found) refuses `422 deploy_preflight_unevaluable` rather than passing — an unverifiable deploy is denied. Every refusal emits a `deploy_preflight_refused` audit.

A deploy stage that parses but declares no pre-flight constraints passes (nothing to enforce). The live change-freeze / upstream runtime signals and the delegating executor are downstream (E23.5/E23.6/E23.10).
