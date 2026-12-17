# backend/internal/devfixtures

Named fixture scenarios a seeded acceptance preview materializes into its
target database (E72.2 / #3326, folding in #1874). A scenario is an
embedded YAML document declaring runs, stages, artifacts, approvals and
audit rows by scenario-local HANDLE; `Apply` writes them through the
product's own repositories so every invariant the product enforces
(transition tables, the per-run audit hash chain, foreign keys) holds
for seeded rows exactly as it does for live ones. Consumed by the
dev-only `GET/POST /v0/dev/fixtures` routes (registered only under
`FISHHAWKD_DEV_FIXTURES=1` with a database, loopback-only) and by
`scripts/dev preview <sha> --seed <name>`.

## Layout

| Path | Owns |
|---|---|
| `catalog/catalog.go` | The NAME SET: `Names()`, `Known(name)`, `Description(name)`. Stdlib-only leaf so `backend/internal/plan` (a pure classifier) can ask "is this token a known scenario?" without importing the DB-bearing package. |
| `devfixtures.go` | The FORMAT: `Scenario` types, `//go:embed scenarios/*.yaml`, `Load` / `Parse` / `Validate`, `EmbeddedNames`. |
| `scenarios/*.yaml` | The shipped scenarios. Adding a file here is what adds a scenario; the two-way test refuses one the catalog does not name (and vice versa). |
| `apply.go` | MATERIALIZATION: the four narrow store interfaces, `Deps`, `Apply`, `Result`, and the name-keyed `Applier`. |

## Catalog binding

`catalog.Names()` and the embedded file set are pinned to each other in
BOTH directions by `TestNames_MatchesEmbeddedScenarioSet`: a name in the
catalog without a `scenarios/<name>.yaml` fails, and a YAML without a
catalog entry fails. `Load(name)` consults `catalog.Known` first and
wraps `ErrUnknownScenario` naming the known set for anything else — the
404 body the dev route renders comes from that message. The catalog is a
map so a name cannot be added without its one-line description.

Shipped scenarios:

| Name | Shape |
|---|---|
| `grooming-confirm-gate` | `backlog_grooming` run, running. `groom` (plan, agent) succeeded with a `grooming_report` artifact and one approval; `confirm` (review, human, requires_approval) parked at `awaiting_approval`. NO implement stage — this is the exact stage set the `human_review_gate_parked` classifier reads, so a criterion can assert it from `GET /v0/runs/{id}/stages`. |
| `plan-gate-parked` | `feature_change` run, running. `plan` (plan, agent, requires_approval) at `awaiting_approval` carrying a valid `standard_v1` plan artifact; no approvals. |
| `plan-gate-criteria` | `feature_change` run, running (#3181). `plan` (plan, agent, requires_approval) at `awaiting_approval` carrying a valid `standard_v1` plan whose `verification.acceptance_criteria` declares two DRIVABLE criteria (`run-readable` / `stages-listed`); `implement` / `review` / `acceptance` (sequence 2-4) at `pending`; no approvals. The one scenario that can drive the approve-time `amend_acceptance_criteria` channel — `plan-gate-parked`'s plan carries no criteria, so the channel refuses it `422 acceptance_criteria_unavailable` — and, after the approve, `GET /v0/stages/{acceptance_stage_id}/prompt-render` renders the effective acceptance prompt (the operator-authored block for an `add` included). Pinned by `TestEmbeddedScenarios_DeclaredShapes/plan-gate-criteria`. |
| `split-parent-linked` | TWO `feature_change` runs on repo `stub/parent-close`, running, one per forge family (`github-run` / `gitlab-run`), each with a single `plan` stage at `succeeded` and ONE `split_children_filed` audit row in the shape `server.writeSplitChildrenFiledAudit` produces: `parent_repo` `stub/parent-close`, `parent_issue` `100`, `contract_child_number` `103`, `contract_classification` `contract`, empty `children`, and `parent_forge` `github` / `gitlab` respectively. This is the E50.6 parent-close LINKAGE (E72.3 / #3327): the watcher enumerates the category with `AuditRepo.ListAll` (spans both chains; untenanted rows are visible to every caller), so a signed `issues.closed` / `Issue Hook` close delivery for `#103` through the preview's in-process stub forge closes parent `#100` with one comment. Pinned by `TestApply_SplitParentLinked_LinkageRowsListableByCategory`. |
| `acceptance-dispatched` | `feature_change` run, running. `plan` / `implement` (agent) and `review` (human, requires_approval) at `succeeded`; `acceptance` (acceptance, agent, sequence 4) at `dispatched` — ready for a signed `POST /v0/runs/{id}/acceptance/transcript` followed by `POST /v0/runs/{id}/acceptance` (E72.5 / #3329). Carries the full post-approval artifact set (#3397): a `standard_v1` plan artifact on `plan` whose `verification.acceptance_criteria` declares two DRIVABLE criteria (`run-readable` / `stages-listed`), an `approve` approval on `plan`, and a `pull_request` artifact on `implement` whose `head_sha` equals the `pull_request_opened` head — so the acceptance prompt serves real `acceptance_criteria_ids` and a shipped verdict can be driven against seeded criteria. Two audit rows in ORDER: a `pull_request_opened` row on `implement` carrying a 40-hex `head_sha`, then an `acceptance_dispatched` anchor on `acceptance` (shaped after `emitHostDispatchAcceptanceAnchor`), so `acceptanceValidatedHeadSHA` resolves and a shipped verdict is not clamped to `undecidable(basis=head_unresolved)`. The first catalog scenario past the plan stage (the #3397 problem-1 gap). Pinned by `TestEmbeddedScenarios_DeclaredShapes/acceptance-dispatched`. |
| `acceptance-rebased-head` | Three `feature_change` runs, each running with `plan` / `implement` (agent) and `review` (human, requires_approval) at `succeeded` and `acceptance` (agent, sequence 4) at `dispatched`, each carrying the acceptance-dispatched artifact set (an approved `standard_v1` plan with two drivable criteria and a `pull_request` artifact) so a signed verdict can ship (#4874). Audit rows in ORDER per run: `rebased-run` — `pull_request_opened` (S, with `branch` and `pr_number`), a CLEAN `branch_rebased` S → M (`clean_verified` true), the `acceptance_dispatched` anchor; `rebased-parent` — `integration_commit_recorded` (F), a CLEAN `branch_rebased` F → P, the anchor; `late-integration-parent` — `fixup_pushed` (H, no branch), a LATER `integration_commit_recorded` (F2), the anchor. The acceptance prompt serves the ADVANCED head (M, P, F2) and each parent the server-derived `fishhawk/run-<first 8>-consolidated` branch. Neither parent serves `acceptance_pull_request_number`: `devfixtures.Run` has no `pull_request_url` and this scenario does not extend the schema, so the field is omitted by design, not a defect (the real fallback is pinned by `TestResolveAcceptanceRunBranchAndPR_DecomposedParent`). The parents are ordinary runs with integration rows, not decomposed runs with children. Pinned by `TestEmbeddedScenarios_DeclaredShapes/acceptance-rebased-head` and `TestDevFixtures_AcceptanceRebasedHead_ServesAdvancedHead`. |
| `acceptance-vouched-head` | Five `feature_change` runs, each running with `plan` / `implement` (agent) and `review` (human, requires_approval) at `succeeded` and `acceptance` (agent, sequence 4) at `dispatched`, each carrying the acceptance-dispatched artifact set (an approved `standard_v1` plan with two drivable criteria and a `pull_request` artifact) so a signed verdict can ship (#4874). A server-verified vouch row carries the exact payload #4856's vouch-commit handler writes (`run_id`, `vouched_sha`, `reason`, `prior_head_sha`, `head_advance_verified` true); a legacy row carries no advance keys. Audit rows in ORDER per run: `vouched-run` — `pull_request_opened` (S), a verified vouch S → V, the `acceptance_dispatched` anchor (the prompt names V); `vouched-then-rebased-run` — `pull_request_opened` (S), a verified vouch S → V, a CLEAN `branch_rebased` V → M, the anchor (M); `unverified-vouch-run` — `pull_request_opened` (S), a legacy vouch of V, the anchor (S); `vouched-parent` — `integration_commit_recorded` (F), a verified vouch F → W, the anchor (W, on the server-derived `fishhawk/run-<first 8>-consolidated` branch, no `acceptance_pull_request_number` as in `acceptance-rebased-head`); `vouched-after-dispatch-run` — `pull_request_opened` (S), the anchor, THEN a verified vouch S → V (the unbounded prompt names V; a signed verdict binds S, bounded by the anchor). **Dev only:** the scenario is reachable solely through the dev fixture route (`POST /v0/dev/fixtures`), which the existing dev-mode gating registers only under `fishhawkd --dev-fixtures`, loopback-only, so its seeded "verified" rows are fixture data and cannot exist on a non-dev deployment. Pinned by `TestEmbeddedScenarios_DeclaredShapes/acceptance-vouched-head` and `TestDevFixtures_AcceptanceVouchedHead_ServesVouchedHead`. |
| `implement-running` | Three running `feature_change` runs. Use `target-run` for the first-attempt category C park (#4426) and `with-running-fixup` or `with-queued-fixup` for [unsettled fix-ups](#implement-running) (#5762). |
| [`plan-defect-ready`](#plan-defect-ready) | Three independent running `preview/widget` runs for approved implement reporting, missing approval and review refusal (#6241). |
| `trace-upload-target` | `feature_change` run, running. `plan` (plan, agent) at `dispatched` — ready for `POST /v0/runs/{id}/trace` — plus FOUR `cost_recorded` audit rows aged `1h5m` / `2h` / `3h` / `4h` (≈$0.001 each, model `claude-opus-4-8`) as a spend baseline. |

### plan-defect-ready

Use `POST /v0/dev/fixtures` with `{"scenario":"plan-defect-ready"}` on
loopback. Only this named scenario interleaves plan writes with the stage
walk. The two plan declarations share identical `standard_v1` bytes,
approach step 1 and live criterion `run-readable`. Each gets a fresh ID.

- `target-run` dispatches `plan` and starts it. While running, it stores
  the artifact and chains `plan_generated` with the returned ID, lowercase
  SHA-256 of the declared bytes, schema and original byte length. It parks
  at `awaiting_approval`, inserts one API approval by
  `github:preview-reviewer` and chains `approval_submitted` with the
  returned vote and the one-vote quorum snapshot. After the plan succeeds,
  the fixture dispatches and starts `implement`.
- `gateless-run` follows the same generation path on `ungated-plan`,
  succeeds directly without a vote or decision event, then dispatches and
  starts `ungated-implement`. These are fixture handles for the workflow's
  `plan` and `implement` stages.
- `review-run` dispatches and starts only the agent stage `review`.

Postgres orders plan dispatch, creation, submission and implement dispatch.
Chain sequence orders the two events. Neither the daemon's terminal clock
nor audit timestamps establish that order. `TestApply_PlanDefectReadyApprovalOrder`
checks the stored rows and call order, including an error at each stage write.

Follow the [signed request recipe](../../../docs/acceptance-preview.md#plan-defect-ready)
using each run's own stage UUID, UTC dispatch in RFC3339Nano and 40-hex
base. Sign the exact mint bytes via `/v0/dev/sign` with its new signing key.
On `target-run`, use the returned bearer for step 1 and `run-readable`.
Expect 201, then 422 on repeat. Seed again for another success or for the
403 cross-run check. The gateless mint succeeds but reporting returns 409.
For `review` and the **dispatched** `trace-upload-target` → `target-run` →
`plan`, expect 409 on bound mint, 201 on a separately signed `{}`, then
403 `insufficient_scope` on the same run's report.

`TestPlanDefectPreviewPostgres` also drives signed uploads, revision and real
approval advancement on fresh variants. For the runner test only, a second
loopback handler without dev routes serves the same disposable database.
The actual runner refuses dev mode. The fake model uses its issued bearer
from a temporary Git worktree with a different HEAD from the initial checkout.

### implement-running

`target-run` keeps the first attempt isolated. Its stages in sequence are
`plan` (succeeded), `implement` (running), `acceptance` (pending) and
`review` (pending human approval gate). It has no artifacts, approvals or
audit rows. With no prior trigger or park, a signed category C implement
failure leaves the run running and retryable, with acceptance still pending.

Each other run has a single implement stage and one `stage_fixup_triggered`
row. The stage is its own approval gate, reopened from `awaiting_approval`
for pass 1. `Apply` resolves the handle into the audit envelope's fresh
stage UUID. The payload preserves the listed concern order.

| Run | Stage | State | Trigger actor | Delegation | IDs |
|---|---|---|---|---|---|
| `with-running-fixup` | `fixup-running` | `running` | agent `operator-agent/campaign` | `convergent_concerns` | 11 |
| `with-queued-fixup` | `fixup-queued` | `pending` | user `github:preview-operator` | absent | 10 |

The concern UUIDs are stable audit data. The fixture seeds no concern dispositions
or PRs. See the [preview recipe](../../../docs/acceptance-preview.md#implement-running)
for signed reports and reads. `TestEmbeddedScenarios_DeclaredShapes/implement-running`
and `TestApply_ImplementRunningFixupRoutes` check the declaration and the
stored rows across fresh calls.

## Format

Top-level keys: `runs`, `stages`, `artifacts`, `approvals`, `audit`.
Unknown YAML keys are refused (`KnownFields`). Handles (`key`) are
scenario-local. Run and stage IDs are minted on each call to `Apply`.

- `runs[]`: `key`, `repo`, `workflow_id`, `workflow_spec` (INLINE
  workflow document text, parsed with the `spec` package at validation;
  must declare `workflow_id`), `trigger_ref`, `state`
  (`pending|running|succeeded|failed|cancelled`).
- `stages[]`: `key`, `run` (run handle), `sequence`, `type`
  (`plan|implement|review|deploy|acceptance`), `executor_kind`
  (`agent|human`), `executor_ref`, `requires_approval`, `state`, and for
  `failed` a `failure_category` (A–D) plus optional `failure_reason`.
  `state` must be one the canonical walk can reach:
  `pending → dispatched → running → {succeeded | awaiting_approval | failed}`.
  Any other stage state (`awaiting_input`, `cancelled`, …) is refused
  because `Apply` could not materialize it.
- `artifacts[]`: `key`, `stage` (stage handle), `kind`
  (`plan|pull_request|deployment|acceptance|release_notes|grooming_report`),
  `schema_version`, `content` (inline JSON text; must parse).
- `approvals[]`: `stage`, `approver_subject`, `decision`
  (`approve|reject`), `comment`, `surface` (`api|ui|cli|github_comment|github_reply_comment`).
- `audit[]`: `run`, optional `stage`, `category` (must pass
  `audit.IsKnownCategory`), `actor_kind` (`agent|user|system`),
  `actor_subject`, `payload` (inline JSON text), optional `age`.

`Validate` fails closed on every shape above and names the offending
handle (or index); `TestValidate_Refusals` carries one row per branch.

### The `age` field

`age` is an OPTIONAL Go duration string (`"1h5m"`). `Apply` subtracts it
from its clock, so the row's `Timestamp` is `Now − age`; an absent `age`
dates the row at `Now`. This is what lets `trace-upload-target` seed a
spend baseline in PRIOR hour buckets: `spendalert.Evaluate` averages the
populated prior buckets inside its 24h window, so a ~$5 upload in the
seed hour OR the hour after trips `spend_alert` against the ≈$0.001
baseline. Guaranteed at every seed clock: the `2h` / `3h` / `4h` rows
populate three distinct prior buckets (seed-hour minus 2/3/4). The `1h5m`
row reaches seed-hour minus one only when the seed clock is at or past
:05 — `TestScenario_TraceUploadTarget_BaselineSurvivesHourBoundary` pins
that at 10:59:59Z (four buckets, youngest = seed-hour minus one) — while
an earlier seed folds it into the `2h` row's bucket, which
`TestScenario_TraceUploadTarget_EarlyHourSeedSharesBucket` pins at
10:02:00Z (three buckets, one summing $0.002, youngest = seed-hour minus
two; the alert still trips at ratio ≈ 3750). Seed and upload
contiguously — the baseline ages with wall-clock time. Backdated timestamps do not disturb the audit
chain: `AppendChained` links by sequence, not by timestamp, and
`TestApply_TraceUploadTarget_StageDispatchedWithBackdatedSpendBaseline`
recomputes every stored hash to prove it.

## Apply contract

```go
deps := devfixtures.Deps{Runs: runRepo, Artifacts: artifactRepo, Audit: auditRepo, Approvals: approvalRepo, Now: time.Now}
res, err := devfixtures.NewApplier(deps).Apply(ctx, "trace-upload-target")
// res.Runs["target-run"].ID, res.Runs["target-run"].Stages["plan"]
```

- **Narrow stores.** `RunStore` (`CreateRun`, `TransitionRun`,
  `CreateStage`, `TransitionStage`), `ArtifactStore` (`Create`),
  `AuditStore` (`AppendChained`) and `ApprovalStore` (`Submit`) name only
  the methods `Apply` calls. The real repositories satisfy them unchanged
  (`apply_pg_test.go`). `TestApply_ErrorBranches` uses fakes for the default
  walk. The interleaved walk injects faults through store decorators over
  Postgres in `TestApply_PlanDefectReadyApprovalOrder`.
- **Default order.** Except for the [interleaved plan writes](#plan-defect-ready),
  create runs first (leave `pending` alone and reach every other declared
  state through `running`), then
  stages in `sequence` order (stable across declaration order) —
  `CreateStage` then the canonical `TransitionStage` walk, with a
  `StageCompletion` carrying the declared category/reason on the `failed`
  step only — then artifacts (`ContentHash` = sha256 hex over the
  declared content bytes, the product's own convention; the JSONB column
  re-serializes on read), approvals, and audit rows (stage handle
  resolved to the minted id, `Timestamp = Now − age`).
- **Untenanted.** Runs are created with no account, `TriggerSource`
  `github_issue`, the inline spec bytes on the row and `WorkflowSHA` =
  sha256 of the spec; `enforceAccount` admits an anonymous caller, which
  is what the credential-less acceptance agent (ADR-050) needs.
- **Fresh rows every call.** Nothing is looked up or deduplicated;
  `Result{Scenario, Runs map[handle]RunResult{ID, Stages map[handle]uuid}}`
  maps every handle to the ids THIS call minted (`TestApply_FreshRowsPerCall`).
- **Fail closed, no rollback.** A nil store, a nil scenario or a
  scenario `Validate` refuses is rejected before any write. A store error
  mid-way returns an error naming the handle and leaves the rows written
  so far in place — the preview database is disposable, so partial state
  is reported, not unwound.
- **Audit clock.** `Deps.Now` dates audit entries. Nil means `time.Now`. Tests
  inject a pinned clock and assert exact backdates
  (`TestApply_BackdatesAuditRowsByAge`).

## Tests

| File | Needs | Pins |
|---|---|---|
| `devfixtures_test.go` | `pgtest.NewPool` for the implement-running and plan-defect-ready tests | plan report lifecycle, signed loopback preview and runner, classifier membership, implement fix-up routes, every `Validate` refusal, the two-way catalog binding, unknown-name `Load`, and the hour-boundary baseline property at pinned clocks. |
| `apply_test.go` | nothing (fakes embedding `run.BaseFake` / `audit.BaseFake`) | exact `TransitionRun` / `TransitionStage` sequences per declared state, the failed-step completion, sequence-order create, run/artifact/approval/audit params, `Now − age` backdating, every error branch, the `Applier` wrapper. |
| `apply_pg_test.go` | `pgtest.NewPool` | committed-state read-backs through the real repositories (chain links + recomputed hashes for the baseline rows; the split-parent-linked linkage rows listable by category) and fresh rows per call. |
