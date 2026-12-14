# backend/internal/auditcomplete

Audit-complete derivation (#229, #282, #947, #3092): derives the `fishhawk_audit_complete` blocking-check state on demand via `ComputeResult(ctx, runID, deps) (Result, error)`, which returns `{State, Missing[], Resolved[]}`. `Compute(ctx, runID, deps) (state, missing, error)` is a signature-identical thin wrapper that drops `Resolved`, so every pre-#3092 call site compiles and behaves unchanged.

## Sub-topics (full detail in docs/architecture/audit-complete.md)

- [The eight rules](../../../docs/architecture/audit-complete.md#the-eight-rules)
- [Normalization for rule 4](../../../docs/architecture/audit-complete.md#normalization-rule-4-specifics) (#302/#308)
- [Rule 2b decomposition trace resolution](../../../docs/architecture/audit-complete.md#rule-2b-decomposition-trace-resolution-3092-details) (#3092)
- [Rule 5 live-HEAD check](../../../docs/architecture/audit-complete.md#rule-5-live-head-check-details) (#282). The known set unions `operator_commit_vouched` `vouched_sha`s on each walked run's own chain AND its decomposition children (#3415 — rule 5 was the second reader of the vouch concept and never learned the exemption `server/lineage.go` honored); the seam constants `CategoryOperatorCommitVouched` / `VouchedSHAField` are exported from this package and aliased by the server. On a walked run that HAS decomposition children the known set ALSO unions that run's own fan-in integration merges — `slices_integrated` `integration_commit_shas` and `integration_commit_recorded` `merge_sha`, parent-chain only, gated on `len(children) > 0` so a non-decomposed recompute pays no extra reads (#3429 — the SECOND reader of the integration categories `server/lineage.go` already unions; a post-PR-open integrate-wave can advance the live head past the recorded PR-open tip). Its seam constants `CategorySlicesIntegrated` / `IntegrationCommitSHAsField` / `CategoryIntegrationCommitRecorded` / `IntegrationMergeSHAField` are likewise exported here and aliased by the server. A vouch, child-list, OR integration read error → `head_fetch_failed` (pending), never a silent under-population. The known set ALSO unions `conflict_resolution_pushed` `head_sha`s on each walked run's own chain AND its decomposition children (#3673 — the merge commit a SUCCESSFUL runner conflict-resolution pass authored and pushed; before this, the product's own sanctioned recovery path produced a commit its own gate called foreign and the operator had to `fishhawk_vouch_commit` it by hand). Its seam constant `CategoryConflictResolutionPushed` is exported here and aliased by `server.CategoryConflictResolutionPushed`. Rule 5 reads conflict rows only through `addConflictResolutionHeads`, once per chain. A read error also yields `head_fetch_failed` (pending).
- [Rule 6 review-presence gate](../../../docs/architecture/audit-complete.md#rule-6-review-presence-gate-947-details) (#947)
- [Rule 8 merge-candidate verify](../../../docs/architecture/audit-complete.md#rule-8-merge-candidate-verify-adr-090-a2-details) (ADR-090 A2 / #5409)
- [State output](../../../docs/architecture/audit-complete.md#state-output)
- [Integration points](../../../docs/architecture/audit-complete.md#integration-points)
- [Republish-on-drift](../../../docs/architecture/audit-complete.md#republish-on-drift)
- [Verifier mirror](../../../docs/architecture/audit-complete.md#verifier-mirror) (ADR-008 / #72)

## Recorded head and membership (#5160)

`LatestReportedHeadSHA` chooses the non-empty `head_sha` with the greatest
audit sequence across `acceptance_scenarios_pushed`, `fixup_pushed`,
`child_pushed` and `pull_request_opened`. `HeadReportCategoriesByPrecedence`
retains that read order for synthetic ties. Within one category the first
usable tied row wins. Timestamps and confirmation status do not rank reports.
A scenario push S1 followed by a fix-up F and an unchanged corpus leaves F
current. A later scenario push S2 makes S2 current.

The ordinary publisher, PR reopen, in-flight upkeep, drive cancellation and
webhook retry readers share that choice. A late PR-open or child report can
displace a confirmed F or S2 and redirect those decisions even if the forge
has not moved. A signature or authorization alone proves neither authorship
nor the live tip. ADR-141 D1–D5 requires exact PR-head or server-derived tip
confirmation for new fix-up, scenario and conflict reports on wired runs with
an installation, plus first-parent confirmation for scenarios and conflicts.
PR-open and child reports fall outside that decision (#5050, #5051).
Unwired runs, missing installations, misattribution and exhausted reporting
remain limits.

Rule 5 needs every known commit because the live head can differ from the
publish target. The five-category lineage ledger also includes conflict
pushes. Acceptance separately considers integration `merge_sha` seeds and
walks recorded advances (#4874). Sequence could order conflict pushes, but
conflict and fan-in merges have their own verification under ADR-090 D2.
Including them here would retarget writes and cancellations before an admitted
at-head publish and add fallible reads while still missing other advances.
ADR-090 A2 computes check state using the live head. Explicit overrides cover
specific events (#4397), leaving a possible merge block when the ordinary
target lags (#5087).

## Rule 6 (#947): review-presence gate

Rule 6 makes the ADR-027 advisory implement-review a pre-merge **presence** gate: `Compute` appends a pending-flavored `review_pending` missing item (state `pending`, never `fail`) while a configured `reviewers.agent` review is dispatched but not yet terminal, and `runImplementReviewLoop` republishes the Check Run green via `recomputeAndPublishAuditComplete` once it lands.

The present/in-flight decision (`auditcomplete.ReviewPresent`) is shared single-source with the ADR-036 merge-resolution hold (`server.checkImplementReviewSettled`), reusing the same `planReviewBackstop` so a dead reviewer can't wedge the gate; the advisory verdict stays non-blocking (any terminal kind clears it).

The MCP `fishhawk_get_run_status` surfaces a display-only `implement_review_merge_hint` mirroring the same pending condition for the local loop.

## Rule 8 (ADR-090 Amendment A2, #5409): merge-candidate verify of the live head

Rule 8 reads the merge-candidate verify state of the live PR head rule 5 read, through the nil-tolerant `Deps.MergeCandidate` closure (`MergeCandidateStateFetcher`). Production wires the merge gate's own predicate, `server.mergeCandidateVerifyState`, so the check and the gate cannot diverge; the server's state constants alias the exported `MergeCandidateStatus` values. `unverified` / `in_flight` → pending-flavored `merge_candidate_unverified`; `failed` → hard `merge_candidate_verify_failed`; a read error → pending-flavored `merge_candidate_check_failed` with a fixed detail (the raw error is logged, never published); an unknown answer → `merge_candidate_unverified`. A nil closure or no live head skips the rule. It makes nothing required on the forge.

## Acceptance short-circuit trace exemption (#1728 / #1748) is BASIS-keyed, not verdict-keyed

An acceptance stage the orchestrator short-circuited pre-spawn ships NO trace bundle yet is legitimately `succeeded`, so `Compute` exempts it from Rule 4's trace-required check. The exemption is keyed on the `acceptance_outcome_recorded` payload's **`basis`** field (`plan.AcceptanceBasisEmptyCriteria` / `plan.AcceptanceBasisAllSkipWithBasis`) — any other basis, or a normal validator-recorded verdict (which never sets `basis` at all), is NOT exempted and still requires its trace.

Because the key is the basis and not the verdict, #2347's change of that short-circuit verdict from `passed` to `not_validated` leaves the exemption firing exactly as before. That independence is a pinned regression test, not an assumption: `auditcomplete_test.go` asserts the exemption still applies to a `verdict: not_validated` entry carrying a known basis, and still does NOT apply to a validator-recorded verdict with no basis field.

A read failure on either the skip-marker or the outcome-entry query is transient and returned to the caller, so the gate never silently under- or over-gates.

## `stage_not_terminal` (E64.59 / #3190): the mid-flight pending carries its cause

`Compute`'s mid-flight guard — "any non-review stage is non-terminal → `pending`" — used to be the ONLY pending return that carried NO missing items. An empty list renders a Check Run whose `output.text` is null, so an operator staring at a permanently `in_progress` `fishhawk_audit_complete` had nothing to read and no action to take. #3190 is the run where that cost an hour and the documented manual heal also failed.

It now emits one pending-flavored `stage_not_terminal` item per non-terminal non-review stage. Two detail shapes:

- **Generic** — names the stage TYPE, its short id and its current STATE (`"acceptance stage 88538e1a is in state pending; the run is not terminal, so the audit chain cannot be assembled yet"`).
- **Action-bearing** — when the non-terminal stage is an ACCEPTANCE stage carrying a stage-scoped `acceptance_reopened` entry (a fix-up push invalidated its verdict, #1682), the detail instead names the re-open as the cause and states that the check clears on its own once acceptance settles. That is the exact strand #3190 reports: `reopenAcceptanceOnFixupPush` flips a settled acceptance stage back to `pending`, so every later recompute takes this branch forever.
- **The action-bearing shape is SPLIT on the stage's CURRENT state**, because the `acceptance_reopened` entry is HISTORY and never goes away. A stage still parked pre-dispatch (`pending` — what `run.ReopenAcceptanceStage` writes — or `awaiting_host_dispatch`) is told to re-dispatch and named `fishhawk_dispatch_stage`. A stage whose re-run is already in flight (`dispatched`, `running`, any other non-terminal state) is told its re-run is **already in flight**, named its live state, and told to wait. Keying on the entry alone kept recommending a re-dispatch the operator had already performed — a check read or republish taken after the operator follows the instruction would contradict the state it reports. Each half carries its own test — `TestCompute_ReopenedAcceptanceDetailNamesRedispatch` / `TestCompute_ReopenedAcceptanceAwaitingHostDispatch_NamesRedispatch` for the dispatchable pair, `TestCompute_ReopenedAcceptanceInFlight_DoesNotNameRedispatch` for the in-flight pair.
- **BOTH the split and both sentences are SINGLE-SOURCED from `run.AcceptanceBlockerAdvisory`** (E64.63 / [#3222](https://github.com/kuhlman-labs/fishhawk/issues/3222)). The former local `acceptanceAwaitsRedispatch` helper is GONE, and with it the paragraph that used to declare its duplication of `run.acceptanceIsDispatchable` deliberate: both surfaces now call the ONE exported `run.AcceptanceIsDispatchable`, and the sentences come from the ONE renderer that also feeds the #3116 fix-up refusal, the `fishhawk_merge_run` checkpoints and the `next_actions` merge arms. The rendered detail is BYTE-IDENTICAL to what #3190/#3224 shipped — the three tests named above pass UNMODIFIED, which is that proof — and `TestStageNotTerminalDetail_SingleSourcedFromRunRenderer` pins the stronger EQUALITY (`detail == run.AcceptanceBlockerAdvisory(shortID, state, true, checkTail)`) so a future edit to either side cannot silently reintroduce the copy. The `categoryAcceptanceReopened` literal stays a literal, for the reason given below.
- **The entry is correlated with the stage's OWN id, never matched by category alone** (#3222 binding condition 1). A run can carry more than one acceptance stage in its history; a stale entry from an earlier one must not draw the stronger "a fix-up re-opened this" claim about a stage nothing re-opened. `TestCompute_ReopenedAcceptanceScopedToStage` drives a NON-MATCHING scoped entry and asserts the generic wording — an absence-only test passes just as happily against an unscoped implementation.

Invariants:

- **The STATE is unchanged.** The mid-flight branch returns `StatePending` DIRECTLY, so a mid-flight run is `pending` before and after — never `fail`. `TestCompute_MidFlightPendingIsNotFail` pins that, and the discriminating mutation is flipping that return to `StateFail`. `stage_not_terminal` is ALSO registered in `onlyPendingFlavored`'s pending-flavored list, but read that honestly: because the branch returns directly, that switch is not consulted on this path, so the registration is a defensive CLASSIFICATION with no reachable discriminating mutation today — correct if a future refactor ever routes this kind through the fail→pending demotion, and measured GREEN under its own deletion rather than assumed load-bearing.
- **The early-return placement is unchanged**, so no rule below the guard starts running on a mid-flight run.
- **The `acceptance_reopened` lookup FAILS OPEN.** A read error degrades to the generic detail and is NEVER returned as a `Compute` error — this lookup only sharpens wording, and turning a legible pending into a 500 would be the opposite of what #3190 is for. Deliberately the opposite posture from the skip-marker and outcome-entry reads above, which decide whether a stage is in scope at all and so must surface transiently.
- The category string `"acceptance_reopened"` is a LITERAL here, duplicating `server.CategoryAcceptanceReopened`: `auditcomplete` cannot import package `server` (the server depends on it), the same reason `"acceptance_outcome_recorded"` is a literal in the same function. The duplication is unguarded by the compiler; `server.TestFixupStrandedMerge_DerivedDetailReachesForgeAndOperator` drives the entry through the server's OWN reopen path, so a rename on either side reddens it.

Why the check does not clear itself: the acceptance stage genuinely re-opened, so the pending is CORRECT. This change makes the block legible and self-clearing — once acceptance is re-dispatched and settles, the run recomputes to pass through the product's own path. Auto-re-dispatching a re-opened acceptance stage would decide on the operator's behalf that a re-opened validation need not re-run, which changes #1682's semantics; that is tracked separately, not decided here.


**Headline (#4801).** Each `stage_not_terminal` item also carries `MissingItem.Headline` (`json:"-"`, never on the REST wire, so `GET /v0/stages/{id}/checks` and the merge refusal's `audit_complete_missing` stay byte-identical): `<type> stage <id8> <state>`, plus for an acceptance stage ` — re-opened by a fix-up push, not re-dispatched` (dispatchable + stage-scoped `acceptance_reopened`), ` (not dispatched)` (dispatchable) or ` (in flight)`. `stageNotTerminalItem` reads the entry ONCE for both Detail and Headline and fails open. `HeldHeadline(missing)` picks the first ACCEPTANCE item's headline (else the first item's, else its Kind) with ` (+N more)`; the publisher's pending title is `Held: <HeldHeadline>`.
## Rule 2b (#3092): decomposition trace resolution is NEVER an exemption

A decomposed run's parent implement stage is the fan-out stage — it parks `awaiting_children`, spawns no agent, and by construction can never carry a trace — so rule 2 was unsatisfiable for every decomposed run and the required check could never go green.

`ComputeResult` now RESOLVES that evidence through the fan-out instead of exempting the stage: when the parent implement stage has a trace gap and the run has decomposition children (`run.ListRunsFilter.DecomposedFrom`), it reads each child run's own implement-stage `trace_uploaded` entries and satisfies the parent's requirement only when every executed child is trace-complete. A child genuinely missing a trace still FAILS, naming the child run id and the child stage id. Only the implement stage is eligible — the misses are partitioned by owning stage id through a parallel slice returned by `missingTraces` (never a `Detail` string match, and never a new field on the wire-serialized `MissingItem`), so a plan/acceptance trace gap passes through verbatim.

The five fail-closed branches:

- **Non-terminal child implement stage** (`pending`, `running`, `awaiting_*`) → the parent's opaque `trace_missing` items are replaced by a single pending-flavored `children_pending` item. State `pending`: the requirement stays UNSATISFIED and the merge stays blocked exactly as `review_pending` blocks it today — it is not-yet, never a pass.
- **Zero contributors** (every child cancelled, or carrying no implement stage) → NO `Resolution`. A `Resolution` is a positive claim naming the child runs that actually supplied the evidence, so it is CONSTRUCTED from a non-empty contributor set rather than checked after the fact; the parent's own items stand.
- **Child audit chain does not verify** → the child contributes NOTHING, however trace-complete it looks, and the parent's items are replaced by a `chain_invalid` (hash mismatch) / `chain_unrecoverable` (read or re-hash failure) item naming that child. State `fail`; neither kind is pending-flavored. Rule 4 verifies the PARENT chain only and a child may never be chain-verified anywhere else, so without this a tampered child's entries could carry a decomposed parent's required merge check green — an audit-integrity hole unique to decomposed runs. The verification runs BEFORE the child's `trace_uploaded` read, because those rows come out of the same chain.
- **Page-ceiling overflow** — the child query is paginated to exhaustion (`childPageSize` 100, `childPageCeiling` 100 pages) because the plan schema declares no `maxItems` on `decomposition.sub_plans`; reaching the ceiling without a short page means the child set was read only in PART, so no resolution is emitted and the parent's items stand. A truncated read can never become a pass.
- **No children** (a flat run) → unchanged, byte-identically.

Every read that decides WHICH evidence to look at (child query, child stages, child traces) surfaces a **transient error** so the caller retries — never a silent pass. The child-chain read is the deliberate exception, mirroring rule 4 on the parent's own chain: a failed read or re-hash becomes a `chain_unrecoverable` missing item, so an unreadable child chain gates the merge rather than looking like a retryable blip.

Child PROVENANCE is not separately checked: a run row carrying `decomposed_from == parent` is taken as a legitimate child. `decomposed_from` is not caller-settable (`server.createRunRequest` has no such field), and the only writers are the fan-out paths, which already hold the parent run — so forging one requires the direct database access that would equally let you forge the parent's own evidence.

`Resolution` is surfaced as evidence: the checks endpoint carries it as `resolved[]` on the audit-complete row and the published Check Run's pass summary names the satisfying child runs.
