---
id: ADR-157
title: "Declared forge checks can satisfy a clean base-advance merge candidate, shadow first"
status: accepted
date: 2026-11-30
issue: https://github.com/kuhlman-labs/fishhawk/issues/5822
supersedes: []
superseded_by: []
amends: ["ADR-090", "ADR-092", "ADR-093", "ADR-112"]
applies_to: []
---

# ADR-157: Declared forge checks can satisfy a clean base-advance merge candidate, shadow first

## Context

- **What ADR-090 requires today.** A base-advance head needs a passing merge-candidate verify for exactly that SHA (ADR-090 D2). Only a runner verify-only pass running the declared `executor.verify` command produces one (D3).
  - ADR-092 D1 and D3 serialize those passes per base through `local-verify:<host>`, default limit 1 (`docs/adr/092-serialize-merge-candidate-verify-passes.md:52-65`).
  - ADR-093 D3's head-of-line cycle is advance, then pass, then merge.
- **The advanced head is a pushed pull-request head.**
  - ADR-090 D1 refuses a behind pull request.
  - `rebase_run_branch` advances the branch by a forge-side merge pushed to the PR branch (`backend/internal/server/rebase_branch.go:560-574`, `:658`).
  - The push starts the repository's pull-request CI on that head.
- **The merge already waits for that CI.** The queue's required-checks leg reads check runs listed for the head and judges them against the run's required-checks snapshot (`backend/internal/server/merge_queue_eligibility.go:314`, `:578-617`; `backend/internal/mergeoutcome/ci.go:136`). So a merge into an advanced base pays for the local pass and for the forge checks.
- **Measured on this repository, 2026-11-22 to 2026-11-30** (verify-pass speed analysis):
  - **Cost.** 84 local merge-candidate passes in 5.2 days, all with a cold cache. Gate wall time p50 23.7 min. Trigger to verdict, including the ADR-092 wait, p50 24.8 min and p90 40.7 min. 33.1 gate-hours in all.
  - **CI.** The required `CI Pass` on pull requests: p50 14.6 min, p90 18.8 min, with job queue latency about 0.
  - **Same head.** 79 of 93 local verdicts had a green `CI Pass` on the same head SHA. CI was green first in 76 of 82, by a median of 10.9 min.
  - **What the local pass found.** No defect that CI missed. Its three reds on heads with green CI were all from host load. CI failed eight heads the local pass passed, all on CI-only checks.
  - **By cause.** Of the 84 passes, 54 base-advance passes (21.3 h) had green CI on the head. This is an upper bound: none of this record's exclusions are applied.
- **Why only some heads.** `CI Pass` is not the declared verify command:
  - It has no patch-coverage gate.
  - It is an aggregate that treats skipped jobs as passing, and its Go legs are path-filtered on the pull request's own diff.
  - Its jobs run repository scripts the pull request can change.

  A clean product base advance of a head that already passed a full gate with patch coverage adds only base content. Every other head can carry lines that no patch-coverage gate has seen.
- **ADR-090 Option B.** It was set aside on four grounds (`docs/adr/090-verify-the-merge-candidate.md:61-64`):
  - **GitHub-specific.** That ground stands, so this record is opt-in and every other path keeps D3.
  - **A red result does not route.** Answered by D6: a red verdict yields to the operator.
  - **No gate on a fan-in tree before its pull request exists.** A fan-in head is never itself forge-judged.
  - **Customer configuration.** Answered by an explicit declaration plus provenance checks (D1, D3), which do not rely on branch protection.

## Options

- **A. Keep the local pass for every candidate.** No change. The forge's CI and the local pass keep judging the same head.
- **B. A repository may declare forge checks that satisfy a clean product base advance with no outstanding patch-coverage obligation; shadow first (recommended).** Narrow and opt-in. Every other head keeps D3.
- **C. Option B for every cause, with patch coverage moved into CI.** It needs CI changes this record cannot decide, and a contract for fan-in and conflict-resolution trees. Deferred to directions.
- **D. Broader verdict transfer (ADR-096).** 0 of 200 shadow classifications on this repository would have transferred. 149 of them had no passed source head to transfer from. It does not reach the cost.

## Recommendation

**Option B.**

**D1. Repository policy.** A workflow may declare forge-check satisfaction for merge candidates. It is repository policy under ADR-154 D1, read from the run's cached admission spec and never from the head.

**What the declaration names:**
- **Each satisfying check:** its check-run name, its GitHub App and its workflow file. Each must be a job that itself runs part of the declared verify command. A job that only aggregates other jobs' results is not coverage.
- **Jobs outside the verify command:** any jobs of those workflows that are not part of it.
- **The tested-tree mechanism:** `head_checkout`, meaning the declared workflow file checks out the pull request's head SHA. Any other mechanism needs an amendment.
- **CI-control paths:** the paths that disqualify a head (D4).
- **The fallback wait:** default 15 minutes.

**Rules on the declaration:**
- **It is all-of.** Every declared check must be satisfied.
- **It is operator-authored and an ADR-121 tier-I judge input,** as ADR-124 D5 makes `verdict_transfer`. Any change needs the Captain's adoption. The operator attests that the declared checks cover the declared verify command, minus patch coverage, for every head D4 does not exclude.
- **Its shape is a workflow-v2 additive field** under the schema-change checklist.
- **Without a declaration,** ADR-090 D2 and D3 are unchanged.

**D2. Eligible heads.** A head H is selected for forge checks only when all of these hold:
- **(a) A clean product advance.** H is the `merge_commit_sha` of a performed `branch_rebased` row on the run's chain:
  - its `new_head_sha` equals H;
  - its clean-advance check passed (ADR-112 R1(a)): H's parents are exactly the prior recorded head and the base tip.

  The prior recorded head is the content head, or a head that itself met (a). A head that classifies `base_advance` any other way keeps ADR-090 D3. That includes an operator-vouched head under ADR-090 Amendment 1, a fail-closed classification, and ADR-142's conservative cause.
- **(b) No outstanding patch-coverage obligation.** The content head is the newest head on the chain that is not a clean product advance. It must carry recorded evidence that patch coverage ran and passed, or found no applicable lines. That evidence comes from either:
  - the runner's full committed-tree gate, on a `pull_request_opened` or `fixup_pushed` head report of a run that is not a decomposition child;
  - or a `passed` local merge-candidate verdict with `gate_shape: full`.

  A full-form or passed verdict alone does not establish it. Patch coverage can be skipped while the command still exits 0 (`scripts/test:2746-2760`). The declared verify command therefore reports the outcome on a nonce-bound attest line, which extends the #4229 attest contract to passing runs. The runner records it on those reports and verdicts. A missing, unparseable or nonce-mismatched attest records `skipped`. Only `passed` or `not_applicable` satisfies (b). A verify command that emits no attest never satisfies (b); supporting one is a direction.

  A `child_pushed` report, a vouch row and a scenario-commit report are not evidence for (b). A content head of those kinds satisfies (b) only through a `passed` local merge-candidate verdict for exactly that head that recorded patch coverage. So a decomposed parent qualifies only after its fan-in head has a full local pass that recorded patch coverage, and an advance over a conflict-resolution head only after that head has one.
- **(c) The run is on GitHub, and H is not an ADR-150 train candidate.**
- **(d) D4 does not exclude H.**
- **(e) No transferred verdict.** The ADR-096 enforce-mode transfer decision for H completes before the verifier is selected. If enforce-mode transfer evidence exists for H, forge is not selected. The existing newest-by-chain-sequence local and transfer predicate is kept, including a later local failure and transfer revocation when enforcement is disabled. Holding a transfer does not by itself mean `passed`.

Every other head keeps ADR-090 D3.

**D3. Judging the declared checks.**

**Credit.** A check run is credited for H only when all of these hold:
- **App.** It has a declared name and was produced by the declared GitHub App.
- **Workflow.** It is a job of that workflow run's attempt, as the forge's job listing for the run reports it: an authenticated Actions job record whose `check_run_url` identifies this exact check run. The run is a workflow run of the declared workflow file, with event `pull_request`, for the run's own pull request and base ref, with head SHA H.
  - Credit establishes provenance independently of status or conclusion. A credited attempt satisfies a declared check only when both its job and its check complete with `success`. Suite membership and matching names are not enough.
  - A check run in the suite that is not such a job is never credited, and its presence under a declared name selects local.
  - The operator attests under tier I, with the declaration, that no job that runs pull-request-controlled code holds a credential that can create or update a check run of the declared App, and D4 holds that stable. A declaration without this attestation is never forge-selected.
- **Tested tree.** The declared mechanism is `head_checkout`. The declared workflow file is the base's, because D4 disqualifies any head that changes it.

The App and Workflow facts are established from authenticated forge reads by the server, never from a value a job reports. The tested-tree fact is the operator's tier-I attestation that every credited job checks out the pull request's head SHA, and D4 holds it stable. A check run listed at H with a declared name that fails a credit leg is not credited. Except where the Workflow leg or the Local list below says it selects local, it does not select local by itself: its failure counts against H, and its pass does not. A check run with an undeclared name is ignored by this record; the required-checks leg still judges it.

**How a check is judged:** per suite, as ADR-112 A3.1 judges required checks. Within a suite the newest attempt decides, including a pending attempt. Suites never supersede one another.

**What H's state becomes,** in order of precedence:
1. **Local**, when:
   - a credited newest attempt concludes `neutral` or `skipped`;
   - any job in the credited workflow-run attempt concluded `skipped`, unless the declaration lists it as outside the verify command;
   - a check run under a declared name in a credited run's suite is not a job of that run's attempt;
   - or a check run with a declared name, returned by the complete check-run listing at H, belongs to a workflow run of the declared file whose authenticated head SHA, pull request or base ref differs from the required one. Historical workflow runs that are not linked to candidate check runs at H do not take part in this rule.
2. **Failed**, when a credited or counted attempt concludes `failure`, `cancelled`, `timed_out`, `action_required` or `startup_failure`.
3. **In flight**, when a credited attempt is not completed, `stale` or unknown; when a listing is truncated; or when a declared check has no credited run yet.
4. **Passed**, only when every declared check has a credited `success`.

**D4. Disqualifying paths.** H takes the local pass when the run's diff against its merge base:
- touches a disqualifying path;
- is truncated or unreadable;
- or renames a file from or to a disqualifying path.

The set always contains the workflow spec path, `.github/workflows/**` and `.github/actions/**`. A declaration adds every repository path that controls CI execution, selection or aggregation, and may not remove the built-in three.

**D5. Selection, recording, freshness and the deadline.**
- **Selection.** The producer that writes H's `branch_rebased` row selects the verifier, forge or local, in the same detached tail and before any pass is triggered.
  - No reader writes a selection. A base-advance head with no selection row reads local.
  - If the selection append fails, H is local.
  - A later local selection (by D3, D4, the deadline, or an operator re-run below) is appended once. It governs every earlier row, and it is one-way.
  - Rows from the unselected source are recorded and never read for H.
- **Recording.**
  - A `check_run` or `check_suite` event, the queue's periodic re-probe, or the merge-candidate reconciler's sweep of forge-selected heads only triggers reconciliation. The same sweep applies the deadline. The verdict row is built from an authenticated forge read of every declared check at H, never from a webhook payload and never on a read path.
  - The row carries the complete D3 aggregate: names, app, workflow run, attempt, conclusion. No check output is embedded.
  - Reconciliation is serialized per head with the fallback selection. It never lets an observation of an older attempt supersede a row that recorded a newer attempt. A row recording a newer attempt supersedes an older row for H, including a `failed` one. ADR-090 D3's per-head idempotency governs local passes only.
  - A forge-selected H with no governing row reads `in_flight`. This is a new arm of the merge-candidate predicate (`merge_candidate_verify.go:1228`), which every reader uses: the merge gate, queue admission, the rebase arm, the gate view and `fishhawk_audit_complete` (ADR-090 A2).
- **Freshness at merge.** A governing `passed` row is necessary but not sufficient. At merge dispatch the server re-reads the declared checks at H under D3, and merges only when that live judgement is `passed`. This applies at queue merge-on-pass, inline `merge_run` and the delegated arm.
  - A live in-flight judgement holds the merge.
  - A live failure appends a `failed` row.
  - An unreadable or incomplete re-read never authorizes from a cached pass.
  - **The fence.** On every dispatch path, the final check of the verifier selection and governing verdict, the D3 re-read, and the dispatch are serialized with every source-changing transition for the same run and head. A local selection committed before dispatch invalidates every earlier forge authorization. A failed selection or verdict read, or a failed required audit append, holds the merge.
- **Deadline.** The declared wait runs from the `branch_rebased` row's time and is not reset by a restart. A forge-selected H still in flight at the deadline selects local, and the ADR-090 D3 pass starts through the existing admission.
- **Operator re-run.** An operator's verify-only re-run on a forge-selected H whose governing verdict is `failed` selects local for H, audited, and starts the D3 pass.

- **A transfer after selection.** A transferred verdict appended for a forge-selected H appends the one-way local selection for H. The existing local and transfer predicate then governs H, and the merge-time re-read does not apply.

**D6. A red forge verdict yields; it does not route a fix-up.**
- **The refusal.** The merge stays refused as `merge_candidate_verify_failed` with source `forge_checks`. It names `fishhawk_retrigger_ci` and `fishhawk_fixup_stage`.
- **The queue.** It treats the verdict as a checks-red yield. That adds one member to ADR-112 A3.1's closed retryable set. It is not ADR-093 D4's red-pass eject.
- **No automatic fix-up.** This amends ADR-090 D6 for forge-selected heads only.

**D7. The queue keeps ownership.**
- **No runner slot.** A forge-selected head takes no `local-verify` slot. ADR-092 D1's one live pass per base counts local passes only. ADR-092 D2's re-anchor applies to local passes only.
- **The queue entry stays.** A queue entry awaiting forge evidence keeps its merge intent, order, admission epoch and merge ownership.
- **The cycle.** ADR-093 D3 becomes advance, then forge verdict, then merge for a forge-selected head.
- **Idempotent transitions.** A durable forge-verdict transition drives queue completion and the `fishhawk_audit_complete` republish. It is idempotent across restarts.

**D8. What a forge pass is, and is not.**
- **It is** the green pass of ADR-093 Q1(a), as amended by ADR-112.
- **It is not** an ADR-096 D1 transfer source, and not a verified reference under ADR-090 Amendment 1. A content head under D2(b) also needs local evidence.
- **Changing any of these** needs an amendment of this record.

**D9. Shadow first, then enforce.**
- **Shadow (the default).** A declaration starts in `shadow` mode. The server selects, records and judges forge checks as D2 to D5 describe, but every eligible head still takes the ADR-090 D3 pass and the local verdict governs.
  - In shadow, the selection and forge-verdict rows are written as shadow records and no reader consults them. The predicate, the queue and the merge gate read exactly as they would without a declaration.
  - The record of the two verdicts measures agreement and the latency gain.
- **What governs.** A forge selection governs only when all three hold:
  - its row was written in enforce mode;
  - the run's cached declaration says `enforce`;
  - the server's forge-check mode is `enforce` at read time.

  The server mode is the rollback switch, as ADR-096's transfer mode is. Otherwise H reads as local-selected. A local pass triggered for H while it reads local-selected appends the one-way local selection.
- **Enforce.** Enforce mode makes D5 to D8 govern. It needs all three of:
  - the Captain's word;
  - ADR-121's bindings and protected merge condition operational for the declaration, as ADR-124 D5 requires for `verdict_transfer` enforcement;
  - a non-empty shadow record, its size and window named in the Captain's word, with no forge `passed` on a head whose local pass failed for a reason the Captain does not accept as host load.

**Unchanged:**
- ADR-090 D1, D4, D5, D7 and D8;
- the implement and fix-up committed-tree gates, which stay the agent's feedback loop;
- ADR-096;
- ADR-150 (train candidates keep its local contract: candidate push workflows may run, but their results are not credited);
- ADR-017: the base's required checks still gate every merge through the queue's checks leg.

On GitLab, ADR-090 D7's inability-to-probe residual is unchanged. This record adds neither forge substitution nor a guaranteed local merge-candidate gate there.

**Directions, not decided.** Each needs its own amendment:
1. forge checks for heads that fail D2(a) or (b), once the declared checks enforce patch coverage;
2. automatic fix-up routing of a red forge verdict, which first needs a way for the fix-up to observe a CI-only failure;
3. a `merge_ref` tested-tree mechanism;
4. crediting a forge pass as a transfer source or a verified reference.

## Decision

**Accepted 2026-11-30** by the Captain (1 of 1; manual ratification path, the ADR-113 D2 verb is not yet built; approver, errata and hashes in the ratification comment). Adopt **Option B**, D1 to D9 as stated in the Recommendation, with reviewer-supplied errata E1 to E6 accepted by the Captain at ratification. The Directions are not decided.

## Consequences

- **Gain, as an upper bound.** On this repository, at most 54 of 84 passes (21.3 of 33.1 gate-hours over 5.2 days) were base-advance passes with green CI on the head. D2 and D4 reduce that:
  - this repository's CI-control paths include `scripts/**`;
  - its Go legs skip on non-Go diffs, which D3 sends local;
  - its declared checks would be the leaf jobs, not `CI Pass`;
  - a run whose content head is a scenario commit or a vouched head with no local pass stays local. In `feature_change`, acceptance can push a scenario commit before the merge.

  Shadow mode (D9) measures the realized saving and latency before enforcement. Until ADR-121's bindings exist (#4731), the saving is zero and the shadow record is the product.
- **The wait.** A head that falls back pays the wait and then the local pass. This repository's `CI Pass` took p50 14.6 and p90 18.8 minutes, so its declaration should set the wait above the p90. The 15-minute default is a product default, not this repository's value.
- **Cost.**
  - The workflow-v2 field.
  - Audit categories for the forge verdict and the verifier selection.
  - The predicate's new arm, and the merge-time re-read.
  - Check-suite, workflow-run and job reads: the check-run client carries no workflow, job or tested-commit data today (`backend/internal/githubclient/checkruns.go:25-38`).
  - The runner's recorded patch-coverage outcome.
  - Queue transitions.
  - Fallback reason tokens on `get_run_status`, the gate view and `fishhawk_merge_run`.
- **This repository's adoption.** The operator authors the declaration. `head_checkout` needs `ci.yml` to check out the pull request's head SHA, which is a human-led CI change.
- **Record metadata.** amends: ["ADR-090", "ADR-092", "ADR-093", "ADR-112"]; supersedes: []; applies_to: []

**Risks and residuals.**
- **Base-side test changes.** Base-side tests that change what covers the run's lines are not re-checked by patch coverage on the combined tree. The run's own lines were gated on the content head.
- **Coverage attestation.** It is the operator's, under tier I. A wrong attestation lets a head pass a narrower gate than the declared verify command. The base's required checks still apply, and D9's shadow record is the check on the attestation.
- **Tested-tree attestation.** A wrong `head_checkout` attestation credits a run that tested the merge ref.
- **Late local verdicts.** A local pass started by the deadline can conclude after a late forge run. D5's one-way selection makes the local verdict govern.
