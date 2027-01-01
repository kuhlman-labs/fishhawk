# backend/internal/server: Merge-candidate verification and the merge queue

Split out of `backend/internal/server/README.md` (the index) on 2026-10-29 so concurrent runs stop colliding on one file. Section text is moved verbatim.

## Merge-candidate held-pass queue (`merge_candidate_queue.go`, ADR-092 / E83.85 #4200)

Serializes ADR-090 merge-candidate verify passes per `(repository, base ref)`:
ONE live pass per base, every other one held FIFO with no runner slot. The
store is `backend/internal/mergequeue` (its README is the persistence
contract); this module owns WHEN each store method runs and what reason a
settle carries.

- **Wiring.** `Config.MergeQueue` (`mergequeue.Store`), set in
  `cmd/fishhawkd/serve.go` to `mergequeue.NewPostgresStore(pool)` next to
  `Config.Concurrency`. nil (or no `Config.GitHub`) = serializer OFF:
  `startMergeCandidateVerifyPass` takes ADR-090's direct start unchanged, so
  every fake-backed test is unaffected.
- **Enqueue.** `startMergeCandidateVerifyPass` routes `base_advance` and
  `conflict_resolution` through `serializeMergeCandidateVerifyPass`: no
  declared verify command → `not_required`, nothing queued; otherwise Enqueue
  (new → held at the tail; same base → re-anchored in place) and pump the
  base, then answer from the run's entry. HELD → start state `held` with its
  position and the live run (no trigger, no re-open, no slot; an older stale
  undispatched pass is settled first, see the #4811 bullet). Admitted by
  this pump → the admission's answer. Already live → the pass is started for
  the new head directly. `fan_in` is NOT serialized (it gates the
  consolidated review that precedes approval); it still routes through
  `local-verify:<host>` because routing keys on the live trigger. The D5
  fan-in hold starts its pass as `fan_in` whatever the head classifies as
  (#4812, § "Consolidated fan-in verify hold").
- **Pending replacement (D2).** `beginMergeCandidateVerifyPass` (the direct
  start): a live trigger for an OLDER head whose implement stage is
  `pending`/`awaiting_host_dispatch` is replaced by appending a trigger for
  the new head carrying the old `prior_state`/`reparked_review_stage_id`;
  no second re-open. A dispatched/running pass keeps the "stage is in state"
  refusal. Since #4811 the arm runs under the implement stage's admission
  fence when an Orchestrator is wired (`tryHoldStageAdmission`, bounded by
  `stageAdmissionTryWait`, re-entrant on a fence-marked context): a fence it
  cannot take answers a
  `Transient` refusal naming the busy fence, so admission `Unadmit`s the entry
  back to held rather than ejecting it `pass_not_startable`.
- **Stale pending pass on held/not_queued (#4811).** The `held` and
  `not_queued` answers return before `beginMergeCandidateVerifyPass`, so the
  replacement arm above never runs on them. Both now return through
  `answerQueuedWithoutPass` (`merge_candidate_supersede.go`): under the
  implement stage's admission fence it settles an UNDISPATCHED pass
  (`pending`/`awaiting_host_dispatch`) whose trigger names a head the run has
  moved past — a recorded head write sequenced after the trigger, or the
  producer's new head — as `merge_candidate_verified{not_executed}` with a
  `superseded:` reason, restores the stage to the trigger's prior gate and
  re-parks the review, so the slot waiter cannot dispatch the old pass on the
  new branch. The settle is pinned to the checked trigger's sequence: a
  replacement appended since detection stays live (`trigger_replaced`, nothing
  written). A dispatched or running pass is left to its runner's `head_moved`
  not_executed (#5164). A busy fence is a WARN with no settle (the
  host-dispatch marker check is the backstop). Advance runs after the fence
  is released, and only when the settle step is `settled` or
  `restore_failed` (so the failure path stays in force), the caller did not
  already hold the fence, and an Orchestrator is wired. An unreadable stage
  list or merge-candidate chain turns the `held`/`not_queued` answer into a
  refusal (nothing started; re-invoke
  `fishhawk_rebase_run_branch`). Residual: the window between the record's
  trigger read and its append is closed only by the process-local fence (one
  fishhawkd per database).
- **Pump + admission.** `pumpMergeCandidateQueue(base)` loops: a live entry
  whose run is terminal is dropped `run_terminal`; otherwise `AdmitNext`.
  `admitMergeCandidateEntry` re-reads the run and PR: run terminal → dropped
  `run_terminal`; PR merged → dropped `pr_merged_externally`; PR closed →
  dropped `pr_closed`; behind → `advanceRunBranch` under the system actor
  (`system:merge-candidate-verify`, so `branch_rebased` + the lineage vouch
  carry system provenance); conflict → ejected `advance_conflict`
  (`fishhawk_rebase_run_branch` resolves and re-queues); then re-anchor and
  act on `mergeCandidateVerifyState`: unverified → start (refusal → ejected
  `pass_not_startable`, except a `Transient` refusal — begin's
  superseded-fix-up arm, #4391, its fenced pending-replacement arm, #4811,
  or its unfinished merge-window-refusal arm, #5753, missing its bounded
  admission fence or failing its read or undo — which
  `Unadmit`s like the transient failures below), in_flight → phase `verifying`, passed/not_required →
  phase `passed`, failed → ejected `verify_failed`. A TRANSIENT failure (run
  or PR unreadable, behind-probe error, non-conflict advance refusal,
  re-anchor error) `Unadmit`s the entry back to held at its original place
  and stops the pump. A crash mid-admission is recovered by the store's
  stale-admission re-claim on the next pump.
- **Admission context (#4303).** Each admitted entry (its `admitted` row and
  `admitMergeCandidateEntry`) runs on `mergeCandidateAdmissionContext`:
  detached from the caller's cancellation and bounded by a FRESH
  `mergeCandidateQueueHandOffBudget`, on every trigger path (periodic pump,
  webhook PR-resolution hook, verdict and cancel hooks, the re-open release,
  a rebase's serialize). So neither a departed webhook sender nor fishhawkd's shutdown
  signal can cut the re-anchor, the pass start or the recovery `Unadmit` and
  strand an entry live in phase `admitted`. The caller ctx gates only the
  TOP-LEVEL `AdmitNext` (and the live-entry check): a cancelled pump claims no
  new entry. An admission that settles its entry pumps the base again on its
  own detached context, so a nested chain's admissions keep running after a
  shutdown signal until `Server.Shutdown`'s drain closes (a cut admission is
  re-claimed after `mergequeue.AdmissionStaleAfter`). A webhook hand-off chain
  is therefore no longer bounded as a whole: each admission is, and the chain
  is bounded by its number of held entries (and
  `mergeCandidateQueueMaxAdmissions` per pump). `mergeCandidateQueueOnPRResolved`
  keeps its own detached, budgeted context for its entry read and settle.
- **Verdict / merge / close hooks (D4).** `recordMergeCandidateVerified`
  (non-duplicate append) → `mergeCandidateQueueOnVerdict` for the run's LIVE
  entry anchored at that head: failed → ejected `verify_failed` + pump;
  passed → phase `passed` (holds the line until merge, or until a re-open
  releases it, below); not_executed →
  phase `unverified` (holds the line; the operator's next
  `fishhawk_rebase_run_branch` re-triggers). `resolveReviewStageOnMerge`
  calls `mergeCandidateQueueOnPRResolved` FIRST, before the ADR-036
  implement-review early return (a forge-side merge is a fact regardless of
  review bookkeeping): merged → live entry `merged` / held entry dropped
  `pr_merged_externally`; closed → dropped `pr_closed`; settling a live entry
  pumps its base.
- **Release + read seams.** `releaseMergeCandidateQueueForRun(ctx, runID,
  reason)` drops the run's active entry and pumps (the cancel hook passes
  `run_cancelled`); `mergeCandidateQueueForRun` returns the run's active
  entry, held position and live run for `GET /v0/runs/{id}`'s
  `merge_candidate_queue` block (omitted with no entry, a nil store or a read
  error) and the merge gate's `409 merge_candidate_held` (a HELD run's merge
  is refused before the behind check, naming its position, the live run and
  that admission is automatic; next step `fishhawk_get_run_status`). With
  ADR-093 slice 1 that refusal answers only a run that is NOT merge-queue
  eligible: an eligible held run's merge call records merge intent and
  answers `202 queued` instead (§ "Merge queue").
  `releaseMergeCandidateQueueOnReopen(ctx, runID, reason, heldToo)` is the
  re-open release below.
- **Re-open release (#4352).** A run re-opened for agent work, or whose head
  was reset, stops holding the line: `releaseMergeCandidateQueueOnReopen`
  reads the run's active entry and settles it `dropped` through
  `settleMergeCandidateQueueEntry` (the `merge_candidate_queue_settled` row
  carries `reason`, `from_state`, `phase`, `anchored_head_sha`; a LIVE entry
  pumps its base so the next held entry is admitted at once). Call sites, each
  on `context.WithoutCancel` like the cancel hook: `fixupStageAs` AFTER
  `run.FixupStage` admits the re-open (`reopened_for_fixup`; covers the HTTP
  verb, campaign auto-drive, acceptance triage and the ADR-090 D6 route, which
  finds the entry already ejected `verify_failed` and is a no-op);
  `startConflictResolutionPass` AFTER its re-open
  (`reopened_for_conflict_resolution`); `handleResetRunBranch` AFTER the
  force-update (`head_reset`). The two agent re-opens drop a HELD entry too
  (admitting it mid-pass would auto-advance the branch under the running agent
  and eject it `pass_not_startable`); the reset drops a LIVE entry only, since
  admission re-anchors a held one to the PR's current head (ADR-092 D2). A
  refused re-open or reset returns before the call and touches no entry; an
  unreadable entry WARN-logs and changes nothing. The verdict is untouched: a
  no-op fix-up's head still reads `passed`, only the line POSITION is lost
  (the release fires at routing time, before the agent can say whether the
  head moves). The run re-enters at the TAIL on its next serialized pass (a
  rebase or base advance), per ADR-093 Q2. A rebase of the live holder is NOT
  a release: it re-verifies the new head as the line's own work (D2).
  **Latency.** The pump is synchronous: releasing a LIVE entry runs the next
  admission (auto-advance merge + pass start) before the verb returns, and an
  admission that ejects its entry admits the next, so the fix-up's
  orchestrator dispatch (the release sits BEFORE `Orchestrator.Advance` in
  `fixupStageAs`) and the HTTP fix-up 200 / rebase 202 / reset 200 can each
  be delayed by up to (number of held entries ejected in the chain + 1) ×
  `mergeCandidateQueueHandOffBudget` (one budget per admission the chain
  runs, the final non-ejected admission included), not one budget. Each admission has its
  own detached budget (#4303); the chain is bounded by the held entries and
  `mergeCandidateQueueMaxAdmissions`. Tests: `merge_candidate_queue_test.go`
  (`TestMergeCandidateQueue_FixupReopen*`, `RefusedFixupKeepsTheLine`,
  `FixupNoOpKeepsPassedVerdict`, `ReleasedHolderReentersAtTail`,
  `ConflictResolutionReopenReleasesTheLine`) and `reset_branch_test.go`
  (`TestResetRunBranch_*MergeCandidate*`).
- **Audit categories** (INTERNAL — not issue-comment activity; registered in
  `audit/categories.go`, pinned by `TestKnownCategories_MergeCandidateQueue`):
  `merge_candidate_queue_held`, `merge_candidate_queue_admitted` (`readmitted`
  on a stale re-claim), `merge_candidate_queue_reanchored` (`at_admission` on
  the auto-advance), `merge_candidate_queue_settled` (state + `reason` +
  `from_state`). Best-effort, system actor, written after the store's
  transaction committed; a lost row never unwinds a queue move.
- **Periodic pump.** fishhawkd pumps every base `mergequeue.Store.ActiveBases`
  reports (a base with a held or live entry) once at boot and then every
  `MergeCandidateQueuePumpInterval` (1 minute) via
  `StartMergeCandidateQueuePump` / `PumpMergeCandidateQueues`, started from
  `backend/cmd/fishhawkd/serve.go`. The signal ctx it runs on gates only the
  ticker and NEW admissions; an admission the loop already claimed runs
  detached to completion. The loop joins `Server.bgMergeQueuePump`, so
  `Server.Shutdown` drains it (and the admission it is running) bounded by
  `Config.ShutdownTimeout` (default 15s, not the 120s admission budget): an
  admission whose tail outlasts the drain window is still cut at process
  exit, as on the webhook/cancel paths `http.Shutdown` drains under the same
  timeout. `StartMergeCandidateQueuePump` and `StartMergeQueueYieldReprobe`
  join the group before their goroutine starts, so a SIGTERM right after the
  start is drained too (#6017). Each tick reuses `pumpMergeCandidateQueue`,
  which drops a LIVE entry whose run is terminal (`run_terminal`) and re-claims
  a stale admission, then admits the next held entry. So a run that fails or
  is swept by any path other than the REST cancel (which releases at once)
  holds its base for at most ONE pump tick, and a crash mid-admission
  self-heals within `mergequeue.AdmissionStaleAfter`. Manual pump:
  `fishhawk_rebase_run_branch` on any held run of that base (its re-enqueue
  pumps the base). Not covered: a merge that lands without the
  `pull_request.closed` webhook leaves a `passed` entry live until a pump
  settles it some other way (#4289).
- **Tests.** `merge_candidate_queue_test.go` runs the REAL rebase handler,
  `mergequeue.PostgresStore`, Postgres run AND audit repositories over ONE
  pgtest pool with a multi-PR fake GitHub: the end-to-end wave (A live, B
  held, re-anchor, hand-off on merge with auto-advance under the system
  actor, B admitted through `local-verify:<host>`), pending replacement, the
  hand-off under an unsettled implement review, and one test per eject/drop
  mode. #4303 adds: the periodic pump's admission surviving a cancelled signal
  ctx (`PeriodicPumpSurvivesSignalCancellation`), a strictly later deadline
  per chained admission (`AdmissionBudgetIsPerEntry`), a cancelled pump
  admitting nothing (`CancelledPumpAdmitsNothingNew`), Shutdown draining the
  loop and staying bounded (`TestShutdown_DrainsMergeCandidateQueuePump`,
  `TestShutdown_MergeCandidateQueuePumpDrainBoundedByDeadline`, each taking
  the `entered` handoff so the loop's `Add` happens-before `Shutdown`), and
  `AdmissionBranches` (already failed / in_flight / passed at admission, an
  unresolved post-merge head, a re-anchor error, no installation, and a
  pending-replacement trigger-append failure, which TODAY ejects
  `pass_not_startable`). #4811 adds the stale-pass producer arm through the
  real rebase handler, each asserting the superseded row and the restored
  stage BEFORE any host-dispatch marker POST:
  `HeldRebaseSupersedesStalePendingTrigger`,
  `NotQueuedRebaseSupersedesStalePendingTrigger` and
  `HeldRebaseLeavesDispatchedPassToRunner` (the fixture wires no Orchestrator,
  so the fence and Advance are pinned fake-backed in
  `merge_candidate_supersede_test.go`).

### Scenario commits: exact-head classification ([ADR-142](../../../../docs/adr/142-merge-verification-after-scenario-commits.md), #4874)

An acceptance scenario-corpus commit C (an `acceptance_scenarios_pushed` row)
is classified by rule 4a of `mergeCandidateVerifyState`
(`scenarioCommitObligation`, `merge_candidate_verify.go`), AFTER rule 4 (an
operator-vouched live head) and BEFORE rule 5 (the decomposed-parent
`fan_in`). Applicability: every requirement below holds only with a declared
verify command (ADR-090 D4: none → `not_required` first, no arm runs), and is
ENFORCED at merge only where the existing forge probe works. Rule 4 still
decides an operator vouch of exact live C, with its existing reference.

- **A recorded D2 obligation survives the commit (D1).** When the newest
  non-no-op recorded head write before C is a performed `branch_rebased`, a
  `conflict_resolution_pushed` or a fan-in integration, C needs passing
  evidence at EXACTLY C, with that producer's cause (`base_advance`,
  `conflict_resolution`, `fan_in`). The scenario commit is not a fourth
  producer: it PRESERVES an obligation recorded by an ADR-090 D2 producer, and
  a runner-gated root keeps today's answer. A report's `base_sha` can never
  clear a recorded obligation. A `branch_rebased` whose `already_up_to_date`
  decodes true is a no-op and is skipped before selection (the rebase verb's
  up-to-date arm records one each time); an undecodable row or a missing flag
  reads as performed. A `branch_reset` does not discharge it (one extra pass,
  never a wedge).
- **Runner-gated terminal (D2).** A chain whose reported terminal is the
  newest runner-gated head, with no later recorded producer, falls through:
  `not_required` on a standalone run and the existing `fan_in` on a parent.
- **Vouched terminal (D2), the isolated reference.** When the walk resolves to
  an operator-vouched terminal and D1 does not already decide, the vouch
  ladder runs on the terminal with ONE change to its reference: the newest
  verified head by chain sequence EXCLUDING the terminal and EVERY head an
  `acceptance_scenarios_pushed` row on the chain reports
  (`classifyScenarioTerminalVouch`). So no head a scenario row reports, C or
  any intermediate or forked scenario commit, can remove the cause, whatever
  its result or its position relative to the vouch. A nonempty cause is
  returned; an EMPTY cause falls through, so a standalone run reads
  `not_required` and a parent keeps its `fan_in`. A directly vouched live
  head (rule 4) keeps its existing reference, which can be a passed scenario
  commit, and so can read `not_required` where a scenario commit on the same
  chain reads `unverified`: that difference is deliberate, and this amendment
  hardens no direct vouch.
- **Unresolved chain (D3).** A missing, malformed, empty, self-referencing,
  cyclic or unrelated base with no recorded requirement answers `base_advance`
  on a probeable run: a CONSERVATIVE requirement, not evidence that a base
  merge occurred (the 409 wording residual is #5090). A deployment that
  cannot probe keeps the ADR-090 D7 residual (`not_required` with a WARN),
  but only when no requirement is already recorded.
- **Exact-head evidence (D5).** Passed or failed comes only from a verdict at
  exactly C; a result at M, an intermediate C1 or a predecessor neither clears
  nor fails C, no verdict is inherited and no transfer row is fabricated
  (transfer modes unchanged; a shadow or off transfer is not evidence).
- **D7 gate reach.** `mergeCandidateGate` returns ungated with its WARN
  BEFORE reading any state on a deployment that cannot probe. There a state
  reader (the rebase up-to-date arm, the gate view) can report a recorded
  requirement as `unverified`, but the merge is not refused: `unverified`
  does not mean blocked on such a deployment.
- **A parent's pass at C.** With a declared verify command on a probeable
  deployment, a decomposed parent whose acceptance writes C generally owes
  one pass at exactly C under the EXISTING classification: `fan_in` by the
  direct route when the integration write is the newest head write before C
  (ADR-092 D1, not serialized), and the newer producer's own cause and queue
  route when a rebase or conflict push is newer.
- **Recovery** is the existing route and promises no immediate pass. The gate
  answers 409 `merge_candidate_unverified` naming `fishhawk_rebase_run_branch`
  (unless `mergeQueueEnqueueArm` takes the run first: `fishhawk_merge_run`
  then answers 202 with merge intent, and merge-on-pass still needs the pass
  at C). The rebase verb's already-up-to-date arm reads `unverified` at C and
  calls `startMergeCandidateVerifyPass` for C. `base_advance` and
  `conflict_resolution` go through the ADR-092 queue: with no active entry
  only a merge-queue-eligible run is admitted, otherwise the answer is
  `not_queued` naming the reasons (for example `not_approved`,
  `acceptance_not_eligible`), with no entry, no trigger and nothing
  re-opened. Because C moves the head, a dismiss-stale repository drops the
  forge approval, so the operator re-approves at C before the verb can queue
  the pass, and on ANY repository merge-on-pass's fold needs an approval
  covering exactly C (a scenario commit is not a clean base advance). An
  eligible run behind another run's live pass answers `held`: a queue hold
  is NOT a dispatched pass. A failed verdict at C refuses
  `merge_candidate_verify_failed` with the existing fix-up and re-run routes.

Pinned by `TestMergeCandidateVerifyState_ScenarioCommit`,
`TestMergeCandidateVerifyState_ScenarioTerminalVouch`,
`TestMergeCandidateScenarioCommit_GateRefusesThenRebaseStartsExactHeadPass`,
`TestMergeCandidateScenarioTerminalVouch_GateRefusesFinalHeadThenRebaseStartsPass`,
`TestMergeCandidateGate_CannotProbeStaysUngatedWithScenarioObligation` and
`TestMergeCandidateScenarioCommit_QueueRecoveryNeedsCurrentApprovalAtC`
(`merge_candidate_verify_test.go`), with the isolated-reference seam in
`TestVouchedHeadProbe_ReferenceExclusion` and the unchanged direct path in
`TestClassifyVouchedHead_DirectKeepsScenarioEvidence`
(`merge_candidate_vouch_reference_test.go`).

## Merge queue (ADR-093 slice 1, E87.4 / [#4295](https://github.com/kuhlman-labs/fishhawk/issues/4295))

ADR-093 D1, D2 and D7 on the ADR-092 queue above: the same store rows, FIFO
order, one-live-per-base rule and lock order, plus the operator's merge
intent (`merge_intent_at`, migration 0107; `backend/internal/mergequeue`
README). Merge-on-pass is slice 2 (§ "Merge-on-pass (ADR-093 D3/D6)"
below); eject/promote and durability are slices 3-4.

- **Eligibility (`merge_queue_eligibility.go`, D1).** One predicate decides
  queue ADMISSION, not only the merge. It writes no verdict, intent or queue
  row; its one write is leg (d)'s idempotent child-slice concern reconcile
  (below). Every read error, and a failed reconcile, is `undeterminable`,
  which is NOT eligible. Four legs, each on the existing
  single-source helper: (a) review gate approved — the LATEST implement
  review round (`implementReviewRound`, read-only) has a TERMINAL entry for
  every configured agent reviewer (no started round, fewer terminals than
  configured: `review_pending`; an unreadable round: `undeterminable`),
  review coverage complete, and when the review stage declares an approval
  gate a LIVE forge approval by an `approvals.members` identity (any live
  approval when members is empty) and no reviewer whose latest
  non-comment review is CHANGES_REQUESTED (`changes_requested`, approval
  gate declared only). Those approval sub-legs apply to the ENTRY variant
  and the anchor-less ADMISSION variant (the ADR-092 rebase-path enqueue);
  an intent-bearing ADMISSION evaluates NO approval, only the ADR-112 R2
  veto through the forge-approval fold (merge-on-pass's in-lock fold judges
  the approval and waits, then yields, ADR-112 R3), and the MERGE variant
  reads no forge review at all. A
  spec that was READ and declares no review stage or no approval gate passes;
  an absent, unreadable or unparseable spec is `undeterminable` (fail
  closed). (b) acceptance merge-eligible and not stale. (c) required checks
  at the PR head, the PR-head MERGE-GATE leg (docs/adr/112 A3.1, #4780),
  classified by `mergeoutcome.ClassifyMergeGateCI` (never `ClassifyMergeCI`,
  which E82.2's post-merge observation keeps) against
  `runs.required_checks_snapshot`: per check suite the LATEST attempt
  decides, completed or not; a completed latest attempt in the fail set or
  CANCELLED is red (`checks_red`, A3.1(a)); any failing suite fails the name,
  with NO superseded- or cancelled-run tolerance; anything else that is not
  a pass (a pending latest attempt, a stale or unknown conclusion, an
  unreported name) is not green (`checks_not_green`, A3.1(b)). **Zero
  observed check runs is never green.** The MERGE variant answers EVERY
  checks-read failure (no GitHub client, no head, an unparseable repo, a
  listing error, a truncated listing) and zero runs as the determined
  `checks_not_green` with a detail naming the cause, never `undeterminable`
  (A3.2 bounds them with the merge-gate window); the ENTRY variant keeps read
  failures and zero runs `undeterminable` (merge_run refuses them, A3.3
  "Unchanged"). With a nil snapshot an observed red is NOT GREEN, not red:
  the admission variant admits, the merge variant holds `checks_not_green`,
  the entry variant keeps `checks_red`. (d) no open blocking concern: an
  open concern whose provenance is `concern.ProvenanceFirstOfficer`
  (`"first_officer"`) or whose severity is `planreview.SeverityHigh`
  (`"high"`); medium/low stay advisory (ADR-027). No requirement-arbitration
  concern CATEGORY exists (`requirement_arbitration` is a page event), so the
  leg matches none. **Child-slice reconcile (#4823).** Before the leg reads
  the run's open concerns it re-runs the idempotent import
  (`reconcileSliceConcerns`, `concern_rollup.go`) for the run's SUCCEEDED
  decomposition children, so a late child review whose best-effort import
  was lost (WARN `concern_late_import_failed`, site `child_review`) reaches
  the parent ledger and blocks here (`blocking_concern_open`) instead of
  being missed. The call is skipped for a terminal run (a copy on a merged
  parent would be a false open row) and returns before any parent stage read
  when no child has succeeded; a running or failed child is never imported
  (the fan-in's child set). A copy inserted by the pass is audited as one
  `concern_rolled_up` row with site `merge_reconcile`. A child-list,
  stage-list, concern-read or import failure WARN-logs under the same key
  (site `merge_reconcile`) and fails the leg closed: `undeterminable`, so
  enqueue, admission, merge-on-pass and the re-probe all hold. This is the
  predicate's ONE write, and it is idempotent: a closed child source is not
  imported and the unique index never re-mints a closed copy, so a repeat
  evaluation inserts nothing and writes no second audit row. Cost and
  locking: every evaluation adds one indexed child listing
  (`runs_decomposed_from_idx`); a decomposed parent whose succeeded children
  hold open HIGH/MEDIUM concerns adds one parent stage list, one
  open-concern read per succeeded child and one `ImportRolledUp`
  transaction, which takes the child-source row locks (`FOR NO KEY UPDATE`).
  The reconcile takes no lock of its own. The lock order is the merge-intent
  lock first, then the concern store's row locks, never the reverse: a
  caller that runs it under the merge-intent lock nests the row locks inside
  it and inherits its `fn` deadline. Three callers do: the inline merge
  endpoint (`inlineBlockingConcernHold`, after the ownership check) and the
  delegated may_merge arm (`delegatedBlockingConcernHold`, in
  `delegatedMergeLocked`) evaluate leg (d) through `openBlockingConcernIDs`
  inside the lock (#5045), and merge-on-pass re-judges it through
  `mergeQueueConcernLeg` at `mergeOnPassLocked` step 4b (after the
  inline-merge rule, before the overlap guard and the fold; #5261). The
  predicate's callers (the enqueue arm, re-entry and merge-on-pass) evaluate
  the predicate BEFORE they take that lock, merge-on-pass then also
  re-judging leg (d) in-lock; admission and the re-probe run on detached
  pump or tick contexts. No path takes the
  concern row locks and then waits on the merge-intent lock, so the nesting
  has no cycle. Every caller is a POST or pump path
  (the enqueue arm, re-entry, admission, merge-on-pass, the yield re-probe,
  rebase); no GET evaluates the predicate, so no GET writes. A parent copy
  and its child source resolve independently except for retry-sweep
  supersession (the concern README, § "Child-slice rollup"). **Boundary
  (#5045):** every Fishhawk-owned merge path evaluates leg (d): the inline
  merge endpoint (409 `blocking_concern_open`, nothing new recorded) and the
  delegated may_merge arm (observe-only) in-lock, the queue paths through
  this predicate. Merge-on-pass evaluates leg (d) both pre-lock (step 4, the
  predicate) and in-lock (step 4b, #5261). The remaining residual: a concern
  landing after the last in-lock read (on merge-on-pass, after step 4b) is
  not seen by that decision. A
  merge made directly on the forge is not held. Reason codes: `not_approved`, `changes_requested`, `review_pending`,
  `review_coverage_incomplete`, `acceptance_not_eligible`,
  `acceptance_stale`, `checks_not_green`, `checks_red`,
  `blocking_concern_open`, `undeterminable`. The ADMISSION variant differs
  only in leg (c): it refuses an observed RED required check (now including
  a completed-cancelled latest attempt) and nothing else (a freshly advanced
  head is legitimately pending; the verify pass is the gate there); its
  checks-read failures stay `undeterminable` (an A3 residual).
  `mergeGateLegsOf` is the ONE mapping of reason codes onto A3.1's retryable
  set (Red = `checks_red`, Pending = `checks_not_green`, Review =
  `review_pending` / `review_coverage_incomplete`, Veto =
  `forge_approval_vetoed`, Other = any other determined code,
  Undeterminable); merge-on-pass, admission and the re-probe all read it. The entry-aware variants (`mergeQueueAdmissionEligibilityAt`,
  `mergeQueueMergeEligibility`, which requires checks GREEN) take the entry's
  intent anchor. `ApprovalBasis` is `live` when the entry or anchor-less
  admission variant passed leg (a) on a declared gate through a live
  approval, and `""` otherwise: an intent-bearing admission and the merge
  variant evaluate no approval (the ADR-093 D6 approval transfer at
  admission is removed, #4632; merge-on-pass takes the basis from the fold).
- **Enqueue arm (`merge_run.go::mergeQueueEnqueueArm`, D2).** With
  `Config.MergeQueue` wired, a `merge_base_behind`,
  `merge_candidate_unverified` (`unverified`, or `in_flight` for a run that
  already has an active entry) or `merge_candidate_held` refusal of an
  ELIGIBLE run becomes `202 queued:true` (`queue_state`, `queue_position`,
  `live_run_id`, `entry_id`, `base_ref`, `anchored_head_sha`,
  `intent_sequence`, `already_queued`, `message`); `merge_queued` stays false
  and NO `merge_verdict_recorded` row is written. Every pre-gate refusal keeps
  its order; `merge_candidate_verify_failed` / `merge_candidate_check_failed`
  are never enqueued; an up-to-date verified (or ADR-096 transferred) head
  merges inline as before. An ineligible or undeterminable run gets today's
  refusal plus the additive `details.merge_queue_ineligible` codes, with no
  verdict, intent or queue row written (the concern leg's reconcile may still
  insert child-slice concern copies).
- **Record before commit.** The chained `merge_queue_entered` row (operator
  actor; payload `run_id`, `repo`, `base_ref`, `anchored_head_sha`,
  `gate_code`, the verdict prose slice 2's merge-on-pass reads, `pr_url`)
  is appended BEFORE `Enqueue{MergeIntent}` / `MarkMergeIntent`. A failed
  append answers `503 merge_queue_unrecorded` with no entry and no
  `merge_intent_at`; a retry appends again. Ordering, not the store's
  in-transaction `RecordIntent` callback, is the guarantee (the chained
  append's `FOR UPDATE` on the runs row would wait on the insert's own
  `FOR KEY SHARE`). Residual: an append whose queue write (or its read-back)
  then fails leaves an orphan row (`503 merge_queue_write_failed`; a retry
  appends a second row and records the intent;
  `TestMergeRun_QueueWriteFailureAfterAppend`). An entry already carrying
  intent answers `already_queued` and writes nothing.
- **One row per intent (merge-intent lock).** The decision (re-read the
  entry, append, write, read back; `recordMergeQueueIntent`) runs under
  `mergequeue.Store.WithMergeIntentLock`, a per-run session-level Postgres
  advisory lock on the pool-wide `pglock` holder budget (its contract and
  connection budget: `backend/internal/mergequeue/README.md` §
  "Merge-intent lock"). The decision runs on the lock's `fn` context
  (`r.WithContext(fctx)`), so every DB call in it carries the intent `fn`
  deadline even when the request has none
  (`TestMergeRun_IntentDecisionRunsOnLockDeadline`); a pump it spawns
  detached starts from `pglock.Detach`, so it is not refused as a nested
  lock. Overlapping merges of one run, including across
  fishhawkd replicas, take turns. The second sees the first's committed intent and answers
  `already_queued` with the SAME `intent_sequence`, so one intent
  transition has exactly one `merge_queue_entered` row
  (`TestMergeRun_ConcurrentMergesRecordOneIntent`, both write paths). A
  lock that cannot be taken, or an entry unreadable under it, gets today's
  refusal with nothing written. A lock that lapsed while the decision ran
  (`ErrIntentLockLapsed`) turns its 202 into a retryable `503
  merge_queue_write_failed`, after pumping the base so an entry the decision
  just created on an idle base is admitted without another queue event; a
  decision that already wrote its own error keeps that one answer
  (`TestMergeRun_LapsedIntentLockNeverAnswers202`). An `already_queued`
  entry whose `merge_queue_entered` row cannot be read back answers a
  retryable `503 merge_queue_write_failed` with nothing written, never a 202
  naming `intent_sequence` 0
  (`TestMergeRun_AlreadyQueuedAuditReadFailureIs503`).
  `intent_sequence` on a repeat is the NEWEST
  row whose `base_ref` is the entry's base. Rows are appended only under the
  lock and only while the entry has no intent, so an orphan is always older
  than the row that recorded the intent, and the orphan of a failed base
  change names the other base
  (`TestMergeRun_RepeatNamesTheIntentRowNotACrossBaseOrphan`). Slice 2's
  merge-on-pass must identify the verdict row by the same rule, never by
  "newest row of the run".
- **Detached pump.** After the write the base is pumped on a detached,
  bounded `mergeCandidateAdmissionContext` tracked by `bgMergeQueuePump`, so
  the 202 never waits on an admission's auto-advance or pass start; it is
  answered from the store state read right after the write.
- **Admission gating (`merge_candidate_queue.go`).**
  `serializeMergeCandidateVerifyPass` (the ADR-092 rebase / base-advance
  path) enqueues a run with NO active entry only when the admission variant
  says eligible; otherwise it starts nothing and answers start state
  `not_queued` with the reasons and a note naming `fishhawk_merge_run`
  (`rebase_branch.go` renders it in the merge-candidate block). An existing
  entry keeps its re-anchor semantics. `admitMergeCandidateEntry` evaluates
  the admission variant on the PR's current head BEFORE the behind probe:
  determined-ineligible → settled `dropped` / `not_merge_eligible` (the pump
  admits the next; the run re-enters at the TAIL on its next merge call,
  ADR-093 Q2); an intent-bearing entry whose ONLY ineligibility is the R2
  veto `forge_approval_vetoed` YIELDS at its admission epoch instead
  (`admitYielded`, ADR-112 R3, #4632); undeterminable → `Unadmit`, held at
  its place. A live,
  passed, intent-bearing entry runs merge-on-pass (§ below). No new automated rebase is added
  (#4574 stays out of scope; the admission auto-advance is ADR-092's).
- **Run and gate-view projection (`runs.go`).**
  `runMergeCandidateQueuePayload` carries `merge_intent` (always on the wire)
  and `merge_intent_at` (omitempty), plus the ADR-112 R5 yield fields and a
  yield note (#4632); GET /v0/runs/{id} and the gate view share it, so
  `gateview.go` needs no edit.

### Merge-on-pass (ADR-093 D3/D6)

E87.5 / [#4296](https://github.com/kuhlman-labs/fishhawk/issues/4296); closes
[#4289](https://github.com/kuhlman-labs/fishhawk/issues/4289) (the hand-off no
longer waits on the PR webhook). The queue merges its own head of line:
`mergeQueueMergeOnPass` (`merge_queue_merge.go`) decides, and the pump
(`merge_candidate_queue.go`) applies the outcome. The store contract (epoch
CAS, `merge_intent_sequence`, the dispatch ledger, the 90s intent fn
deadline): `backend/internal/mergequeue/README.md`.

- **Gate.** A LIVE entry in phase `passed` (a `not_required` head counts as
  passed) carrying `merge_intent_at`, with a head-pinned `GateMerger`
  (`HeadPinnedMerger`; `forge_merger.go`). Anything else holds.
- **Pre-lock checks.** Run missing/terminal → drop `run_terminal`; PR merged
  → settle merged `pr_merged`, closed → drop `pr_closed`, head ≠ anchored
  head → readvance; verify failed → eject `verify_failed`, not
  passed/not_required → hold; step 4, `mergeQueueMergeEligibility` at the
  anchor {recorded intent sequence, base}, read through `mergeGateLegsOf`
  (docs/adr/112 A3.2, #4780): eligible continues (leg (d) is judged again
  in-lock at step 4b below); undeterminable (only a
  non-check leg in the merge variant) → hold `not_mergeable_yet` (an A3
  residual); any non-retryable determined reason, alone or beside a
  retryable one → drop `not_merge_eligible` (re-enter at the tail with
  `fishhawk_merge_run`, ADR-093 Q2); otherwise the merge-gate yield
  (`mergeGateYieldFor`, tier (a) > (b) > (c)): red (A3.1(a)) yields
  `merge_checks_red` / `retrigger_ci` AT ONCE, pending (A3.1(b)) or a
  settling review round (A3.1(c)) returns `await_gate` and holds on the
  merge-gate window (§ "docs/adr/112 Amendment A3: merge-gate legs hold or
  yield, never drop"), then yields `merge_checks_pending` /
  `merge_review_pending` / `retry_after`. The merge
  variant makes NO forge review read (ADR-112 variant restriction): the
  approval is judged only in-lock, by the fold (step 6b below). Then a
  best-effort `fishhawk_audit_complete` republish at the head.
- **Locked steps** (`withRunMergeLock` = `WithMergeIntentLock`; in
  merge-on-pass every forge read is bounded 10s and the pinned merge 30s,
  under the 90s fn deadline):
  re-read the entry (same id, live, phase `passed` OR `merging` — ADR-093
  D8 ruling R3, so a decision after an uncertain dispatch reaches the claim
  and holds `merge_already_dispatched` — intent, same head) and the PR;
  a non-queue `merge_verdict_recorded` newer than the intent → hold
  `inline_merge_dispatched`; **step 4b, leg (d) in-lock** (#5261): the run
  re-read under the lock (unreadable or terminal → hold `not_mergeable_yet`)
  and `mergeQueueConcernLeg` on that fresh row, child-slice reconcile
  included (its `ImportRolledUp` row locks nest inside the merge-intent
  lock): an open HIGH or `first_officer` concern on a phase-`passed` entry
  drops `not_merge_eligible` with step 4's detail byte for byte; on a
  phase-`merging` entry it holds `not_mergeable_yet`, so the D8 resume,
  which owns any claim, runs first (the next pump resumes the entry, returns
  it to `passed` once no claim stands, and step 4 then drops it); a
  reconcile or ledger-read failure holds `not_mergeable_yet`
  (`undeterminable: concerns: …`). Each answer records, claims and merges
  nothing; a merged PR has already settled `pr_merged` at the PR re-read and
  is never refused; the merge overlap guard (#4119) → a 409 holds
  and appends a `merge_queue_overlap_refused` naming the `blocking[]` /
  `undetermined[]` runs and their shared paths (#5604), deduped per decision
  including the blocker set and withheld from run-bound reads, a 502
  holds, no override; the base re-probe (`CompareCommits(head, base)`
  behind > 0 → readvance; an entry with an established approval wait runs
  the fold first, writing nothing, so an expired wait yields with the
  fold's reason: § "ADR-112 R3 yield and R5 visibility", expired-wait
  enforcement, #4748); the `merge_queue_entered` row at the RECORDED
  intent sequence (missing → hold); **step 6b, the ADR-112 fold** at the
  verified head (§ "ADR-112 forge-approval fold"): a snapshot transport
  failure is an undetermined result that returns `await_approval`
  (`forge_approval_undetermined`, #4748) writing nothing, a snapshot head ≠
  the verified head readvances `head_moved`, any other non-approved result returns
  `await_approval` or `yield` (§ "ADR-112 R3 yield and R5 visibility"),
  approved writes `merge_queue_authorized` (an append
  failure holds `authorization_unrecorded`); record-before-commit
  `merge_verdict_recorded` {verdict prose and actor from the intent row,
  `via: merge_queue`, `intent_sequence`, `head_sha`, `entry_id`} (a 0062
  once-index duplicate is a resume); claim the
  run's ONE dispatch on the D1 ledger (path `queue`; an existing claim →
  hold `merge_already_dispatched`, forge never called, except a crash-left
  QUEUE claim still `dispatched`, which ADR-109 A1 releases and claims afresh
  here as the backstop, since A2's restart resume releases a merging entry's
  orphan before the fold: § "Merge-queue durability (ADR-093 D8)"); the pinned merge
  `MergePullRequestAtHead(head)`.
- **Classification.** nil → settle merged `merged_by_queue` INSIDE the lock
  (approval condition D3: a later inline caller reads the PR merged and
  answers `already_merged`, never 409) and append `merge_queue_merged`; a
  failed append after the forge accepted still settles merged and logs at
  ERROR. `ErrMergeConflict` (409 head mismatch) → re-read: merged → merged,
  else readvance, no `merge_queue_merged` row (after the in-lock return to
  `passed` below). 405 / 422 →
  re-read: merged → merged, else ONE fresh review snapshot (no permission
  reads): reviewDecision `REVIEW_REQUIRED` / `CHANGES_REQUESTED` or
  mergeStateStatus `BLOCKED` → YIELD `forge_review_required` (ADR-112 R3 row
  4, next_step `approve_pr`, the claim released), else (a null
  reviewDecision, any other state, a snapshot read error) eject
  `forge_merge_refused` naming the error (row 5; never retried in a loop). This applies with or without a
  declared gate. Any other error → re-read: merged →
  merged, else hold. After a claim, a failed dispatch is classified once
  (`classifyMergeDispatchOutcome`): 405 / 409 / 422 (and a checks_pending
  refusal) RELEASE the claim (an exact-claim compare-and-swap DELETE), so
  a re-advanced entry's next merge-on-pass claims again; anything else
  (5xx, timeout, cancel, 403, 404, a generic GraphQL error; only typed
  sentinels release, never a bare `ErrValidation`) is uncertain →
  `dispatch_failed` and the entry holds (mergequeue README §
  "Merge-dispatch ledger"). A PR the forge reports merged settles
  `pr_merged` only when the run has no claim or its claim names the merged
  head (`mergeDispatchClaimNamesHead`: an inline or delegated claim recorded
  at head `unresolved`, an empty gate head, names ANY merged head, #4617),
  else holds `merged_claim_head_mismatch` (an unreadable claim holds
  `merged_claim_unread`, #4748 M1). **Released claim → `passed`
  ([#4876](https://github.com/kuhlman-labs/fishhawk/issues/4876)).** After a
  RELEASED claim, the 409 readvance, the row-4 `forge_review_required`
  yield and the `forge_merge_refused` ejection
  ([#5154](https://github.com/kuhlman-labs/fishhawk/issues/5154)) first
  return the entry from `merging` to `passed` at its epoch, under the lock
  (`mergeOnPassReleasedToPassed`, `SetPhase(passed)`), because the pump
  applies all three outside the lock with the phase-guarded `UnadmitPassed`
  / `YieldPassed` / `SettlePassed` (§ "Outcomes the pump applies"). It is
  the rule ADR-109 A2 applies on the resume path (back to `passed` only once
  no claim stands), applied at a second site. For the readvance and the
  yield, a missed write holds `entry_changed` naming the lost outcome: the
  entry stays `merging` with no claim and the next pump's D8 resume returns
  it to `passed` (`no_claim`, `redecide`); while `SetPhase(passed)` keeps
  failing, the resume's own return to `passed` misses too and it holds, so
  no PUT is retried in a loop. The ejection does NOT hold on a missed
  reset, because a redecide would PUT the merge the forge just refused:
  ADR-093 D4 (a forge merge refusal ejects naming the forge's reason and
  never retries in a loop) is preserved by settling the ejection inside the
  lock instead (`mergeOnPassEjectInLock`, phase-agnostic `SettleAt`, safe
  because the lock excludes every `SetPhase(merging)` and claim), with its
  settled and ONE `merge_queue_ejected` row; the pump's later settle of the
  terminal entry is a no-op and the next pump makes no PUT
  (`TestMergeOnPass_EjectionResetFailureEjectsInLock`). Settling inside the
  lock, rather than routing the missed reset to the D8 resume, is what keeps
  D4 on a single reset failure, because the resume's `no_claim` arm
  redecides and would re-dispatch. If the in-lock settle fails too (a double
  fault: both in-lock writes missed, so the store itself is failing and
  nothing durable can record the refusal), the decision holds
  `entry_changed` with the entry `merging` and no claim. A PERSISTENT double
  fault holds with no re-PUT: the next pump's resume records `redecide`, its
  own `SetPhase(passed)` misses, and it holds. A TRANSIENT one that clears
  before the next pump allows at most one re-dispatch: the resume returns
  the entry to `passed` and ordinary merge-on-pass re-runs every in-lock
  gate before its PUT, and a second refusal ejects. One bounded re-PUT after
  a cleared store fault is a single retry, not a loop, so ADR-093 D4 is
  preserved. A single failed apply-side settle (the reset landed, the pump's
  `SettlePassed` missed) matches the pre-change baseline, where a failed
  ejection settle already left the entry for the next pump to redecide.
  Two ejection behaviour changes follow from the reset: a cross-process
  claim landing between the reset and the apply refuses A's ejection (its
  refusal is then recorded only by the `merge_dispatch_settled` released
  row, and B's own decision re-runs every in-lock gate before its PUT), and
  a double fault holds `entry_changed` instead of ejecting, with the
  bounded residual above. The uncertain arm
  (`dispatch_failed`, the claim stands) keeps `merging`. A
  `dispatch_failed` claim it reconciles appends ONE `merge_dispatch_settled`
  `reconciled_merged` row per run (`appendReconciledMergedOnce`, deduped on
  (run, outcome); a re-decide after a `SettlePassed` / `SettleAt` CAS
  conflict appends no second row). A lock never taken → hold; a lapse after fn → WARN, its
  writes stand.
- **D8 step stamps and the in-flight registry (ADR-093 D8 /
  [#4298](https://github.com/kuhlman-labs/fishhawk/issues/4298)).** After
  the verdict row and the nil-ledger check, and BEFORE the D1 claim, the
  locked decision records phase `merging` at the entry's epoch (a CAS miss
  holds `entry_changed` with no claim and no forge call) and marks the run
  in the per-Server, process-local `mergeInFlight` registry
  (`merge_queue_resume.go`). After the forge accepts (nil, or observed
  merged) it records `settling`, best-effort (a miss is logged; the merge is
  a fact), then runs the merged tail. The pump clears the registry mark only
  AFTER `applyMergeOnPassOutcome` returns (ruling R8c), so the mark spans
  the whole decision-plus-apply and `GET /v0/restart-blockers` lists it as
  `merge_in_flight` (§ "Restart blockers"). The registry is a refcount and
  the pump clears only a mark its own decision made
  (`mergeOnPassOutcome.InFlightMarked`), so a decision that never marked,
  or finished before an overlapping one marked, cannot erase another
  decision's mark while its forge call is in flight. The pre-lock check stays
  `passed`-only: the pump routes a `merging`/`settling` entry to the restart
  resume (§ "Merge-queue durability (ADR-093 D8)"), skipping it while this
  process's mark is set. A `passed`, intent-bearing entry is skipped the
  same way while the mark is set (#4876): after a released claim the
  decision returns the entry to `passed` under the lock, and the mark,
  cleared only after the apply, keeps a concurrent same-process pump from
  claiming or PUTting before this decision's outcome lands.
- **Outcomes the pump applies.** `merged` → continue; `settle` →
  `SettlePassed` on the passed branch (the entry the decision read is in
  phase `passed`) and `SettleAt` on the D8 resume branch (`merging` /
  `settling`, whose settles must still land on a merging entry) (epoch CAS;
  a conflict stops the pump); `readvance` → `UnadmitPassed(epoch)`,
  the only post-readvance continue, capped at `mergeQueueMaxReadvancesPerPump`
  (3); `held` → stop; `await_approval` → `ApprovalWaitPassed(epoch, window)`
  OUTSIDE the merge-intent lock: not expired → hold and stop, expired →
  `YieldPassed` + `merge_queue_yielded` and continue; `yield` → `YieldPassed` +
  `merge_queue_yielded` and continue (a yield does not count against the
  readvance cap). The passed-branch settle, the readvance, the approval wait
  and both yields are applied outside the lock, so they compare-and-swap on
  phase `passed` as well as the epoch
  ([#4876](https://github.com/kuhlman-labs/fishhawk/issues/4876),
  [#5154](https://github.com/kuhlman-labs/fishhawk/issues/5154)):
  `SetPhase(merging)` keeps the epoch, and `merging` is stamped under the
  lock before every queue claim, so a stale outcome landing after another
  pump claimed the dispatch is refused (the pump stops) instead of dropping,
  ejecting, re-opening the wait of or returning a claimed entry to held
  (`TestMergeOnPassApply_TwoServerStaleApplyAfterClaim`). An
  already-merging entry whose stale-read decision returns a readvance,
  yield, approval wait or settle is therefore refused too and converges on
  the next pump's D8 resume (a one-pump delay): an in-lock `pr_merged` /
  `pr_closed` settle decided after step 1 accepted a merging entry is
  re-settled by the resume
  (`TestApplyMergeOnPassOutcome_PassedSettleOnMergingConvergesViaResume`;
  `TestApplyMergeOnPassOutcome_ResumeSettleStaysPhaseAgnostic` pins the
  resume branch). The merge-gate wait's out-of-lock `GateWait`
  (`mergeOnPassEnforceGateWait`) is NOT phase-guarded (a known residual). `expired_yielded` → continue (the expired-wait
  enforcement, which runs between the decision and this apply, already
  yielded a readvance or transient hold of an anchored entry under the
  run's merge-intent lock, #4748). Otherwise the pump continues only after a settle, a
  live admission or an admission yield (`stop := res.outcome != admitSettled
  && res.outcome != admitLive && res.outcome != admitYielded`). Admission-owned writes (`Unadmit`, `UnadmitPassed`, `SetPhase`, `ReanchorAt`,
  `SettleAt`) are compare-and-swaps on the entry's `admission_epoch`, so a
  stale decision changes nothing. A passed verdict pumps the base detached.
- **Ownership and the three dispatch paths (approval conditions D1/D2).**
  The queue OWNS the run's merge while the run has an active entry, live OR
  held, in any phase, carrying merge intent, and a head-pinned seam is bound
  (`mergeQueueOwnsMerge`). Merge-on-pass, the inline `merge_run` tail and the
  delegated `may_merge` arm all run under the run's merge-intent lock and
  claim the run's ONE dispatch on `merge_dispatch_claims` (UNIQUE run_id)
  BEFORE the forge. Inline: owned → `409 merge_queue_owns_merge` with nothing
  recorded (unless the PR already merged: `already_merged`); an unreadable
  queue → `503 merge_queue_unreadable`; a lock not taken within
  `mergeRunLockAcquireTimeout` (30s) → `503 merge_lock_unavailable`; an
  existing claim → `409 merge_already_dispatched` (or `already_merged`).
  Delegated (`autodrive.go::delegatedMergeUnderLock`): owned, an unreadable
  queue, a lock not taken within `autoDriveMergeLockAcquireTimeout` (30s), an
  existing claim and a claim error are each observe-only with the merger
  never called; a dispatch failure after the claim is classified (release or
  `dispatch_failed`) and surfaces the error, except a head-PINNED dispatch
  the forge refused for a head mismatch, which settles the claim by its
  refusal basis (released on precheck / rest_sha, `dispatch_failed` on
  graphql_reread, #4749, a basis no longer produced since #4676) and is
  observe-only (#4641), and a pinned not-merge-ready refusal (pre-claim from
  the readiness pre-read, or a released leaf refusal), which is observe-only
  with the `merge_not_ready` object (#4676, § "ADR-112 forge-approval
  fold"). The head-moved note follows the
  SETTLE outcome (`autoDriveHeadMovedNote`, #4683): `autoDriveNoteHeadMoved`
  (released), `autoDriveNoteHeadMovedBasisHeld` (`dispatch_failed`, the basis
  does not prove nothing applied), `autoDriveNoteHeadMovedReleaseFailed`
  (`dispatch_failed`, the release did not land) or
  `autoDriveNoteHeadMovedUnclaimed` (no ledger wired); the two
  `dispatch_failed` notes name the operator re-arm. The inline AND delegated paths re-observe a landed merge after a
  dispatch error and BEFORE settling the claim (as merge-on-pass does), so a
  merge that landed leaves the claim `dispatched` with no
  `merge_dispatch_settled` row: inline answers `already_merged`; delegated
  (`delegatedMergeLanded`, #4617) reports ACTED
  `mergeDispatchLandedOnReobserve` (`autoDriveNoteMergeLandedOnReobserve`,
  nil error), and runs with or without a claim, so with no ledger wired a
  landed merge still reports acted, never "merge dispatch failed".
  `delegatedMergeLanded` is side-effect-free (no `merge_observation_recorded`
  row): chain evidence (`runPRObservablyMerged`), then one bounded forge read
  that must report merged with a merge commit and `merged_at`; any
  uncertainty is "not landed" and the settle runs as before. Neither path
  re-observes on its OWN checks_pending refusal
  (`forge.ErrPullRequestUnstableStatus`), which dispatched nothing; it
  settles (releases) as before. It is checked before the delegated
  head-moved mapping, so a landed merge is never reported as head-moved.
- **Per-call forge timeouts on the inline and delegated tails (#4617,
  approval condition (f)).** Each forge call is abandoned at its own
  package-var bound, well under the 90s `mergequeue.IntentFnTimeout` the lock
  fn runs under. Shipped defaults (the merge-on-pass bounds, not
  requirements): `mergeTailMergeCallTimeout` 30s on the merge dispatch
  (`dispatchMergeBounded`); `mergeTailForgeReadTimeout` 10s on one observe
  forge read (`observeForgeMergeBounded`: the inline tier-(b) read and the
  delegated landed read); `mergePinnedPreReadTimeout` 5s on the pinned
  readiness pre-read (#4676; its GET and review snapshot share it);
  `mergeTailRepublishTimeout` 10s on the pre-dispatch audit-check recompute
  and publish (`republishAuditCheckBeforeMergeAtHead`, which the queue's
  pre-lock republish shares). Worst-case in-lock forge sums: inline 80s
  (10s of non-forge headroom), delegated 70s (20s), derivation on the vars in
  `merge_run.go`. A
  hung DISPATCH fails the merge (inline 502 `merge_dispatch_failed`,
  delegated "merge dispatch failed"; a deadline is uncertain, so the claim is
  `dispatch_failed`); a hung observe READ falls through (`obsForgeUnavailable`)
  and the merge dispatches; a hung REPUBLISH is best-effort and the merge
  dispatches. The ledger settle and the re-observe keep the lock fn context,
  never the expired child. Tests: `merge_tail_hardening_test.go`.
- **Dispatch-path settles.** Inline: a `merge_checks_pending`
  refusal releases the claim, so the re-invoke once the checks pass claims
  again; so does a pinned head-mismatch refusal, `409 merge_head_moved`
  (#4641), and a pinned leaf not-merge-ready refusal
  (`forge.ErrPullRequestNotMergeReady`, no PUT sent, #4676). A readiness
  pre-read refusal takes no claim at all. Inline and delegated dispatches are PINNED to the gate's admitted
  head when it is non-empty (§ "ADR-112 forge-approval fold", head-pinned
  bullets), as merge-on-pass is to its verified head. Every ledger write
  after the forge call runs on `context.WithoutCancel` with a bounded
  timeout and appends
  `merge_dispatch_settled`. A `dispatch_failed` claim is cleared only by
  reconciliation (the PR reads merged) or the operator re-arm (mergequeue
  README § "Merge-dispatch ledger"); the merge-queue read surfaces it on the
  entry as `dispatch_claim`.
- **D6 approval transfer: removed (#4632).** Intent-bearing ADMISSION no
  longer evaluates approval legs (it keeps only the R2 veto, § "ADR-112 R3
  yield and R5 visibility"), so the ADR-093 D6 transfer walk
  (`mergeQueueApprovalTransfers`) had no caller and was deleted. R1's
  clean-advance chain inside the fold (`cleanChainReaches`) is the surviving
  transfer rule, applied to every MERGE in-lock.
- **Audit rows** (system actor, INTERNAL, registered in
  `audit/categories.go`). `merge_queue_advanced` {entry_id, prior_head_sha,
  new_head_sha, merge_commit_sha, clean, admission_epoch};
  `merge_queue_verified` {entry_id, head_sha, source pass | transfer |
  already_passed | not_required}; `merge_queue_merged` {entry_id, base_ref,
  head_sha, verdict_sequence, verdict_head_sha, intent_sequence,
  approval_basis (the fold's live | transferred | not_required),
  authorization_sequence and qualifying_reviewer {login, actor_id,
  permission} when a gate is declared}; `merge_queue_overlap_refused` {run_id,
  pr_url, head_sha, refused_code, refused_reason, blocking_count,
  undetermined_count, blocking[], undetermined[]} (#5604: the two lists use the
  guard's `mergeOverlapBlocker` shape, `[]` when empty; the row is deduped
  against the run's LATEST one on code, reason, head, counts AND each listed
  run's run_id, stage_id and paths, so a changed blocker or shared-path set
  appends a new row; a legacy counts-only row reads as empty lists; withheld
  from run-bound audit reads by `withholdScopeOverlapFromRunBound`). **`merge_verdict_recorded.head_sha` is the FIRST merge-on-pass
  attempt's head** (the 0062 once-index keeps one verdict row per run);
  `merge_queue_merged.head_sha` is authoritative for the merged head, and its
  `verdict_head_sha` shows any mismatch.
- **ETA basis.** A line turn now ends at the queue's own merge, so
  `eta_seconds` no longer includes the operator's merge step. The read's
  `eta_basis.note` string in `merge_queue_read.go` still carries the slice-1
  wording; that edit is an operator follow-up.
- **Operator note: a head moved after the final read.** GitHub refuses the
  pinned merge with 409 when the PR head no longer matches the verified SHA;
  the dispatch claim is RELEASED (the forge applied nothing), the entry
  re-advances and no `merge_queue_merged` row is written, and the next
  merge-on-pass claims again and merges
  (`TestMergeQueueMergeOnPass_ForgeErrors`,
  `TestMergeQueueMergeOnPass_RealLedger_HeadMismatchThenMerges`). This is
  pinned by fake-forge tests, not the live walk. A forge timeout or 5xx in
  the same window is uncertain instead: the claim is `dispatch_failed`, the
  head of line holds until the PR reads merged or the operator re-arms it,
  and `dispatch_claim` on the merge-queue read names why.
- **Residuals.** GitHub pins only the head: a base push between the locked
  re-probe and the merge call lands the merge on a base the pass did not
  see. An `inline_merge_dispatched` hold waits on the inline dispatch to
  settle (a queued auto-merge on an unpinned dispatch; the pull_request
  webhook after a synchronous head-pinned GitHub merge, #4676); if it never
  settles the entry holds the line until slice 3's bounded hold. In a
  dismiss-stale repository requiring an approving review (this one) GitHub
  dismisses the approval when the PR's diff changes. A clean advance normally
  leaves the diff alone, and the approval then counts on the new head. If an
  advance does dismiss it and the entry reaches the approval fold without a
  yield, the fold answers dismissed: the entry WAITS at the head for the
  approval window, then yields `forge_approval_dismissed` and the line
  continues (ADR-112 states the cost: up to one window per such entry with
  nothing merging). Checks are judged first, so an entry can also yield for a
  failed or pending check; a re-probe can then change the reason to
  `forge_approval_dismissed` without that wait. A re-approval at the anchored
  head clears the yield if every other gate passes. An operator publication
  whose head the queue advanced still needs a new merge request for that head.
  A lock fn cut by its 90s deadline is re-observed by the next pump; a merge
  that landed settles merged and is never applied twice.
- **Tests.** `merge_queue_merge_test.go` (the decision), `merge_queue_pump_test.go`
  (epoch CAS, continuation, readvance cap), `merge_queue_e2e_test.go` (the H1
  race, inline vs merge-on-pass in three orders), `autodrive_merge_queue_test.go`
  (the delegated arm: ownership, read error, bounded lock, the D1 claim, the
  H2 race), `merge_queue_eligibility_test.go`.

### ADR-112 forge-approval fold (`forge_approval.go`, [#4619](https://github.com/kuhlman-labs/fishhawk/issues/4619))

ADR-112 (#4622, ratified 2026-10-22, v4.1) R1, R2, R4 and R6: ONE
forge-approval predicate, `forgeApprovalFold(ctx, run, verifiedHead)`, for
every basis and every merge path. R3 (bounded wait, yield) and R5 (yield
surfaces) landed with #4632: § "ADR-112 R3 yield and R5 visibility".

- **Rules.** A review qualifies only if (a) it is the reviewer's latest
  opinionated `APPROVED` at the verified head, or at a head reaching it only
  through CLEAN advances (`clean_advance.go`: a `branch_rebased` row with
  `clean_verified` true; seeded at the review's commit; a
  `conflict_resolution_pushed` row clears; a legacy row with no
  `clean_verified` is not clean); (b) its author satisfies the review gate's
  approvals (fired escalations, `members`, `member_of`, `not: author`, the
  single-member voucher exception); (c) its author's permission, read FRESH
  with the run's installation token, is ≥ max(min_permission, write);
  (d) its author is a real user. A `CHANGES_REQUESTED` vetoes only from a
  write-or-higher identity-valid author (the same floor); an unresolvable
  veto is undetermined (`veto_undetermined`, next step `dismiss_review`).
- **Precedence.** provider_unsupported > reviews_truncated > vetoed >
  undetermined (veto) > [qualifying approval: reviewDecision
  `REVIEW_REQUIRED` → review_required, else approved] > undetermined
  (approval) > dismissed > absent.
- **Cost and cap.** One GraphQL snapshot (≤ 3 pages) + at most 10
  permission reads under ONE 15s deadline; needing more than 10 reads is
  undetermined. Per decision: merge-on-pass makes ZERO REST review listings
  (the merge variant reads none) and one in-lock snapshot (+1, no
  permission reads, on a typed forge refusal); inline and delegated make
  one snapshot + ≤ 10 permission reads in-lock, only when a gate is
  declared; the entry and admission variants are unchanged (one REST
  listing when a gate is declared, zero GraphQL).
- **In-lock order, all three paths.** Inside the merge-intent lock, after the
  ownership check and before every verdict, override, observe, republish
  and claim write. Merge-on-pass: after the base re-probe (step 6b).
  Inline (`merge_run.go::inlineForgeApproval`): before
  `recordOverlapOverride`. Delegated
  (`autodrive.go::delegatedForgeApproval`): after the acceptance and
  nil-merger checks, before the republish and the claim.
- **Head binding (H1).** Inline folds at `gate.HeadSHA` (the head the
  merge-candidate gate verified), the delegated arm at its gate head (EMPTY
  → undetermined `head_unknown`), merge-on-pass at the anchored head. On
  every path the fold compares the in-lock snapshot's `headRefOid` with that
  head: inline → 409 `forge_approval_required` (fold undetermined,
  `head_moved`); delegated → observe-only (`mergeDispatchApprovalNotQualified`);
  merge-on-pass → readvance `head_moved`. An inline merged-PR admit (empty
  gate head, the PR merged) skips the fold so the observe path answers
  `already_merged`.
- **Merge-on-pass on a non-approved fold.** The #4619 interim DROP/EJECT
  table is gone: the fold returns `await_approval` or `yield` with no
  verdict, no authorization row and no claim (§ "ADR-112 R3 yield and R5
  visibility"). The ONE hold is still a snapshot TRANSPORT failure
  (`transient`, nothing written).
- **Authorization row (R4).** An approved fold on a declared gate appends a
  chained `merge_queue_authorized` row (path queue | inline | delegated)
  BEFORE any verdict row or claim. Append failure: queue holds
  `authorization_unrecorded`, inline answers 503
  `merge_authorization_unrecorded` (retryable), delegated is observe-only
  (`mergeDispatchAuthorizationUnrecorded`); none records a verdict or claims.
  A gate-less merge writes no row. On a resume whose verdict row already
  exists, THIS attempt's authorization row still precedes its claim.
  `review_gate_approval_seq` (`reviewGateApprovalSequence`, #4764) is 0 for
  legitimately absent evidence: the run has no review stage row, or its
  review stage has no `approval_submitted` row. A review-stage READ failure
  (`ListStagesForRun` errors) or no wired run repository is an evidence-read
  error, refused exactly like an `approval_submitted` or
  `merge_candidate_verified` read error or an append failure (inline 503
  `merge_authorization_unrecorded`, queue holds `authorization_unrecorded`,
  delegated observe-only), BEFORE any append: it never writes
  `review_gate_approval_seq` 0. `verify_pass` (`verifyPassReference`,
  #4749) resolves the SAME predicate that admitted the head
  (`mergeCandidateVerifyState`): a recorded pass is `{source: recorded,
  merge_candidate_verified_sequence}`, an enforce-mode transfer is `{source:
  transferred, merge_candidate_verdict_transferred_sequence,
  transferred_from, root_head}`, and `not_required` appears ONLY on a head
  that predicate determined needs no verify (no verify command, a
  runner-gated or otherwise unclassified head, or a scenario commit ADR-142
  leaves with no cause: a chain resolving to the newest runner-gated head with
  no later recorded producer, an empty terminal-vouch cause on a standalone
  run, or the D7 inability-to-probe residual with no recorded requirement;
  § "Scenario commits"). Any other state (unverified,
  in_flight, failed, a transfer ignored in off/shadow mode) fails closed
  before any append, refused exactly like an evidence-read error.
- **Unresolvable veto names `dismiss_review` (#4764).** Every
  `veto_undetermined` fold (a `CHANGES_REQUESTED` author whose permission
  read failed, under ANY error class: 404, 500, timeout;
  `classifyForgePermission` does not tell them apart) names next step
  `dismiss_review` and sets `VetoReviewer` to that author, so the inline 409
  `forge_approval_required` carries `next_step` `dismiss_review` and
  `veto_reviewer`, and its message says the review could not be judged. The
  admission veto leg still answers undeterminable on it, and a queue yield
  records the mapping's `retry_after` for its `forge_approval_undetermined`
  reason (§ "ADR-112 R3 yield and R5 visibility").
- **Spec postures (C4).** A run that NEVER recorded a spec (an empty
  `WorkflowSHA` AND no cached `WorkflowSpec`: an ad-hoc run), or whose review
  stage declares no approval gate → no gate (R6): no fold read, admit (the
  ADR-180 publication binding below still applies). A spec
  that WAS recorded (`WorkflowSHA` set) but whose cached bytes are absent (the
  legacy row shape that predates the `workflow_spec` column), read back empty,
  do not parse, or lack the run's workflow → undetermined
  (`spec_undeterminable`, no forge read): inline 409, delegated observe-only,
  queue waits then yields `forge_approval_undetermined`. This DIVERGES from the queue's entry and
  admission variants (`reviewApprovalGateForRun`), which hold
  (undeterminable) on any spec they cannot determine, absent included.
- **GitLab (behaviour change).** On a non-GitHub forge whose review stage
  declares an approval gate the fold answers `provider_unsupported` by name
  (GitLab approvals carry no SHA, so R1(a) cannot be determined): inline and
  delegated merges now FAIL CLOSED (409 / observe-only). A gate-less GitLab
  run is unchanged.
- **Removed legacy check.** `approvalDismissedCheck` (#4086) no longer runs
  on merge-on-pass (pre-lock step 5 and in-lock step 8, with its REST
  `changes_requested` re-read and the `transferred_approval_undetermined`
  hold) or on the inline merge endpoint; the gate view keeps it as an
  ADVISORY display, so the gate view and the merge endpoint deliberately
  differ on that leg (ADR-112 R3).
- **Gate-less changes_requested (C5).** The pre-change gate-less in-lock path
  did NOT enforce changes_requested: step 8's re-read and the eligibility
  leg both ran only when an approval gate was declared, and the inline
  `approval_dismissed` check never read a veto. So no veto enforcement is
  lost on a gate-less run. What IS lost there is the #4086 inline
  `approval_dismissed` refusal: a branch-protected PR whose approval was
  dismissed now answers `409 merge_checks_pending` reason `not_merge_ready`
  on a head-pinned GitHub dispatch (GitHub reports it blocked; `blocked_by`
  `review_required` when its reviewDecision says so), and on an unpinned
  dispatch queues an auto-merge that does not fire until re-approved (the
  gate view still shows the advisory; on merge-on-pass the typed refusal
  yields `forge_review_required`).
- **Fake fidelity.** The mcq fake's GraphQL route IGNORES `writersOnly`
  (real GitHub pre-filters), so the tests exercise the write floor and the
  permission filter; whether GitHub includes DISMISSED in
  `latestOpinionatedReviews` is unconfirmed, and both shapes fail closed.
- **Head-pinned inline and delegated dispatch
  ([#4641](https://github.com/kuhlman-labs/fishhawk/issues/4641), closes
  residual H3).** The `GitHubMerger` seam is
  `MergePullRequest(ctx, runRow, expectedHeadSHA)`. The inline tail
  dispatches at `gate.HeadSHA`, the delegated tail
  (`dispatchAcceptanceGatedMerge`) at `liveHead`: both are the head the
  merge-candidate gate admitted, the head the D1 claim records and, on a
  declared approval gate, the head the fold judged. So
  `merge_queue_authorized.head_sha` (written only on a declared gate), the
  settled claim's `head_sha` and the pin the forge receives are one value
  (`merge_head_pin_e2e_test.go`). A push landing after the in-lock snapshot
  is refused by the forge instead of merged without a qualifying approval.
- **A pinned GitHub dispatch is synchronous and never arms an auto-merge
  ([#4676](https://github.com/kuhlman-labs/fishhawk/issues/4676)).**
  `ForgeMerger` threads the head to the github leaf
  (`serve.go::githubAutoMerger` → `githubclient.QueueMerge`), whose pinned
  arm (`mergeAtHeadWhenReady`) re-reads the PR and sends ONE REST PUT
  carrying `sha` ("SHA that pull request head must match to allow merge";
  409 when it does not,
  <https://docs.github.com/en/rest/pulls/pulls#merge-a-pull-request>) only
  when GitHub reports the head unchanged and `mergeable_state` `clean` or
  `has_hooks`. It sends no `enablePullRequestAutoMerge` mutation, so no
  auto-merge can stay armed across a later write-access push. Leaf contract:
  `backend/internal/githubclient/README.md` § "Head-pinned synchronous
  merge".
- **The server readiness pre-read (#4676).** Inside the merge-intent lock,
  AFTER the durable verdict (inline) or the delegated forge-approval read,
  and BEFORE the republish and the claim, `pinnedMergeReadiness` reads the
  PR: (1) an existing D1 claim in any state skips it, so
  `merge_already_dispatched` (or `already_merged`) still answers; (2) one
  `mergePinnedPreReadTimeout` (5s) context bounds its GET and its review
  snapshot, and a deadline or any read error falls through; (3) a merged or
  closed PR, a head other than the gate head, or an empty gate head (the
  unpinned path) falls through; (4) a conflict (`forge.PullRequestConflicting`)
  refuses as a post-guard conflict; (5) `clean`, `has_hooks`, an empty or
  unrecognised state falls through; (6) `unstable` keeps today's
  `checks_pending` identity; (7) `blocked` reads GitHub's reviewDecision:
  `REVIEW_REQUIRED` / `CHANGES_REQUESTED` are non-resumable
  (`blocked_by`), `APPROVED`, null or an unreadable snapshot stay
  resumable; (8) `unknown` is resumable, `behind` and `draft` are not. A
  fall-through continues to the claim, and the leaf re-checks as the TOCTOU
  backstop. A non-resumable refusal runs no republish; a resumable one runs
  today's forced republish (not deduped, Z5) so a stranded
  `fishhawk_audit_complete` check heals. Neither takes a claim nor writes a
  settle row.
- **Precedence (Z1).** The #3109 conflict guard refuses a conflicting PR
  (`dirty`, or `mergeable` false) with `409 merge_conflicting` BEFORE the
  verdict and the gate, unchanged. A conflict first seen by the pre-read or
  the leaf means the PR turned conflicting after the guard: inline answers
  `409 merge_conflicting` with `verdict_recorded: true`, the delegated arm an
  observe-only conflict note, never not-merge-ready. Every other
  not-merge-ready refusal answers `409 merge_checks_pending` reason
  `not_merge_ready` (`mergeable_state`, `resumable`, `blocked_by`); the
  delegated arm is observe-only with the `merge_not_ready` object. An
  unattributed pinned REST 405 keeps the `502 merge_dispatch_failed`.
- **Typed refusal; the basis decides the claim (#4749).** A head mismatch is
  `forge.ErrMergeConflict` carrying a `*githubclient.HeadMismatchError` that
  names its basis. `classifyMergeDispatchOutcome` releases the claim
  (`merge_dispatch_settled` outcome `released`) ONLY on `precheck` or
  `rest_sha`; `graphql_reread` (no longer produced since #4676, retained for
  rows recorded before it), or an empty or unrecognised basis, is
  uncertain (`mergeDispatchHeadMismatchUncertain`): the claim is
  `dispatch_failed` and a re-invoke answers `merge_already_dispatched` until
  reconciliation or the operator re-arm. The settled row carries
  `refusal_basis`, `expected_head_sha` and `observed_head_sha`. The reported
  claim state is the SETTLE outcome (a release that did not land is
  `dispatch_failed` too, worded as exactly that). Inline answers 409
  `merge_head_moved` with details `{run_id, pr_url, verdict_sequence,
  head_sha (the pin), refusal_basis, next_step: "fishhawk_merge_run"}`; the
  re-observe still runs first, so a PR that landed answers `already_merged`.
  Delegated returns `mergeDispatchHeadMoved`, which is observe-only with the
  note that follows the settle outcome (`autoDriveHeadMovedNote`, #4683: the
  released, basis-held, release-failed or unclaimed note) and an INFO log
  (`pinned_to`, `refusal_basis`, `forge_guarantees_nothing_applied`,
  `claim_outcome` = the settle outcome), never "merge dispatch failed"; on a
  released claim the next tick re-gates at the new head, on a
  `dispatch_failed` one every later tick is observe-only already-claimed
  until reconciliation or the operator re-arm. #4617's observe-before-settle
  runs first, so a landed merge never reaches this arm. The message and the log name "the head
  the merge-candidate gate admitted". They add "the head the approval was
  evaluated at" (and the fold, for the re-invoke) ONLY when the review stage
  declares an approval gate (`forgeApprovalFolded`): a gate-less run has no
  evaluated approval.
- **What `refusal_basis` guarantees.** `precheck` (the client's GET showed a
  different head; no mutation was sent) and `rest_sha` (ANY 409 on the pinned
  REST PUT, which GitHub documents as a sha mismatch, so the label names the
  status, not a proven mismatch) are refusals where nothing applied, and only
  these say "Nothing merged". An EMPTY pre-check head is not the expected
  head, so it is refused as a `precheck` mismatch (fail closed, released: no
  mutation was sent), while an empty re-read head stayed uncertain (#4683). `graphql_reread` (pre-#4676 rows only) is INFERRED: the pinned enable
  answered a GraphQL error and a fresh GET then showed a different head.
  GitHub documents no wording for an `expectedHeadOid` mismatch, so if that
  mutation had in fact applied, auto-merge may be armed at the pinned head.
  `unknown` (a leaf with no `HeadMismatchError`) is treated the same. For
  both, the 409 message says the basis is not a forge guarantee and tells the
  operator to inspect the pull request. For `graphql_reread` the claim is
  NOT released (#4749): it is `dispatch_failed`, the message says the
  refusal_basis does not prove the forge applied nothing, and a re-invoke
  answers `merge_already_dispatched` until the operator re-arm (GitHub's
  ordinary refusal of a stale `expectedHeadOid` also lands here, so that
  case now costs a re-arm). `unknown` from a bare REST 409 (no
  `HeadMismatchError`) still releases: a re-invoke re-runs the gate (and, on
  a declared gate, the fold) at the new head, so no Fishhawk re-dispatch
  merges the moved head unapproved.
- **Empty head keeps the unpinned ladder.** An empty head means no head was
  evaluated: an ungated D7 admit (every GitLab-family run, any run the gate
  cannot probe) or a merged-PR admit. An unpinned `ErrMergeConflict` keeps
  the inline 502 `merge_dispatch_failed` and the delegated "merge dispatch
  failed". A declared-gate approval cannot reach the dispatch with an empty
  head, because the fold refuses `head_unknown`.
- **Behaviour change.** Gate-less GitHub runs are now pinned to the head the
  merge-candidate gate admitted too (one rule: pin whenever an evaluated head
  exists). A head that moves between the gate and the dispatch answers 409
  `merge_head_moved` instead of merging a head the gate never verified.
- **GitLab (R6).** `ForgeMerger`'s non-github arm refuses a non-empty pin with
  `ErrHeadPinnedMergeUnsupported` before resolving or calling any forge, so a
  pin is never silently dropped. It is unreachable on the inline and
  delegated paths: GitLab runs carry no gate head
  (`TestHeadPinnedMergeUnsupported_UnreachableWithoutGitHubInstallation`).
  The refusal is UNCERTAIN BY DESIGN (#4683): `classifyMergeDispatchOutcome`
  answers `dispatch_failed`, never released, because it is a deterministic
  capability refusal and a release would re-dispatch into it (ADR-093 D4):
  merge-on-pass step 9 would match no typed-refusal case, fall to the final
  transient hold and re-claim at step 8 on every pump. Left uncertain, the
  claim strands once, loudly
  (`TestClassifyMergeDispatchOutcome_HeadPinRefusalStaysUncertain`).
- **Residuals (auto-merge persistence, #4676).**
  - *Closed for dispatches after deploy.* A head-pinned GitHub dispatch,
    inline or delegated, gate-less runs included, is one synchronous REST
    merge pinned by `sha` and never arms an auto-merge, so a write-access
    push after the dispatch cannot fire a merge at a head the fold never
    judged. GitHub disables auto-merge only on a push by someone WITHOUT
    write permission
    (<https://docs.github.com/en/pull-requests/collaborating-with-pull-requests/incorporating-changes-from-a-pull-request/automatically-merging-a-pull-request>),
    which is why an armed pinned enable was not safe. Merge-on-pass was
    already synchronous (`MergePullRequestAtHead`).
  - *Not closed by construction (accepted residuals).* (1) An UNPINNED
    dispatch (a GitLab-family run, or an ungated GitHub admit) still queues
    an auto-merge. (2) The orchestrator's check-gated `auto_merge` stage
    (`orchestrator.go` `dispatchAutoMergeStage` → `enableAutoMerge`) still
    arms an unpinned auto-merge. (3) The campaign driver keeps ticking
    observe-only on a NON-resumable delegated not-merge-ready state
    (`behind`, `draft`, `review_required`, `changes_requested`) and raises no
    decision or page: it reads only Acted, Paged, DecisionRequired and Note
    (an operator follow-up).
  - *Auto-merges ARMED BEFORE DEPLOY (X7, revised for Z3).* They are not
    disarmed, and their runs hold a `dispatched` D1 claim. A dispatched claim
    is never re-armed (`../../mergequeue/README.md` § "Merge-dispatch
    ledger") and #4676 adds no claim-deletion path, so Fishhawk cannot
    re-dispatch these runs: a re-invoke answers `merge_already_dispatched`.
    The procedure that works:
    1. List open Fishhawk pull requests with auto-merge armed:
       `gh pr list --state open --limit 1000 --json number,headRefOid,autoMergeRequest`.
       The list must be complete: `gh pr list` returns 30 by default, so
       raise `--limit` above the repository's open-PR count and confirm
       the returned count is below it, or an older armed PR is missed.
    2. Compare each PR head (`headRefOid`) with the claim head
       (`fishhawk_get_merge_queue` `dispatch_claim`, or
       `fishhawk_get_run_status`).
    3. Disable auto-merge: `gh pr merge <n> --disable-auto`.
    4. If the PR head EQUALS the claim head and the run should land, verify
       the head yourself, then merge by hand under your own identity, pinned:
       `gh pr merge <n> --match-head-commit <head>`. If the PR head DIFFERS
       from the claim head, treat it as UNJUDGED (CC9): merge it by hand only
       after a fresh qualifying approval at the current head, green required
       checks including `fishhawk_audit_complete`, no open blocking concern
       and a current acceptance verdict; otherwise leave auto-merge disabled
       and do not merge.
    5. When the webhook does not settle the run, use
       `fishhawk_record_merge_observation`, then `fishhawk_reconcile_merge`,
       as `run_status` `completion_blocked.recovery` names. A dispatched claim
       whose PR reads merged is the normal settled state.
  - *ADR-109 A1 point 4 is unchanged.* Inline and delegated claims stay
    outside orphan release. Its rationale (a dispatched row is normal while
    GitHub auto-merge is armed) no longer applies to a pinned GitHub
    dispatch, but the decision holds: a synchronous pinned 200 leaves a
    `dispatched` claim until the pull_request webhook settles the run. No
    amendment.
  - *Unsupported.* A branch whose protection or ruleset requires GitHub's
    native merge queue
    (<https://docs.github.com/en/repositories/configuring-branches-and-merges-in-your-repository/configuring-pull-request-merges/managing-a-merge-queue>)
    is UNSUPPORTED for a pinned dispatch. This is known but unverified.
  - *Ruleset bypass (Z9).* The GitHub App must NOT be on a ruleset bypass
    list. GitHub computes `mergeable_state` in a background job
    (<https://docs.github.com/en/rest/pulls/pulls#get-a-pull-request>), and a
    bypass actor can merge through requirements
    (<https://docs.github.com/en/repositories/configuring-branches-and-merges-in-your-repository/managing-rulesets/about-rulesets>),
    so a bypass-capable App's PUT could land past a pending required check
    while the read still says clean. The readiness reads narrow that window
    but cannot close it for a bypass actor.
  - A late approval (for example after a queue advance that dismissed the
    earlier one) clears the yield on the next re-probe if every other gate
    passes (no re-invoke needed). An operator publication whose head the queue
    advanced still needs a new merge request for that head.
- **The not-ready wait (#4676, Z5/Z6).** `fishhawk_merge_run` returns at once
  on a non-resumable `not_merge_ready` and re-POSTs a resumable one every
  30s (`mergeNotReadyPollInterval`) within its `timeout_seconds` budget;
  GitHub's `unstable` (`reason` `checks_pending`) keeps the 3s cadence. One
  resumable POST costs about 6-7 forge requests on a gate-less run (the
  conflict-guard GET, the gate's GET and compare, the tier-(b) observe GET on
  a re-POST, the pre-read GET, the review snapshot on `blocked`, and the
  forced republish's check-run create); a declared gate adds the fold's
  snapshot plus one permission read per counted approver (typically 9,
  worst case 18) and one `merge_queue_authorized` row per POST. The default
  360s wait makes at most 13 POSTs (about 90 / 117 / 234 requests, 13 check
  runs); the 600s maximum at most 21. `fishhawk_drive_run` keeps polling a
  resumable delegated state within `max_minutes` at its default poll
  interval (at most 30s), calling the gate on alternate ticks (CC10), and
  stops with `decision_required:merge_not_ready` on a non-resumable one; the
  campaign driver ticks at `campaigndriver.DefaultInterval` (60s) with the
  same per-tick cost until the state clears. Against the 5,000 requests per
  hour GitHub App installation limit
  (<https://docs.github.com/en/rest/using-the-rest-api/rate-limits-for-the-rest-api#primary-rate-limit-for-github-app-installations>)
  one waiting run uses well under 10%. The forced republish is NOT deduped:
  it runs on every resumable refusal and every fall-through, exactly as it
  runs before every dispatch, so a stale-green required check stays
  unreachable; its cost is bounded by the cadence, not a cache.
- **Operator walk (#4676, live validation).** Pass rule: both parts pass.
  - *(a) No pinned dispatch arms an auto-merge.* On a disposable PR, first
    reproduce the pre-#4676 product path by hand (the product no longer
    sends it): resolve the node id (`gh pr view <n> --json id,headRefOid`),
    then run
    `gh api graphql -f query='mutation($pullRequestId: ID!, $mergeMethod: PullRequestMergeMethod!, $expectedHeadOid: GitObjectID!) { enablePullRequestAutoMerge(input: {pullRequestId: $pullRequestId, mergeMethod: $mergeMethod, expectedHeadOid: $expectedHeadOid}) { pullRequest { number autoMergeRequest { enabledAt } } } }' -f pullRequestId=<node id> -f mergeMethod=SQUASH -f expectedHeadOid=<head sha>`,
    push a commit with write access, and record whether
    `autoMergeRequest` is still set (`gh pr view <n> --json autoMergeRequest`);
    then disable it (`gh pr merge <n> --disable-auto`). Then drive a pinned
    run's `fishhawk_merge_run` before the PR is merge-ready: it must answer
    `checks_pending` reason `not_merge_ready`, and the PR timeline must show
    no auto-merge-enabled event.
  - *(b) The wait converges.* After that refusal, once the PR is approved and
    its required checks pass, the merge must land within N = 2 re-invokes of
    `fishhawk_merge_run` at the default `timeout_seconds` after the first
    invocation (at most three invocations, about 18 minutes). Record the
    measured `mergeable_state` recompute latency. Anything slower FAILS the
    walk and is filed as a follow-up to retune the cadence or the timeout.
- **Tests.** `forge_approval_test.go` (the fold;
  `TestFoldSnapshot_VetoUndeterminedNamesDismissReview` over three read
  error classes; `TestReviewGateApprovalSequence_ReadErrorRefuses` and
  `TestWriteMergeQueueAuthorized_StageReadErrorWritesNothing`, which reads
  the audit chain back), `forge_approval_e2e_test.go`
  (inline, delegated and merge-on-pass, including the H2 head-moved row per
  path, the unresolvable-veto 409 row and
  `TestForgeApprovalE2E_InlineStageReadErrorRefuses`), `merge_queue_merge_test.go` (the wait/yield table, evidence
  order, failure modes, post-refusal rows 4/5),
  `merge_queue_eligibility_test.go` (variant restriction),
  `merge_head_pin_e2e_test.go` (the #4641 pin: precheck and REST arms on the
  inline and delegated paths, plus a gate-less pinned merge; the #4676 pin:
  `TestMergeHeadPinE2E_PinnedNeverArmsAutoMerge` with inline, delegated,
  control and inline_pre_read subtests, and
  `TestMergeHeadPinE2E_PinnedMergeStates`, one row per `mergeable_state`
  class plus the 405 and the dirty-precedence rows), and
  `merge_not_ready_test.go` (the server pre-read and the inline and delegated
  answers).

### Operator-publication merge hold (`operator_publication_hold.go`, ADR-180, [#5444](https://github.com/kuhlman-labs/fishhawk/issues/5444))

`forgeApprovalFold` is the ADR-112 fold (`approvalFold`) followed by this hold. The hold runs only on a decision that would admit the merge, so it can refuse a merge and never allow one. It covers the inline merge, the delegated merge, merge-on-pass, the yield re-probe and train membership. The queue admission's veto leg uses `approvalFold` alone, because it reads only the veto. It is the reader half: [operator publication](endpoints.md#operator-publication) writes the rows it judges.

- **Binding, for every GitHub run, with or without an approval gate.** A pull request that another run published merges only through that run (`publication_bound_to_another_run`).
  - Every attempt is judged on its own. A `human_led_publication_settled` row settles the one started row its `publication_sequence` names. It finishes the attempt only with a `pr_number`, or with `outcome: not_created` when the forge is known to hold no pull request. Every number recorded for an attempt counts, whatever a later row says. A result that cannot be read in full, or that names no attempt of its run, leaves every attempt of that run unfinished, and a pull request number it names counts for the whole run.
  - A finished attempt is compared by pull request number. An unfinished one may have opened a pull request before it stopped, so a pull request on its branch, in the same repository, is held as `publication_undetermined`. A pull request whose own branch name `validPersistBranch` refuses is held then too. A row whose branch cannot be a git branch matches every branch of its repository, and one that names no valid repository belongs to its run's.
  - The audit log is read once per decision, in pages of 1,000 publication rows, through the fail-closed sequence reader. The pull request is read only when this repository has an unfinished attempt and this run did not publish the pull request itself.
  - The hold reads the run's pull request URL with the mergers' own reading (`gitHubPullRequestTarget`), once a publication of the repository exists. A URL that reading refuses is held as `publication_repository_mismatch`.
  - Forge auto-merge on a check-gated review stage does not run the fold, and reads only the number from the URL, so the URL is judged there for every run. The orchestrator asks `Server.AutoMergeHeld` there through its `AutoMergeHold` hook. A failed read is tried three times; a lasting hold leaves the stage `dispatched`, as a failed forge call does, and the run says why: an `auto_merge_held` row with `reason`, `detail` and `next_step`, shown on the issue timeline of a run that has an issue, once per reason in a row. When the audit log cannot be written, only the server log says it. A merge does not settle a stage left `dispatched`: cancel the run, or use `reconcile-merge` with `supersede_stranded` once the merge is recorded and the stage has been idle for 24 hours.
- **Declared commits, for a publication-shaped run whose pull request was not opened by a person.** The shape is `operatorPublicationShape`: one human review stage with a required pull request input and one approval gate with `members`, `count: 1` and `not: [author, agent]`. Only an opener that `forgeReviewIdentityValid` accepts counts as a person. This also holds a pull request that any other app opened, such as a dependency bot, when a run of this shape carries it: merge it on the forge under the repository's own rules.
  - Each commit in base...head must be listed by a `human_led_publication_started` row of this run for the same repository, branch and base, and be named by a later `operator_commit_vouched` row from the same person that carries that row's sequence as `publication_sequence`. The vouch route never writes that key. The other way in is a clean recorded advance from a declared head (`cleanChainReaches`, ADR-112 R1(a)).
  - A vouch recorded after the fold read its authors answers `publication_undetermined`, so an approval is never judged against fewer authors than the hold saw.
  - No delegated merge (ADR-180 point 1): `delegatedForgeApproval` stays observe-only, whatever a workflow or campaign delegates. A queued merge proceeds only when a caller requested it for that very head (`publicationQueueFold`, `publication_merge_not_requested`): a head the queue moved to, or a re-entered intent, needs a new request. The two other automatic paths cannot take this shape: a train needs an implement-stage verify command, and forge auto-merge needs a check gate.
  - An agent credential may request the merge. It cannot supply the listed person's approval of the head, nor publish. `merge_verdict_recorded` and `merge_queue_entered` name the requester's `credential_kind` beside the actor.
  - Refusals: `publication_commit_undeclared`, `publication_base_changed`, `publication_repository_mismatch` when the pull request URL is not a pull request link of the run's own repository, whoever opened the pull request, and `publication_quorum_unsupported` when the effective count is above one.
- **A failed read holds.** An audit read error, a failed or partial pull request read, a moved head, and a commit list that is truncated, repeats a commit, has no total or lacks the head all answer `publication_undetermined`. It is the only reason with a `next_step` (`retry_after`); the others carry an empty one.
- **Result and time.** A held decision is `undetermined`. In the queue `publication_undetermined` waits at its head like any other undetermined approval; the other reasons yield at once as `operator_publication_held`, because waiting clears none of them. The hold shares the fold's one `forgeApprovalFoldTimeout` deadline.
- **Known limits.** The forge pins only the head of a merge, so a pull request retargeted after the hold read its base is not caught. The binding compares repository names, so it does not follow a rename.

### ADR-112 R3 yield and R5 visibility ([#4632](https://github.com/kuhlman-labs/fishhawk/issues/4632))

ADR-112 (#4622, ratified v4.1) R3 and R5 replace #4619's interim DROP/EJECT
posture. R3: "On window expiry (including for REVIEW_REQUIRED, which follows
row 3: wait, then yield), or immediately on vetoed or provider_unsupported,
the entry YIELDS." A yielded entry is held with a marker the queue's
admission skips; clearing the marker is the only way back in. Store
contract (columns, CAS keys, order): `backend/internal/mergequeue/README.md`
§ "Yield".

- **Vocabulary (`merge_queue_yield.go`).** `yield_reason` is closed:
  `forge_approval_vetoed`, `_review_required`, `_dismissed`, `_absent`,
  `_undetermined`, `_reviews_truncated`, `_provider_unsupported`,
  `_identity_provider_unconfigured` (a `member_of` gate with no identity
  provider, keyed on the fold's REASON), `operator_publication_held` (the
  ADR-180 hold), `forge_review_required` (row 4),
  and the docs/adr/112 A3 merge-gate reasons (row 1) `merge_checks_red`,
  `merge_checks_pending` and `merge_review_pending` (the yield_reason
  `merge_checks_pending` is distinct from the merge endpoint's 409 error
  code of the same name). `next_step` is DERIVED through the total mapping
  `mergeQueueYieldNextStep` (`approve_pr` | `dismiss_review` | `retry_after`
  | `retrigger_ci` | `configure_identity_provider` | `none`; `merge_checks_red`
  → `retrigger_ci`, the other two merge-gate reasons → `retry_after`), never
  stored on the entry; `MergeQueueYieldVocabulary()` exposes a fresh copy for
  the server / MCP / OpenAPI drift pin
  (`mcpserver`'s `TestMergeQueueYieldVocabulary_AgreesAcrossServerMCPAndOpenAPI`); the
  `merge_queue_yielded` row's `next_step` is the same mapping value
  (`mergeOnPassFoldYield` never takes the fold's own `NextStep`, #4764), so
  the recorded row and every read surface agree. The mapping matches the
  fold's own `NextStep` for every result except `veto_undetermined`, whose
  fold names `dismiss_review` (the inline 409) while its yield
  `forge_approval_undetermined` maps to `retry_after`. `yield_detail` is
  forge-derived and UNTRUSTED: THE sanitiser `mergeQueueYieldDetail` (tokens
  redacted, first line only, control characters dropped, bounded) runs at
  the queue write and at every read sink.
- **Wait, then yield (merge-on-pass).** `mergeOnPassFoldYield`: vetoed,
  provider_unsupported, identity_provider_unconfigured and
  `operator_publication_held` yield at once;
  review_required, dismissed, absent, undetermined and reviews_truncated
  WAIT. A wait is `Store.ApprovalWaitPassed(entry, epoch, window)` OUTSIDE
  the merge-intent lock (#5154: refused, stamping nothing, once another pump
  stamped the entry `merging`): the anchor `approval_wait_started_at` is persisted
  once per episode (never reset by a readvance, `Unadmit` or a
  re-admission) and expiry is judged on the database clock. Not expired →
  the entry holds and the pump stops; expired → `Store.YieldPassed` (one
  transaction: held, marker stamped, `enqueued_at` and the anchor kept,
  under the `admission_epoch` CAS and phase `passed`, #4876: a stale
  out-of-lock yield never moves an entry another pump stamped `merging`) and
  the pump CONTINUES. Window:
  `Config.MergeQueueApprovalWait` (zero = 30m), fishhawkd
  `--merge-queue-approval-wait` / `FISHHAWKD_MERGE_QUEUE_APPROVAL_WAIT` (a
  non-positive or unparseable value refuses startup). Row 4 (a typed RELEASE
  refusal whose fresh snapshot reads REVIEW_REQUIRED, CHANGES_REQUESTED or
  BLOCKED; a null reviewDecision is row 5's eject) yields
  `forge_review_required` with the claim released. The 409 readvance and
  this row-4 yield first return the released entry to `passed` under the
  lock (§ "Merge-on-pass (ADR-093 D3/D6)", released claim → `passed`), so
  the pump's out-of-lock `YieldPassed` / `UnadmitPassed` can land. The
  expired-wait and merge-gate enforcements yield with plain `Store.Yield`
  inside the lock, after their pre-yield refusal re-read phase `passed`, the
  in-flight registry and the D1 claim.
- **Expired-wait enforcement (#4748, `mergeOnPassEnforceExpiredWait`).**
  Once an approval wait is OPEN in this admission epoch
  (`approval_wait_started_at` set AND `approval_wait_open`, docs/adr/112
  A3.7 rule (i)), the deadline is also enforced on the pre-claim paths that return before the
  await_approval outcome: every readvance (base moved, head moved) and every
  approval-uncertain TRANSIENT hold carries the yield an expired wait applies
  (`mergeOnPassOutcome.ExpiryYield`). Non-transient holds are OUTSIDE this
  enforcement (`not_mergeable_yet`, `overlap_refused`,
  `inline_merge_dispatched`, `intent_row_missing`, `verify_not_passed`,
  `merge_lock_unavailable`, `entry_changed`, and `merged_claim_unread`
  below); the deadline is enforced on pre-claim readvances and
  approval-uncertain transient holds only. The pump hands the decision to the
  enforcement, which, after a no-lock pre-filter (an ExpiryYield, no in-flight
  mark of the decision's own, a readvance or hold, an OPEN approval wait: a
  readvance or hold never STARTS an episode, and an anchor RETAINED across a
  clear with no open wait never fires, so readvance, transient and
  merge-gate holds after a clear follow their own rules), takes the run's merge-intent
  lock, the same lock that guards `SetPhase(merging)` and
  `ClaimMergeDispatch` (first-officer ruling C1). Inside it, in order: re-read
  the entry (live, same epoch, phase passed), the in-process in-flight
  registry, the D1 claim (a claim, dispatched or dispatch_failed, holds:
  ADR-109), then `Store.ApprovalWait`; only when expired does it `Store.Yield`
  and append `merge_queue_yielded` (site `merge_on_pass`), still inside the
  lock, and the pump continues (`expired_yielded`, not counted against the
  readvance bound). Any refusal holds with no ExpiryYield (the next pump
  re-decides); not expired applies the readvance or hold unchanged. It makes
  NO forge call: the forge reads (the base-move fold, the review snapshots)
  stay in the decision, before it. This is an APPLICATION of ADR-112 R3 step
  8, not a new direction. R3 reads: "Merge-on-pass. Step 4 and the in-lock
  step 8 wait or yield as above; they never drop an entry carrying intent."
  and "Never inside the lock: the wait is a held outcome repeated across
  pumps, never held inside the merge-intent lock (its fn bound is 90 s). It
  takes no ledger claim." The judgement is in-lock per R3 step 8; the wait
  remains a held outcome outside the lock per R3's "never inside the lock"
  bullet (one bounded ApprovalWait judgement plus one Yield inside the 90 s
  fn bound, never a held wait; the await path is unchanged and
  `TestMergeQueueYield_WaitAndYieldRunOutsideTheMergeIntentLock` still pins
  it outside the lock).
  - A review-snapshot read failure at step 6b is an UNDETERMINED approval
    result: it waits at the head (await_approval), then yields
    `forge_approval_undetermined` (`retry_after`); it no longer holds
    transient.
  - A base move on an anchored entry runs the fold at the verified head
    first (writing nothing), so an expiry yield names the real reason: a read
    error → `forge_approval_undetermined`; merged → settle merged; head moved
    → readvance `head_moved`; approved → no ExpiryYield; any other result → the
    fold's yield. That path yields ONLY on expiry, a qualified veto included
    (#4748 R4): an anchored vetoed entry re-advances and meets the veto's
    immediate yield at step 6b on its next pass. An entry with no anchor
    re-advances with the generic `forge_approval_undetermined` ExpiryYield and
    no fold read.
  - A `head_moved` readvance past expiry yields at the OLD anchored head; the
    re-probe's reanchor arm then moves it to the current head (ADR-112 A1.1).
  - The reconcile-merged hold (the PR merged, the run's dispatch claim
    unreadable) is `merged_claim_unread`, never transient, so it carries no
    ExpiryYield and never yields (M1).
  - The ADR-093 D8 resume is not routed through the enforcement.
- **Base change (first-officer ruling D).** A base change ends the
  approval-wait episode. The row re-enters the new base's FIFO at the tail,
  unmarked, with a fresh approval_wait_started_at. R3's no-reset rule applies
  within one base. (The store's base-change arm drops the old row
  `base_changed` and inserts a new one, so neither the marker nor the wait
  anchor crosses; a same-base head move keeps both, approval condition C2.
  `TestEnqueue_BaseChangeStartsNewWaitEpisode`.)
- **Admission.** An intent-bearing admission evaluates no approval leg; it
  keeps the review-round / coverage legs and runs the R2 veto through the
  fold, then applies docs/adr/112 A3.3's four-row table (§ "docs/adr/112
  Amendment A3: merge-gate legs hold or yield, never drop"): a veto, alone
  or beside a red check, yields at the admission epoch (`admitYielded`, the
  pump continues); `veto_undetermined` is undeterminable. The entry and
  anchor-less (ADR-092 rebase-path) variants keep their approval
  requirement.
- **Entry (`merge_run` queue arm).** With a head-pinned merger bound, an
  ineligibility made ONLY of approval-leg reasons (`not_approved` →
  `forge_approval_absent`, `changes_requested` → `forge_approval_vetoed`)
  enqueues a YIELDED held row with intent: `merge_queue_entered` (payload
  `yielded`, `yield_reason`) is appended first, then the queue write and
  `merge_queue_yielded` (site `merge_run`); 202 `queued` names the yield and
  the next step. A same-base LIVE entry is never marked; any other
  ineligibility keeps the 409 with no verdict, intent or queue row written;
  the inline path still refuses and writes nothing. An active entry with intent
  blocks the inline `merge_run` (ADR-109), also after its yield clears, until
  the entry settles, the run is cancelled, or the operator withdraws the
  intent while it is yielded (§ "Withdraw intent (ADR-112 R3, #4685)").
- **Re-probe (`merge_queue_yield_reprobe.go`).** `StartMergeQueueYieldReprobe`
  ticks at `MergeCandidateQueuePumpInterval` beside the pump. Per base it
  re-probes AT MOST ONE due row under the exponential backoff (points at
  interval·2^k up to 16 intervals, then every 16 intervals). ADR-112
  Amendment A2.1: each row carries a per-entry, process-local SERVICE MARK
  (the yielded_at and age at which this process last probed it, and a
  strictly increasing service seq), advanced ONLY for the probed row, even
  when its probe did nothing; a row is due when a point fell in
  `(servicedAge, age]` (`yieldReprobeDueAfter`), and a never-serviced row or
  a later `yielded_at` (a new episode) judges `(0, age]`. Marks are pruned
  only after a FULLY listed sweep (ActiveBases and every ListForBase
  succeeded), so a failed listing never drops a mark. A2.2: among a base's
  due rows the probed one is the OLDEST service mark first, never-serviced
  first, ties by `(yielded_at, id)` (`yieldServicedBefore`), so N due rows on
  a base are each probed within N sweeps. Judging each row against its own
  mark means a sweep that overran its tick never skips a point and no row
  past the cap starves on a tick-parity stride (concern 8b3f29f5). The ADR-093
  D4 re-entry sweep keeps its own previous-sweep window (`yieldReprobeDue(age,
  since, interval)`). The targeted re-probe never touches the marks. Each
  probe runs with no store transaction open, in docs/adr/112 A3.4's order
  (§ "docs/adr/112 Amendment A3: merge-gate legs hold or yield, never
  drop"): gate-independent PR-head discovery (a moved head →
  `ReanchorYielded` to the current head KEEPING the marker and the episode;
  a head move never clears a marker), the fold at the anchored head, the
  merge-gate legs (an undeterminable result → nothing, fail closed), then
  the tier (`mergeQueueYieldTier`). Not blocked → `ClearYield` (CAS on
  `anchored_head_sha` and `yield_revision`) → `merge_queue_yield_cleared` →
  a detached pump (the row rejoins FIFO at its `enqueued_at`). Blocked with
  the same reason → nothing; with another reason → `UpdateYield` + a
  `merge_queue_yielded` transition row; merged, closed, a transport error or
  a CAS conflict → nothing. Every automatic path (the sweep, the targeted
  re-probe, the approval and check_run webhook triggers) judges unforced, so
  an unchanged forge state never loops clear → re-admit → refused PUT →
  re-yield; the operator's explicit `merge_run` re-invoke forces ONE
  re-attempt (`force`, A3.9: it skips ONLY the row-4 fresh snapshot).
  Targeted, no-backoff re-probes: a `merge_run` re-invoke on a queued
  yielded entry (and the inline `merge_queue_owns_merge` refusal on one), an
  approved `pull_request_review` whose `commit_id` equals the anchored head
  (at most once per run per pump interval), and a completed `check_run` at
  the anchored head (A3.8); a webhook is a trigger only, the probe is the
  sole decision.
- **One episode per base ref (docs/adr/112 A3.7).** A live entry re-yielding
  on the same base ref as its LAST cleared episode
  (`mergeQueueYieldContinuation`, read from the last
  `merge_queue_yield_cleared` row naming the entry id and base ref) keeps
  that episode's `yielded_at`, WHATEVER the reason or head
  (`mergequeue.YieldMarker.Continue`, judged in the store's own statement):
  the backoff age keeps growing and the episode is posted once. Another base
  ref or a missing cleared row is a new episode. A re-probe racing the
  re-yield with the PRIOR marker cannot clear or overwrite it: every marker
  write bumps `yield_revision` and the yielded-row writes compare-and-swap on
  it (A3.6). Residual: the posted-once notice is keyed on `yielded_at`, so a
  new blocker after a clear in a continued episode is not re-posted (widens
  #4675).
- **Surfacing and audit.** `merge_queue_yielded` (INTERNAL: entry_id,
  base_ref, head_sha, yield_reason, yield_detail, next_step, site
  `merge_on_pass` | `admission` | `merge_run` | `reprobe` | `reprobe_heal`,
  precedence_row, yielded_at, transition_from?), `merge_queue_yield_posted`
  (operator-visible on the run's ISSUE thread activity timeline, once per
  `(entry_id, yielded_at)` episode, for a yield older than one tick, under
  the run's merge-intent lock so two replicas cannot both post) and
  `merge_queue_yield_cleared` (INTERNAL, the resolution). A `Yield` /
  `ClearYield` CAS that committed is never rolled back when its row fails to
  append: the failure logs at ERROR with entry_id and yielded_at, and the
  sweep re-appends a missing `merge_queue_yielded` row for a still-marked
  episode (site `reprobe_heal`).
- **Visibility (R5).** ONE projection, `mergeQueueYieldProjectionFor`
  (`merge_queue_read.go`), feeds the queue read's `entries[]` and
  `head_of_line` and `runMergeCandidateQueuePayload` (run read and gate
  view): `yield_reason`, the sanitised `yield_detail`, `yielded_at` and the
  derived `next_step` on a yielded entry; `approval_wait_started_at`
  whenever the episode's wait anchor is set (a live entry waiting at the
  head too). Entries follow the store order (live, unmarked held, yielded);
  a yielded entry carries no `eta_seconds`; the run read's `note` names the
  yield and its remedy from the closed vocabulary only
  (`mergeQueueYieldRemedy`), never the detail. MCP: the three mirrors in
  `mcpserver/client.go` carry the five fields, and `next_actions`'
  `foldMergeQueueYield` adds the remedy per `next_step` (`approve_pr`,
  `dismiss_review`, `retrigger_ci` → `fishhawk_retrigger_ci` {run_id},
  `retry_after` → `fishhawk_merge_run` (an already offered
  `fishhawk_merge_run` is rewritten in place, never duplicated; the prose
  names the pending checks or settling review round for the merge-gate
  reasons), `configure_identity_provider`; `none` adds nothing), built only
  from the closed vocabulary; for a merge-gate reason the run note and the
  fold's prose say the re-probe clears the marker when every merge-gate leg
  passes at the anchored head, never "a qualifying forge approval"; an
  out-of-vocabulary `yield_reason` renders generically and `yield_detail`
  never reaches it (contract: `backend/internal/mcpserver/README.md` §
  "Yielded entries").
- **Rollback.** Revert the slice PRs together (store, eligibility,
  merge-on-pass, re-probe), or first clear the markers with `UPDATE
  merge_candidate_queue_entries SET yield_reason=NULL, yield_detail=NULL,
  yielded_at=NULL, approval_wait_started_at=NULL WHERE state='held'`: a
  partial revert above the store otherwise strands every yielded row. The
  0109 down migration needs the binary reverted first.
- **Tests and counterfactual vehicles.** Store: `mergequeue/store_test.go`
  (wait anchor survives Unadmit/re-admission; AdmitNext skips a yielded
  row that is OLDEST by `enqueued_at`; Yield under the epoch CAS; ClearYield
  CAS read-back; a marker never written on a live row). Merge-on-pass and
  pump: `merge_queue_merge_test.go` (the wait/yield table, row 4),
  `merge_queue_yield_test.go` (`TestMergeOnPassFoldYield_Table`,
  `TestMergeQueueYieldNextStep_AgreesWithFold`, and the cross-layer
  `TestMergeOnPassVetoUndetermined_YieldRowAgreesWithReadSurface`: the
  `merge_queue_yielded` row's `next_step` equals the read projection's),
  `merge_queue_e2e_test.go` (dismissed waits then yields and B merges in the
  SAME pump; gate-less BLOCKED yields; the anchor survives a readvance; #4748:
  an expired wait yields on repeated base movement, on a repeated transient
  hold, after a snapshot failure, and on a head-moved readvance, then
  re-anchors and clears; an approved base-move fold re-advances past an
  expired wait), `merge_queue_merge_test.go`
  (`TestMergeQueueMergeOnPass_BaseMovedWithEstablishedWait`, the R4 table;
  `TestMergeQueueMergeOnPass_FoldFailureModes`, the M1 row),
  `merge_queue_yield_test.go` (`TestMergeOnPassEnforceExpiredWait_Guards`;
  `TestMergeOnPassExpiredWaitYield_ConcurrentDispatchClaimSuppressesYield`,
  the C1 lock),
  `merge_queue_eligibility_test.go` (no approval leg on intent admission;
  veto alone yields; non-approval + veto drops). Re-probe:
  `merge_queue_yield_reprobe_test.go` (due table, clear, transition,
  head-moved re-anchor, posted-once under two concurrent sweeps, heal).
  Entry/triggers: `merge_run_test.go`, `pullrequest_review_events_test.go`
  (a non-anchored review SHA triggers nothing), `forge_approval_e2e_test.go`.
  Visibility: `merge_queue_read_test.go`
  (`TestMergeQueueRead_YieldedEntryOrderedLastNoETAAndSanitised`,
  `TestMergeQueueRead_HeadOfLineYieldFields`), `runs_get_test.go`
  (`TestGetRun_MergeCandidateQueue_Yielded`), and `mcpserver`'s
  `TestMergeQueueYieldMirrors_DecodeServerWireLiterals` (strict decode of
  the server's spelling into all three mirrors) and
  `TestFoldMergeQueueYield_*`.

### docs/adr/112 Amendment A3: merge-gate legs hold or yield, never drop ([#4780](https://github.com/kuhlman-labs/fishhawk/issues/4780))

Authority: docs/adr/112 Amendment A3 (A3.1-A3.9, ratified 2026-10-30;
`docs/adr/112-queue-merge-forge-approval-predicate.md`). Before A3 a red
required check at step 4 dropped an intent-bearing head of line
`not_merge_eligible` and lost the operator's merge intent. Under A3 a
RETRYABLE merge-gate leg never drops an intent-bearing entry before
dispatch: it holds the line for a bounded window or yields its place. Store
contract (columns, CAS keys, `GateWait`, budget): `backend/internal/mergequeue/README.md`
§ "Yield".

- **A3.1 the legs (`merge_queue_eligibility.go`).** The PR-head checks leg
  classifies with `mergeoutcome.ClassifyMergeGateCI` (per suite the latest
  attempt decides; completed in the fail set or cancelled = red; § "Merge
  queue" leg (c) above). `mergeGateLegsOf` maps the reason codes onto A3.1's
  retryable set: (a) Red = `checks_red`; (b) Pending = `checks_not_green`,
  which in the MERGE variant includes zero runs and every checks-read
  failure; (c) Review = `review_pending` / `review_coverage_incomplete`.
  Veto (`forge_approval_vetoed`), Other (any other determined code) and
  Undeterminable sit beside them.
- **A3.2 merge-on-pass step 4 (`merge_queue_merge.go`).** (a) yields
  `merge_checks_red` / `retrigger_ci` at once (`await_gate`, Immediate);
  (b) and (c) return `await_gate` and `mergeOnPassEnforceGateWait` calls
  `Store.GateWait(entry, epoch, s.mergeQueueGateWait())` OUTSIDE the
  merge-intent lock: an open, unexpired window holds the line (the base
  frozen, the pump stops); Expired or NoToken takes the lock, runs
  `mergeOnPassPreYieldRefusal` (entry re-read, in-flight registry, D1 claim;
  a refusal holds) and yields `merge_checks_pending` or
  `merge_review_pending` / `retry_after`. Pending beside review reads
  `merge_checks_pending`; red beside any non-retryable determined reason
  drops `not_merge_eligible`; a GateWait write error holds. The out-of-lock
  `GateWait` is still a live + epoch CAS only (no phase guard, unlike
  `ApprovalWaitPassed`, #5154): a known residual. The window is
  `Config.MergeQueueGateWait` (fishhawkd `--merge-queue-gate-wait` /
  `FISHHAWKD_MERGE_QUEUE_GATE_WAIT`, default the approval wait;
  `backend/README.md`), opens at the entry's FIRST (b)/(c) hold in an
  admission epoch (never at admission), continues within the epoch ((b)
  then (c) spends one token) and never reads or writes
  `approval_wait_started_at`.
- **A3.3 admission (`merge_candidate_queue.go`).** An intent-bearing
  admission's ineligible branch, FIRST matching row: (1) Undeterminable →
  unadmit, intent kept; (2) Other → drop `not_merge_eligible`, even beside a
  veto or a retryable leg; (3) Veto, alone or beside Red → the veto yield
  (R3 row 2); (4) Red and/or Review with no veto → the merge-gate yield
  (`mergeGateYieldFor`) at the admission epoch (`admitYielded`, FIFO
  position kept, the pump continues). An entry without intent keeps the
  drop. Unchanged: the ENTRY site (`merge_run`'s enqueue arm) still refuses a
  red check or zero runs with its `merge_queue_ineligible` hint
  (`TestMergeRun_EntrySiteStillRefusesRedAndZeroRuns`).
- **A3.4 one clear predicate (`merge_queue_yield_reprobe.go`).** The
  re-probe clears a marker only when the fold is approved, every merge-gate
  leg passes at the anchored head under the merge variant, and, while
  `row4_flag` is set or the stored reason is `forge_review_required` (unless
  forced), a fresh snapshot no longer reads
  `REVIEW_REQUIRED`, `CHANGES_REQUESTED` or `BLOCKED`. PR-head discovery is
  gate-independent: the probe reads the PR first and re-anchors a moved head
  (`ReanchorYielded`), so a gate-less repair push is found even though a
  gate-less fold is approved unless another run published the pull request
  (ADR-180). That read is a HARD precondition: a run
  with no GitHub client, no installation or no tracked PR, or a failed read,
  does nothing (marker kept, nothing written), so its yield never clears
  automatically, the operator's `merge_run` re-invoke included (it runs the
  same probe). Merge-on-pass holds such a run transient on the same missing
  installation, so an unread clear would only re-admit an entry that cannot
  merge (`TestMergeQueueYieldReprobe_NothingBranches`).
- **A3.5 tiers (`mergeQueueYieldTier`).** 1 veto > 2 merge-gate (red >
  pending > review) > 3 row-4 (flag set or reason `forge_review_required`,
  fresh snapshot present) > 4 any
  other non-approved fold (`mergeOnPassFoldYield`). Blocked with the stored
  reason → nothing; another reason → `UpdateYield` + a `merge_queue_yielded`
  transition row. The merge-gate reasons are precedence row 1
  (`mergeQueueYieldRowEligibility`).
- **A3.6 `row4_flag` and `yield_revision`.** A `forge_review_required` yield
  sets `row4_flag`; no reason transition clears it; only a successful clear
  whose own snapshot showed the condition gone clears it (a forced clear
  keeps it). 0115 backfills the flag on every pre-0115
  `forge_review_required` yield, and tier 3 also reads that stored reason,
  so a row-4 marker a pre-0115 or reverted binary wrote without the flag
  keeps its obligation (concern fd0cf884,
  `TestMigrateDown_MergeQueueGateWaitReversal`,
  `TestMergeQueueYieldReprobe_UpgradedForgeReviewRequiredWithoutFlagKeepsTheYield`). Every marker write (Yield, Enqueue's mark, UpdateYield,
  ClearYield, ReanchorYielded) bumps `yield_revision`, and the yielded-row
  writes compare-and-swap on `(anchored_head_sha, yield_revision)`, so a
  delayed probe holding an older revision cannot clear or overwrite a newer
  marker.
- **A3.7 episode, windows and budget.** The continuation key is the entry's
  last cleared episode on the same base ref, whatever the reason or head
  (§ "One episode per base ref"). `approval_wait_started_at` is RETAINED
  across a clear or re-admission (once per episode): a later approval-fold
  block in the same episode gets no fresh window, so `Store.ApprovalWait`
  reports it expired and that await_approval yields its `forge_approval_*`
  reason at once (intended). `approval_wait_open` means only "an approval
  wait is open in THIS epoch"; `mergeOnPassEnforceExpiredWait` applies the
  approval anchor's expiry only while it is true, so a retained anchor never
  expires a readvance, transient or merge-gate hold. The merge-gate window is
  per admission epoch, drawn from a persisted per-entry budget of
  `mergequeue.GateHoldBudget` (3) tokens refilled one per
  `GateHoldRefill` (1 h) not holding: `k = floor((now -
  gate_tokens_refilled_at) / 60 min)` CLAMPED to `[0, 3]`, no negative
  remainder, the refill clock never past now. An empty budget yields at
  once. A base retarget (A1.2) is a new row with a full budget and no
  anchors.
- **A3.8 the check_run trigger (`merge_queue_checkrun_trigger.go`).**
  `webhook.go` routes a `check_run` delivery (beside `ingestCheckRun` and
  the CI-policy re-evaluation; best-effort, never a 5xx) to
  `triggerMergeQueueYieldOnCheckRun`: action `completed` at a yielded,
  intent-bearing entry's anchored head, for a name in the run's required
  checks snapshot (any observed name when the snapshot is nil or empty),
  probes `ReprobeMergeQueueYield(ctx, runID, false)`. A per-run, PROCESS-LOCAL
  coalescer gives single flight, dedupe by check-run id, the approval
  webhook's per-run minimum interval (`MergeCandidateQueuePumpInterval`),
  and coalescing that never drops: a trigger during an in-flight probe or
  inside the interval records exactly ONE follow-up PER PROCESS. Duplicates
  across replicas are harmless because the clear CASes on
  `(anchored_head_sha, yield_revision)`; the sweep remains the shared
  fallback. A scheduled follow-up's timer holds no drain slot; probes start
  only through `spawnMergeQueueYieldProbe`, which `Server.Shutdown` closes
  before its drain, so a timer firing during or after the drain starts
  nothing (concern 548f1a65,
  `TestCheckRunTrigger_ShutdownStartsNoScheduledFollowUp`).
- **A3.9 force.** The operator's `merge_run` re-invoke forces the probe,
  which skips ONLY the row-4 fresh snapshot; it never skips the fold, the
  veto, the merge-gate legs or the CAS, and a forced clear keeps
  `row4_flag`.
- **Surfaces.** The run payload's note and remedy, the `merge_run` 202 and
  `next_actions` are reason-aware: `retrigger_ci` names
  `fishhawk_retrigger_ci`, and a merge-gate yield clears when every
  merge-gate leg passes, never on "a qualifying forge approval" (`runs.go`
  `mergeQueueYieldRemedy`, `merge_run.go` `mergeRunYieldNextStepText`,
  `mcpserver` `foldMergeQueueYield`; OpenAPI `MergeQueueYieldReason` /
  `MergeQueueNextStep`, pinned three ways by
  `TestMergeQueueYieldVocabulary_AgreesAcrossServerMCPAndOpenAPI`).
- **Operator walk expectation: the cancelled-sibling CI shape YIELDS.** A
  concurrency-cancelled sibling run's red `CI Pass`, or a completed-cancelled
  latest attempt, is red under A3.1(a): the entry yields `merge_checks_red`
  / `retrigger_ci` and does NOT merge through (no superseded- or
  cancelled-run tolerance; A3 declines it). This diverges from #4780's issue
  text, which asked for the newest completed run to win; re-run the checks
  with `fishhawk_retrigger_ci` and the check_run trigger clears the yield.
- **Residuals (A3, stated, not fixed).** Admission's checks-read uncertainty
  still unadmits and can stall the base; undeterminable review, spec,
  acceptance or concern reads keep the unbounded hold; a re-opened round
  that posts a blocking concern drops as row 2 of A3.3; the posted-once
  notice is keyed on `yielded_at` (widens #4675); a hold that ends early is
  charged as holding for up to its full window, so the refill can lag A3.7, never lead it. Out of scope for A3: #4832,
  #4835. #4803 since added the guard's verify-only exemption, and ADR-115 A2 (#5751)
  then narrowed the guard to conflict-resolution passes (§ "Merge overlap guard").
- **Tests.** Classifier: `mergeoutcome`'s `TestClassifyMergeGateCI`,
  `TestClassifyMergeCI_UnchangedByGateRules`. Legs:
  `TestMergeQueueChecksLeg_A31`, `TestMergeGateLegsOf`. Store
  (`mergequeue/store_test.go`): `TestGateWait_*`,
  `TestYieldRevision_EveryMarkerWriteBumps`,
  `TestClearYield_StaleRevisionRefused`,
  `TestUpdateYield_StaleRevisionCannotOverwriteNewerReason`,
  `TestRow4Flag_Lifecycle`, `TestClearYield_RetainsApprovalAnchorAndClosesWait`,
  `TestApprovalWait_RetainedAnchorAfterClear`,
  `TestYield_ContinuesLastClearedEpisodeOnSameBaseRef`. Server:
  `TestMergeGateYieldFor`, `TestMergeOnPassEnforceExpiredWait_ClosedApprovalWaitNeverFires`,
  `TestReprobe_A34_*`, `TestReprobe_A35_TierTransitions`, `TestReprobe_A36_*`,
  `TestReprobe_A37`, `TestReprobe_A39_ForceSkipsOnlySnapshot`,
  `TestMergeOnPass_A32_Step4`, `TestMergeOnPassEnforceGateWait`,
  `TestMergeOnPass_GateHoldNeverSetsApprovalAnchor`,
  `TestMergeOnPass_GateWindowStartsAtFirstHoldNotAdmission`,
  `TestAdmission_A33Table`, `TestCheckRunTrigger_*`,
  `TestWebhook_CheckRunRoutesToYieldTrigger`, and the cross-layer
  `TestMergeQueueE2E_A3MergeGateLegsHoldOrYieldNeverDrop`. Surfaces:
  `TestMergeQueueYieldRemedy_*`, `TestMergeRunYieldNextStepText_*`,
  `mcpserver`'s `TestFoldMergeQueueYield_*` and the server-to-MCP e2e
  `integration/mcp`'s `TestE2E_MergeQueue_MergeChecksRedYieldOffersRetriggerCI`.

### Merge queue read (`merge_queue_read.go`)

`GET /v0/repos/{owner}/{name}/merge-queue[?base_ref=]`.

- **Scope tier.** A run-bound `mcp:run:<uuid>` token is refused
  `403 run_token_forbidden` (`isRunBoundSubject`) — the payload names other
  runs and their heads. Every other caller needs `read:audit`
  (`scopeMergeQueueRead` = `scopeGateViewRead`, via `requireWriteScope`: 401
  anonymous, 403 `insufficient_scope`); a cookie-session operator passes.
  Repo visibility is a point-read DENY (`enforceRepoVisibility`).
- **Account scope.** The caller identity's `AccountID` is the
  `mergequeue.Base` account, so another account's queue on the same
  repository and base is structurally unreadable; an untenanted caller reads
  the untenanted queue; a non-UUID account fails closed 500
  (`callerAccountUUID`). Without `base_ref` the bases are `ActiveBases`
  filtered to that account and repository, plus each base with a standing
  merge window (§ "Operator merge window") and each base with a standing
  ADR-152 D2 occupancy (`OccupancyStore.OccupiedBases`, which lists every
  account's bases, filtered in the handler exactly like `ActiveBases`;
  approval condition K1 of #5721), each listed once.
- **Body.** Per base: `entries` from `ListForBase` (live first, then
  unmarked held FIFO unless promoted, then yielded held) with `position`
  (1-based among held), `merge_intent` / `merge_intent_at`, `promoted`,
  anchors, `eta_seconds` (never on
  a yielded entry) and the ADR-112 R5 yield fields (§ "ADR-112 R3 yield and
  R5 visibility"); `head_of_line` = the first
  entry with `current_head_sha` read best-effort from the forge (one read per
  base; `current_head_unavailable` = `run_read_failed` | `forge_unwired` |
  `pull_request_unresolvable` | `forge_read_failed`); `eta_basis`
  `{samples, median_seconds?, note}`; `ejections[]` (§ "Ejection, re-entry
  and promote (ADR-093 slice 3)"); and the ADR-150 D8 fields (#5651,
  `merge_queue_train_read.go`) `effective_depth`, `train_revision`,
  `train[]`, `unplaced_reservation?` and `wait`, below; `merge_window?`
  (§ "Operator merge window"); and `occupancies[]` and
  `external_advances[]` (§ "External advances (ADR-152 D4)").
- **Head-of-line run, read once.** `mergeQueueBaseViewFor` reads
  `entries[0]`'s run ONCE (`mergeQueueHeadOfLineRun`; a nil `RunRepo` is
  `errMergeQueueRunRepoUnwired`) and hands the same row, or the same error, to
  the effective-depth resolution and to `mergeQueueCurrentHead`, so the two
  cannot disagree within one request. The current-head degrade is unchanged
  (`run_read_failed`).
- **Effective depth (ADR-150 D1/D8).** `effective_depth {declared, depth,
  reasons[], stop?}` is `resolveTrainDepth` (§ "Effective train depth") for
  the head-of-line run. The read resolves for the HEAD-OF-LINE entry's run,
  not the train head; the two coincide except for a landed-but-unsettled head,
  and #5648's builder may align or change the choice. A run-read failure fails
  CLOSED to `mergequeue.ResolveDepth(DepthInputs{DeclarationUnreadable:
  true})`: depth 1, `declaration_unreadable`, and the read answers 200. An
  empty base resolves with no run. `declared` is 1 when no head-of-line run
  supplies a declaration (an empty base, or a run-read failure). A `Server`
  not built by `New` (nil `trainDepth`) gets the no-run resolution and never
  panics. `reasons` is never null. `stop {reason, detail?, stopped_at}` is
  the train row's D6 stop (detail through `mergeQueueYieldDetail`), set when
  `TrainView` reads a stopped row; it is authoritative for a stop even when
  `reasons` omits `base_stopped` (the depth-1 fast path reads no train state).
  The resolver reads `Train` outside `TrainView`'s snapshot, so under a
  concurrent stop or resume `reasons` and `stop` can disagree for one read.
- **Train (ADR-150 D8).** When the store implements
  `mergequeue.TrainViewReader`, `TrainView` (one read-only repeatable-read
  snapshot, lock-free) gives `train_revision` and the positions
  (`mergeQueueTrainPositionsFor`). Listing rule: at depth above 1 the first
  `min(depth, slots)` slots; at ANY depth the list extends through the last
  slot holding a live candidate or named by the unresolved reservation, capped
  at `mergequeue.MaxTrainDepth`, so a clamp never hides live train state;
  otherwise `[]`. Each position carries `head_sha` (H_k), the live
  `candidate` (identity, creation revision and position, state, C_{k-1},
  C_k once built, `verdict_reused`), `pass_state` (`none | pending | passed |
  failed`, `mergeQueuePassState`), `red_held` (D6: a failed position while
  some position ahead of it has not passed) and the `reservation` when it
  names the position's entry; a reservation naming no listed position is
  `unplaced_reservation`. Without the capability: revision 0 and `train []`.
  In production no writer creates candidates, stops or reservations until
  #5648, #5649 and #5650 land.
- **Wait (ADR-150 D8).** When the store implements
  `mergequeue.LandingWaitReader`, `RecentLandingWaits(base, 20)` gives
  `wait {samples, median_seconds?, p90_seconds?, note}` (enqueue to settle of
  the newest merged entries, account-scoped; `landingWaitStats`: the median
  is `medianLineTurnSeconds`, the p90 nearest-rank, index `(9n+9)/10 - 1`).
  The note is always set; without the capability `samples` is 0. It is
  distinct from `eta_basis`'s admission-to-merge line turn.
- **ETA at depth above 1.** A held, non-yielded entry at listed train
  position k gets `eta = (k-1) x median` (the train positions ahead of it;
  0 means none ahead, not an immediate landing); every other held entry keeps
  `held position x median`, and `eta_basis.note` becomes
  `mergeQueueETABasisTrainNote`. At depth 1 every value and the note are
  unchanged.
- **Watch status (out of scope).** The Watch status read (ADR-151 D3,
  `watch_status.go` `readMergeQueue`) shares `mergeQueueBaseViewFor`, so it
  pays the new reads and inherits their fail-closed posture, but
  `watchOverlayQueueBase` does not pass `effective_depth`, `train[]`,
  `unplaced_reservation` or `wait` through. A later passthrough of `train[]`
  / `unplaced_reservation` (both name other runs) MUST apply the same
  per-run visibility filter (K4) that `entries`, `head_of_line` and
  `ejections` get in `readMergeQueue`. The #5721 `occupancies[]` and
  `external_advances[]` are set by `handleGetMergeQueue` only, so the watch
  status carries neither (both name other runs).
- **ETA basis.** `eta_seconds` = `position` x the median of
  `RecentLineTurns(base, 10)` (admission to merge of the base's newest merged
  entries, database clock, account-scoped), rounded to the second; omitted
  for the live entry and with no history. A line turn ends at the queue's
  own merge-on-pass (§ "Merge-on-pass (ADR-093 D3/D6)"), not the operator's
  merge step. The `eta_basis.note` string still carries the slice-1 wording
  (an operator follow-up).
- **Fail posture.** `503 merge_queue_unconfigured` unwired, answered only
  AFTER the run-bound refusal and the scope check (the sibling merge verb's
  order), so an anonymous or under-scoped caller cannot learn whether a queue
  is wired (`TestMergeQueueRead_Unconfigured`); any store read error is
  `500 internal_error` with no partial body, including `TrainView` and
  `RecentLandingWaits`; a store without either capability degrades (train
  `[]`, revision 0, wait samples 0) and answers 200; a head-of-line run read
  failure clamps the depth (above) and answers 200; the forge reads (current
  head, protection) never fail the read. The #5721 reads (`OccupiedBases`,
  `OccupanciesForBase`, `ExternalAdvancesForBase`) fail closed 500 too; a
  store without `mergequeue.OccupancyStore` or
  `mergequeue.ExternalAdvanceStore` answers `occupancies []` (an in-effect
  window still listed) and `external_advances []`, and an occupancy's run read
  degrades to `pull_request_unavailable` and answers 200.
- **Tests.** `merge_queue_read_test.go` over the real store (mcq fixture):
  FIFO positions, intent, head of line and ETA together; account isolation
  (A / B / untenanted on one repo and base); the auth ladder (including the
  shipped route, 401 not 404); unconfigured; non-UUID account; repo
  forbidden; each store read error; each head-of-line degrade; the held head
  of line; `medianLineTurnSeconds`; the yielded entry (ordered last, no
  ETA, sanitised detail, every yield key on the wire) and the head-of-line
  yield / wait fields; the empty `base_ref=release` block's raw keys (the
  D8 keys present, `unplaced_reservation` absent). `merge_queue_train_read_test.go`
  (the mcq fixture plus a fake protection reader injected through
  `newTrainDepthResolver`; trains, candidates and reservations seeded by SQL):
  `TestMergeQueueRead_DepthOneUnchangedPlusAdditiveFields`,
  `_ThreePositionTrain`, `_HeldRedUntilAheadPassed`, `_StopClampsWithReason`
  (the stop applied before candidates are seeded; a token-shaped multi-line
  detail read sanitised), `_ProtectionUnreadableClampsToOne`,
  `_EffectiveDepthRunReadFailsClosed`, `_TrainETACountsPositionsAhead` (a
  conflict-held entry skipped; a held position 1 with nothing live reads 0),
  `_UnplacedReservation`, `_WaitMedianAndP90`, `_NewStoreReadsFailClosed`,
  `_CapabilitiesAbsentDegrade`; the pure tables `TestMergeQueuePassState`,
  `TestMergeQueueTrainPositions_RedHeldUntilAheadPassed`,
  `TestMergeQueueTrainPositions_ListingRule`,
  `TestLandingWaitStats_NearestRankP90`; and
  `TestOpenAPIDocumentsMergeQueueTrainRead`, which pins each D8 schema's
  OpenAPI property names to the Go json tags. `runs_get_test.go` /
  `gateview_test.go` pin `merge_intent` (and `runs_get_test.go` the yield
  fields and note) on the run read and the gate view. The #5721 fields:
  § "External advances (ADR-152 D4)" lists their tests.

### Head-of-line wire projections (`merge_candidate_pass.go`, [#5683](https://github.com/kuhlman-labs/fishhawk/issues/5683))

Three read-time projections; nothing is written and the stored phase is never
rewritten. Helpers carry the `headOfLineWire` prefix.

- **Derived phase.** On a LIVE entry whose recorded phase is `verifying`,
  `headOfLineWirePhaseFor` reads the run's NEWEST implement stage (the stage
  the watch composer's `passStage` picks) and, when it is pending or
  `awaiting_host_dispatch`, its `Concurrency.StatusForStages` row, then calls
  the watch overlay's own pure `watchQueuePhase`:

  | Pass stage | `phase` | Added fields |
  |---|---|---|
  | dispatched, running | `verifying` | `verify_stage_id` |
  | pending / `awaiting_host_dispatch` with a counting slot row (`watchSlotCounts`) | `verify_queued` | `verify_stage_id`, `verify_queue_group`, `verify_queue_status`, `verify_queue_position` |
  | pending / `awaiting_host_dispatch`, no counting row (incl. a waiter past `QueueTTL`) | `verify_not_dispatched` | `verify_stage_id`, `verify_next_step: fishhawk_dispatch_stage` |
  | succeeded, failed, cancelled, superseded, `awaiting_approval` | `verify_settled` | `verify_stage_id` |
  | `awaiting_scope_decision` | `verify_awaiting_scope_decision` | `verify_stage_id` |

  The merge-queue read, the run read and the gate view therefore agree with
  the watch overlay on every successfully-read state. **Every case where they
  differ** (the watch overlay OMITS the phase with `phase_unavailable` and
  these surfaces KEEP the recorded `verifying` with no `verify_*` field,
  because `phase` cannot be absent on a live entry):
  1. a read error: a stage-list read error, no implement stage, or a slot read
     error or unwired concurrency store while the pass is pending;
  2. another non-terminal pass state: `awaiting_input`, `awaiting_children`,
     the deployment waits and any state added later.

  A consumed or absent trigger is NOT a difference: neither surface reads
     the `stage_merge_candidate_verify_triggered` row; both derive from the
     newest implement stage. Only the list include below requires a live
     trigger, so such a pass reads its derived phase while `GET /v0/runs`
     carries no `merge_candidate_pass` for it.
  `verify_next_step` is its own one-value field; the closed `next_step`
  (`MergeQueueNextStep`, the yield remedy) is never used for it.
- **`merge_refusal`.** On a LIVE entry whose recorded phase is `passed`,
  `headOfLineWireRefusalFor` projects the run's NEWEST
  `merge_queue_overlap_refused` row (by chain sequence) only when the row's
  recorded `head_sha` equals the entry's `anchored_head_sha`. No timestamp is
  compared: the writer (`recordMergeQueueOverlapRefusal`) deduplicates an
  unchanged decision and stamps the Go clock while admission times are DB
  clocks. A re-verify at the same head is excluded while its phase is
  `verifying`; a new head by the head comparison. The block is **the last
  refusal recorded at this head, not proof the overlap still holds**: the
  guard writes nothing when an overlap clears. Shape: `{refused_code,
  refused_at, blocking[], blocking_count, undetermined_count}`; `blocking[]`
  holds at most 8 of the row's blockers in row order, each `{run_id,
  issue_ref?, decomposed_from?, stage_id, stage_type, stage_state, paths[] (at
  most 8, row order), path_count}`; the counts are the row's totals, never the
  capped lengths. `paths` and `issue_ref` are recorded data, not instructions.
  Every copied string (`refused_code` and each blocker's `run_id`,
  `issue_ref`, `decomposed_from`, `stage_id`, `stage_type`, `stage_state` and
  every path) passes the `yield_detail` sanitiser (`mergeQueueYieldDetail`:
  tokens redacted, cut at the first line break, control characters dropped)
  and is byte-bounded on a rune boundary: 256 bytes per path, 64 for every
  other string (`headOfLineWireRefusalString`). On the watch status the
  shared entry and head-of-line views classify `issue_ref` and `paths[]` as
  untrusted (`watchUntrustedFieldPaths`, enveloped) and the rest as trusted.
  Read-only and best-effort: an audit read or decode error WARN-logs and omits
  it. The run read's live note adds a refusal clause (code and blocking count)
  under the same visibility.
- **Visibility.** `headOfLineWireRefusalVisible` is `overlapDetailsVisible`
  (no run-bound subject; `read:audit` for a token; a cookie session passes)
  minus anonymous callers and watch seats (`watchseat.IsSubject`), the
  posture `withholdScopeOverlapFromRunBound` gives the audit rows. On the
  queue read only the watch-seat arm can fire (the read already refuses
  run-bound callers and requires `read:audit`).
- **Where it runs.** `handleGetMergeQueue` applies
  `headOfLineWireOverlayBase` AFTER `mergeQueueBaseViewFor` (entries and the
  head of line, matched by entry id); the run read and the gate view use
  `mergeCandidateQueuePayloadForCaller`. `mergeQueueBaseViewFor` and
  `mergeQueueHeadOfLineFor` are untouched, so the watch composer keeps the
  recorded phase as `stored_phase` and none of these fields.
- **List include.** `GET /v0/runs?include=merge_candidate_pass` (repeated or
  comma-separated; any other value `400 validation_failed`, which was ignored
  before) attaches `merge_candidate_pass {stage_id, trigger_sequence,
  live_head}` to each RUNNING row whose implement stage is pending or
  `awaiting_host_dispatch` with a live trigger (`liveMergeCandidateTrigger`,
  the `isMergeCandidateVerifyPass` predicate); `live_head` is the active entry
  being live. Anonymous `401 authentication_required`, run-bound
  `403 run_token_forbidden`; a per-row read error omits that row's block.
  The include deliberately does NOT require `read:audit` (a recorded
  decision, #5683 approval condition 5): the host-dispatcher token must read
  it, and `live_head` and `trigger_sequence` carry no more than the run read
  already exposes. No new field is gated on `read:audit`.
- **Tests.** `merge_candidate_pass_test.go`
  (`TestMergeQueueRead_HeadOfLineWireDerivedPhase`,
  `TestMergeQueueRead_HeadOfLineWireAgreesWithWatch`,
  `TestMergeQueueRead_HeadOfLineWireMergeRefusalCapped`,
  `TestHeadOfLineWireRefusalVisible`, the watch-seat and read-error cases),
  `merge_queue_read_test.go` `TestMergeQueueRead_HeadOfLineWireMergeRefusal`
  (the real writer, incl. its dedupe), `runs_get_test.go`
  `TestGetRun_HeadOfLineWireRefusalVisibility` /
  `TestGetRun_HeadOfLineWireDerivedPhase` /
  `TestGateView_HeadOfLineWireMergeRefusalWithheld`, `runs_list_test.go`
  `TestListRuns_HeadOfLineWireInclude*`, `watch_status_test.go`
  `TestWatchStatus_HeadOfLineWireStoredPhaseUnprojected`, and
  `integration/mcp` `TestE2E_MergeQueue_HeadOfLineWireSurvivesEveryHop`.

### Ejection, re-entry and promote (ADR-093 slice 3)

ADR-093 D4 plus the D2 promote verb (E87.6 / [#4297](https://github.com/kuhlman-labs/fishhawk/issues/4297)). Four parts, one per file.

- **Ejection record (`merge_queue_eject.go`).** Every ejection appends ONE
  `merge_queue_ejected` row (actor system, INTERNAL — not an issue-comment
  surface) `{entry_id, repo, base_ref, reason, merge_intent,
  anchored_head_sha, next_step, remedy, fixup_routed? (verify_failed),
  refusal?, forge_reason?, forge_detail?}`, written ONLY by the call whose
  `Settle`/`SettleAt` settled the entry (a redelivered hook writes nothing).
  `next_step` is a TOTAL mapping of the reason (`mergeQueueEjectNextStep`):
  `verify_failed` → `await_delegated_fixup` when ADR-090 D6 routed a
  delegated fix-up, else `fishhawk_fixup_stage`; `advance_conflict` →
  `fishhawk_rebase_run_branch` (it starts the bounded conflict-resolution
  pass; the pump never auto-starts one); `forge_merge_refused` →
  `fishhawk_merge_run`; `pass_not_startable` → `fishhawk_get_run_status`;
  anything else → `fishhawk_merge_run`. `remedy` is built from that closed
  vocabulary only; `forge_detail` is untrusted forge text through the yield
  sanitiser. The verdict hook defers the row so
  `succeedMergeCandidateVerifiedStage` writes it AFTER
  `routeMergeCandidateFailure` and it states what D6 did; every other
  `verify_failed` arm (the failed start, a failed verdict at admission,
  merge-on-pass seeing a failed verdict) derives `fixup_routed` from the
  run's `stage_fixup_triggered` row for that failed verdict, matched by
  CHAIN SEQUENCE (`mergeQueueVerifyFailedRouted`), and fails closed to not
  routed. The row is best-effort (after the store commit): a lost row costs
  the automatic re-entry, never the operator's.
- **Forge refusals eject exactly once (ADR-112 R3 rows 4–5, ADR-093 D4).** In
  `mergeOnPassLocked` every typed refusal of the pinned merge PUT
  (`ErrPullRequestNotMergeable` → `not_mergeable`, `ErrMergeUnprocessable` →
  `unprocessable`, `ErrPullRequestUnstableStatus` → `checks_not_settled`)
  first runs the row-4 snapshot (`mergeOnPassRefusalNeedsReview`): review
  required or `BLOCKED` → the entry YIELDS `forge_review_required` /
  `approve_pr`. Only otherwise does it eject `forge_merge_refused` naming the
  code. The unstable-status arm used to hold as transient, so the next pump
  claimed and dispatched again. **The asymmetry is deliberate — do not
  "fix" one arm to match the other:** pending checks HOLD before dispatch
  (step 4's merge-gate window, then a `merge_checks_pending` yield,
  docs/adr/112 A3.2), so slow CI never ejects; only the
  forge's own refusal of the merge PUT ejects, and its `forge_detail` /
  remedy say the checks were not settled at the merge attempt (remedy:
  `fishhawk_merge_run` once they settle). The `checks_not_settled`
  `forge_detail` is a short fixed lead (`mergeQueueChecksNotSettledDetail`)
  plus the forge's text sanitised BEFORE the lead is added, so a realistic
  forge message survives the 300-byte `forgeApprovalDetailMaxBytes` bound
  both sinks re-apply; the remedy (closed vocabulary) carries the asymmetry
  (#4705).
- **`forge_reason` `merge_method_refused` (E93.2 / #4658).** A new value
  inside ADR-093 D4's existing ejection-reason mechanism, not a new direction.
  It names a merge the run's declared merge method (workflow-v2
  `merge_method` in the run's cached ADMISSION spec; absent = squash) cannot
  carry, on two arms:
  - **Pre-lock static eject.** `mergeQueueMergeOnPass` calls
    `staticMergeMethodRefusal` right after the run read and the run-terminal
    drop, BEFORE the installation guard, the PR read, eligibility, the
    republish and the merge-intent lock — so before the fold, the verdict,
    `SetPhase(merging)` and `ClaimMergeDispatch`. A forge family that cannot
    apply the method per merge request (GitLab x `rebase`), or an admission
    spec that does not parse (`merge_method_undeterminable`, fail-closed),
    settles the entry EJECTED `forge_merge_refused` with this `forge_reason`.
    An eject, not a hold: the admission declaration never changes, so a hold
    would block the head of the line forever (the pre-lock `verify_failed`
    eject is the precedent). A production GitLab run holds earlier paths
    (no GitHub installation), so this arm is defence in depth.
  - **Post-dispatch attribution.** `ForgeMerger` re-reads the repository's
    documented merge settings after a typed refusal and wraps it as a
    `*MergeMethodRefusalError` only when the declared method is disallowed.
    The typed-refusal arm above is UNCHANGED in order: the claim settles
    first through the unchanged `classifyMergeDispatchOutcome` (its release
    set is byte-for-byte unchanged), and ADR-112 R3 row 4 is decided FIRST —
    so a method refusal on a run whose fresh snapshot shows review required
    YIELDS `approve_pr` rather than ejecting `merge_method_refused`.
    `mergeQueueForgeReasonFor` decides `merge_method_refused` BEFORE
    `not_mergeable` (the refusal rides alongside the original sentinel).
  - **Field-built details.** Both arms set the settle detail and
    `forge_detail` from `FieldDetail()` (method, source, citation, reason,
    allowed methods) — never `mergeErr.Error()` or the refusal's Cause — so
    no forge response text or credential reaches the ejection row. The
    remedy: change the repository's merge settings for THIS run or merge by
    hand; a declaration edit applies to runs admitted after it merges.
  - **Attribution is best-effort.** The settings re-read is bounded by the
    caller's context, which on merge-on-pass is the 30s call context the
    merge itself consumed; a slow merge can leave no time for the read, so a
    `not_mergeable` refusal does NOT prove the declared method was allowed.
  The inline (`409 merge_method_refused`, nothing recorded) and delegated
  (observe-only, before the fold and the claim) paths refuse the same static
  combination before their claim; the projection's closed `forge_reason` set
  (`merge_queue_read.go`) admits the value.
- **Automatic re-entry (`merge_queue_reentry.go`).** `sweepMergeQueueReentries`
  runs on the yield re-probe ticker after `sweepMergeQueueYields`. Each
  `mergequeue.ReentryReader` candidate (an ejected `verify_failed` row with
  merge intent, still its run's newest row, on a non-terminal run) is judged
  only when DUE on the `yieldReprobeDue` schedule over the row's
  database-clock settled age, process-local (ADR-112 A1.4: after a restart
  the window is `(0, age]`). One tick reads ONE page of at most
  `mergeQueueReentryLimit` (50) candidates after a process-local keyset
  cursor (`mergeQueueReentryPager`, `(settled_at, id)`); a full page moves the
  cursor to its last row and a short page wraps it to the oldest, so 50
  candidates that never pass a gate (unrouted, never pushed) cannot hide every
  newer one from the read (#4297). Across several pages a page's due window
  reaches back to the start of the previous cycle (the last read of that
  page at the latest), so no schedule point falls between two reads; with one
  page it is the time since the previous sweep. It re-enters only when: no
  stage of the run is `dispatched` or `running` (ADR-115 D4 compliance); its
  `merge_queue_ejected` row says `fixup_routed: true`; a `fixup_pushed` row's
  chain sequence follows that row's; the `merge_queue_entered` row AT the
  entry's `MergeIntentSequence` exists (never the newest such row); the PR
  is open on the base with a moved head that is in the QUALIFYING-HEAD SET
  (below); and the ENTRY-variant eligibility passes at the new head with a
  LIVE forge approval read there (an approval the fix-up push dismissed means
  no re-entry, and an approval-only failure is SKIPPED, never enqueued
  yielded; unifying it with the A1.3 clear predicate is #4686). Under the
  run's merge-intent lock `LatestForRun` must still be that ejected row; the
  PR is re-read there (`mergeOnPassForgeCallTimeout`, inside the store's 90s
  intent fn deadline, as merge-on-pass's forge calls under the same lock) and
  must still be open on the base at the SAME head the sweep evaluated
  (`errReentryHeadMoved`), and the set is re-derived: the newest post-ejection
  `fixup_pushed` row must still be the sweep's and the head must still
  qualify against it (`errReentryHeadUnqualified`). A PR or chain read that
  fails or times out there is no re-entry; the ejected row stays and the next
  due tick re-evaluates it. Then a `merge_queue_entered` row is appended
  BEFORE the write (actor SYSTEM, `reentry: true`, `reentry_basis
  delegated_fixup_passed`, `reentry_of_entry_id`, `original_intent_sequence`,
  `ejected_sequence`, `fixup_pushed_sequence`, the additive
  `reentry_head_chain` — the ordered head SHAs from the fix-up's pushed head
  to the re-entry head, nothing else; no reader requires it — and the
  original verdict prose: merge-on-pass still binds to the verified head,
  never a SHA in that prose) and `Enqueue` inserts a FRESH row at the TAIL
  carrying that row's sequence. A failed append writes no entry.
  - **Qualifying-head set (#4703).** The SEED is the `head_sha` of the newest
    `fixup_pushed` row after the ejection (gate 3's row; an older, superseded
    fix-up push does not qualify, and a row naming no head seeds nothing).
    Then every product push the chain records AFTER that row, walked in
    chain-SEQUENCE order (never forge time), adds its head when its parent is
    already in the set: `acceptance_scenarios_pushed` and
    `conflict_resolution_pushed` (`base_sha` → `head_sha`; both runners report
    `base_sha` as the prior branch head they committed on), and a
    `branch_rebased` row passing the shared ADR-112 `isCleanAdvance`
    (`prior_head_sha` → `merge_commit_sha`). Membership is read from audit
    rows only, written from authenticated runner reports or the rebase writer,
    never from a commit author string. On an installation-bearing run the
    `fixup_pushed`, acceptance and conflict rows were forge-checked when
    written (an exact head, plus a first-parent base on the two edge kinds; §
    "Forge-confirmed push reports"), so the walk reads no forge edge itself
    and gate 5 still pins the terminal head to the live PR. A skipped run's
    rows, and rows older than that check, were not checked, and no check says
    who authored a commit. A head outside the set is SKIPPED
    (never dropped) and falls back to the operator's `fishhawk_merge_run`: a
    foreign push, an `operator_commit_vouched` commit, a `child_pushed` head,
    a `branch_reset` to a non-member, an unverified or legacy base merge
    (`clean_verified` false or absent, or a new head that is not the merge
    commit), or a product push whose base is itself foreign.
  - **Why a conflict-resolution head qualifies here.** `cleanChainReaches`
    CLEARS approval carriers on a `conflict_resolution_pushed` row; this set
    does not. The questions differ: here it is whether the PRODUCT authored
    the head; whether an approval covers it is still gate 6's LIVE forge
    approval read at the new head, so agent-resolved conflict content on a
    gated run needs a fresh approval before it re-enters.
- **Promote (`merge_queue_promote.go`).** `POST
  /v0/runs/{run_id}/merge-queue/promote` (`write:runs`,
  `requireRunAccount(memberWrite)`): 401 anonymous, 403
  `run_token_forbidden`, 403 `insufficient_scope`, 400 `validation_failed`
  (the strict `{"reason"}` body), then 503 `merge_queue_unconfigured` (no
  queue, no `mergequeue.Promoter`, or no run repository: without it
  `requireRunAccount` cannot check the run's account and falls through, so
  the verb fails closed), then the store's one transaction: 404
  `run_not_found`, 409 `merge_queue_not_queued` / `merge_queue_entry_live`
  (the live entry is never preempted) / `merge_queue_entry_yielded`
  (`details.next_step`), 500 `merge_queue_promote_failed` (rolled back;
  also `mergequeue.ErrPromoteNoRoom`, no order-key room behind a protected
  entry). On a speculative-train base (ADR-150 D4) a held position 1 that
  holds a train candidate or an unresolved landing reservation, the derived
  train's head, and any reserved entry are never displaced: the entry is
  ordered directly behind the last of them (`new_position` 2 behind a busy
  held position 1) and their order keys are never written.
  `merge_queue_promoted` is appended INSIDE the transaction; an entry already
  at its promote target (first, or directly behind the protected entries)
  answers `promoted: false` with no row. The MCP tool is
  `fishhawk_promote_merge_queue_entry`; a stage concurrency waiter's promote
  stays `fishhawk_promote_queued_stage`.
- **Watch promotion (`watch_promotion.go`, ADR-151 D2(c), [#6019](https://github.com/kuhlman-labs/fishhawk/issues/6019)).**
  A watch seat holding `promotion` runs an extra arm; every other caller is
  unchanged (no Guard, no new payload keys, no notice). Before the store: 401
  `watch_seat_invalid` (a watch subject with no resolved seat on the
  context) and 403 `watch_grant_not_held` (defense in depth behind the
  fence). The store's promote then runs INSIDE `WatchSeatRepo.WithLiveSeat`,
  ON its transaction (`PromoteRequest.Tx`, a savepoint; a seat retired first
  answers 401 `watch_seat_retired`, nothing recorded), so the order key, the
  act row and the seat lock commit or roll back together, with
  `PromoteRequest.Guard` (mergequeue README § "Promote guard"), which
  decides under the base lock on the complete passed set and reads only on
  the transaction it is handed, so one act holds ONE connection and never
  waits for a second while holding it. Refusals, each rolling
  the promotion back: 403 `watch_promotion_invalidates_pass` (a non-empty
  ADR-150 D4 invalidation set: the watch never cancels an in-flight pass;
  `details.invalidated_run_ids`); 403 `watch_promotion_past_human_promotion`
  for a passed entry carrying an order key whose LATEST `merge_queue_promoted`
  row for that `entry_id` is not an agent's (`details.basis`
  `non_agent_promotion`; human and system rows both stand; a newer row on
  that run whose payload cannot be read is the latest and is not passable,
  the same basis) or does not exist (`promotion_record_missing`, fail
  closed); 503
  `watch_promotion_unverifiable` when the chain read fails. 403s write their
  `watch_action_refused` row through `writeError`'s hook, the 401s and 503
  explicitly, so each refusal writes exactly one. A changed watch act's row
  adds `seat_id`, `seat_generation`, `passed` (entry ids) and `notice_runs`
  (the promoted run plus every passed run, deduplicated, never capped), and
  after commit `startWatchActNoticeDelivery` owes each a notice
  (`watch_act_notice.go`). A no-change watch promote writes no act and sends
  nothing. The act takes effect at the next admission only: the live entry
  is never preempted (`merge_queue_entry_live`). Tests:
  `watch_promotion_test.go` (P-series).
- **Visibility (`merge_queue_read.go`, `runs.go`, `gateview.go`).** ONE
  projection, `mergeQueueEjectionProjectionFor`, feeds the queue read's
  per-base `ejections[]` (`UnresolvedEjections(base, 10)`, newest first,
  account-scoped, unresolved only) and the top-level `merge_queue_ejection`
  block on `GET /v0/runs/{id}` and the gate view (present only while the
  run's newest queue row — `LatestForRun` — is ejected, so never beside an
  active entry). It takes from the row only `fixup_routed`, a `forge_reason`
  inside the closed code set and `forge_detail`, sanitised AGAIN on read;
  `next_step`, `remedy` and `reentry` (`operator_merge_run` |
  `automatic_after_delegated_fixup`) are derived. An absent or unreadable row
  degrades to the reason default (`next_step_basis: reason_default`,
  `fixup_routed` omitted) and never fails the read. Store-read posture: the
  queue read fails closed (500) on an `UnresolvedEjections` error like every
  other store read; the run read omits the block; the gate view omits it
  with a `merge_queue_ejection` `history_gaps` entry. The reads go through
  the OPTIONAL `mergequeue.EjectionReader` capability
  (`mergeQueueEjectionReader`), so a fake embedding only `mergequeue.Store`
  degrades to absent / empty instead of panicking. Queue-read entries and
  `merge_candidate_queue` carry `promoted` (order key set), always on the
  wire. Residual: without `base_ref` the queue read lists only bases with an
  ACTIVE entry or a standing operator merge window (a base with only a merge
  window is listed too, ADR-156), so a base whose line is empty and holds no
  window shows its ejections only to a `base_ref` read (the run read and gate
  view still show each run's own).
- **Tests.** Ejection: `merge_queue_eject_test.go`, `merge_queue_merge_test.go`
  (`TestMergeOnPass_ForgeRefusalEjectsExactlyOnce`, rows 4 and 5 per arm),
  `merge_candidate_queue_test.go`. Re-entry: `merge_queue_reentry_test.go`
  (one test per gate, the schedule and the live-stage skip;
  `TestReentry_ProductDescendantOfFixupReenters`,
  `TestReentry_HeadNotQualifyingNoReentry` and
  `TestReentry_ProductPushRowsUnreadableSkips` for the qualifying-head set,
  each refusal asserting no merge-intent lock was taken;
  `TestReentry_UnderLockRecheckNoReentry` for the in-lock re-read and
  re-derivation; `TestReentryQualifyingChain_Pure` for the walk) and the
  cross-layer `merge_queue_e2e_test.go`
  (`TestMergeQueueE2E_AcceptanceScenarioCommitAfterFixupReenters` drives the
  real acceptance scenario push recorder through to the HTTP queue read). Promote: `merge_queue_promote_test.go`
  (one per rung), `backend/internal/integration/mcp/merge_queue_promote_test.go`.
  Visibility: `merge_queue_read_test.go` (`TestMergeQueueRead_EjectionsUnresolvedNewestFirstSanitised`,
  `TestMergeQueueEjection_*`, `TestRunReadAndGateView_MergeQueueEjectionOnlyWhileNewestRowEjected`,
  `TestOpenAPIDocumentsMergeQueuePromote` / `...Ejection`) and
  `mcpserver`'s `TestMergeQueueEjection_WireShape` (real backend and store).

### Forge-confirmed push reports ([ADR-141](https://github.com/kuhlman-labs/fishhawk/issues/5053), [#4870](https://github.com/kuhlman-labs/fishhawk/issues/4870))

`refuseUnverifiedReportedHead` (`reported_head.go`) admits a `fixup_pushed`,
`conflict_resolution_pushed` or `acceptance_scenarios_pushed` report only when
the forge confirms it. It runs after the handler's replay dedup, so a replay
stays a 200 with one row, and before the row and every later effect. The
lineage ledger, merge-candidate verify, the approval-dismissal cause, the gate
view and the qualifying-head walk read those rows with no logic of their own
for a refused report: it has no row (`TestReportedHead_RefusedHeadReachesNoConsumer`,
`TestMergeQueueReentry_ForgedEdge_*`).

- **The check.** The reported head must EXACTLY equal the forge PR head or the
  tip of a branch the server derived. A merely reachable commit is refused, and
  `CompareCommits` is never read. The reported branch is not authority: the PR's
  ref or the run's derived branch is used, and an admitted row records it. The
  conflict and acceptance kinds also require the reported base to equal the
  head's FIRST parent (`GetCommit`). A fix-up's base stays outside the check. All
  forge reads share one 15s deadline.
- **Explicit residuals, never universal verification.** A server with no forge
  client and a run with a nil or zero installation, which includes every GitLab
  run, skip the forge check. Those reports are admitted with no forge read, except
  that a `conflict_resolution_pushed` report still needs its live trigger (below).
  Initial PR and child reports and fix-up base
  provenance are deferred ([#5050](https://github.com/kuhlman-labs/fishhawk/issues/5050),
  [#5051](https://github.com/kuhlman-labs/fishhawk/issues/5051)). The check hardens
  against commits the forge does not show at the PR head or branch tip and parents
  the head does not have. Forge state cannot show who wrote a commit, so gate 6
  eligibility still applies.
- **`503 reported_head_unverifiable` means confirmation is unknown.** A forge or
  required repository read failed, a dedup read failed (or a row became visible)
  on a putative mismatch, the trigger state a refusal needs was unreadable, or a
  `conflict_resolution_pushed` report's live-trigger or consumption read failed
  (cause `conflict_trigger_state`, #3806).
  Nothing is recorded and nothing transitions, so the runner re-posts the same
  signed bytes inside its request-local 45s budget
  ([runner README](../../../../runner/README.md#the-request-local-push-report-budget-adr-141--4870)).
  The operator cause is in the log line joined to the response's `error_ref`.
- **`409 conflict_resolution_not_live` means no authorized pass
  ([#3806](https://github.com/kuhlman-labs/fishhawk/issues/3806)).** After the forge
  check admits (or skips) a new `conflict_resolution_pushed` report,
  `refuseConflictResolutionWithoutLiveTrigger` requires an unconsumed, fully populated
  same-stage `stage_conflict_resolution_triggered` entry, newer than the stage's
  newest `stage_conflict_resolution_failed` and `conflict_resolution_pushed` rows.
  Without one: no row, no transition and no audit row, only a WARN naming the run,
  stage and bounded head. The handler's dedup still fails open on a read error, but
  that no longer implies admission: the guard reads the pushed category itself, so a
  consumed row refuses and an unreadable one answers 503. A genuine replay whose
  first response was lost AND whose dedup read then failed answers this 409; the row
  and settled stage already exist, and the runner stops after one 409.
- **`reported_head_mismatch` means the report disagreed with forge state.** It can
  be a benign head-movement race and is not proof of misconduct: a clean base merge
  (`advanceRunBranch` reads no stage state) can land between a runner's push and its
  report, and a stale successful read looks the same. It is not retried as an unknown
  read error. A running implement stage's fix-up or conflict report answers 200
  `outcome: failed`; an acceptance report, a non-implement stage or a settled stage
  answers 409 with no transition.
- **Category B and C.** An ACTIVE fix-up trigger (the newest
  `stage_fixup_triggered` row, with no `fixup_pushed`, `fixup_no_changes` or
  `stage_fixup_recovered` row after it and no confirmed supersession) selects B: the
  existing recovery restores the pre-pass gate and the pass stays consumed. No active
  trigger selects C: the stage stays failed unless another recovery fires, and `POST
  /v0/stages/{id}/retry` admits it (a failed category-B stage answers 422).
  `dispatch_reaper_failed` and an inert supersession marker spend nothing. Recovery
  order is unchanged: merge-candidate verify, then conflict resolution, then fix-up,
  so a live conflict trigger is consumed and restores from its own anchors whichever
  category was selected. These trigger reads precede every write. Recovery re-reads
  its trigger after the failure has committed, so a read failure in that small window
  leaves the stage failed in the selected category with no restoration; that is the
  posture of every failed report, and no 503 is possible by then.
- **Evidence is best-effort.** A confirmed mismatch logs one WARN and appends one
  `invariant_violation` row of kind `reported_head_mismatch` (see
  [comment surfaces](../../../../docs/issue-comment-surfaces.md)), then refreshes the
  status comment. The refusal never depends on them. A failed append logs a WARN
  naming the run, stage and both heads; the other fallbacks are the 409 details and
  the stage's failure reason. Reported and forge values reach these sinks only as
  bounded ids and branch names, with a fixed placeholder for anything else.

**Operator recovery costs (D5).** Availability is deliberately traded for provenance:
a commit can already be on the branch when its report is refused or exhausted.

| Report | Forge unavailable past the 45s budget | Confirmed mismatch |
|---|---|---|
| Fix-up | No row. The runner reports `failed` category C; recovery restores the review gate, reopens routed concerns and stamps `delivered_nothing`, which refunds the pass. | Active trigger: category B, same restoration, the pass stays consumed. None: category C, and a retry re-runs the agent on a branch still holding the unrecorded commit. |
| Conflict resolution | No row, no trace and no failed report. The stage stays `running` until the watchdog or `fishhawk_reap_stage` ([#5052](https://github.com/kuhlman-labs/fishhawk/issues/5052)). | 200 `failed`; a live conflict trigger is consumed and the pre-pass gate restored, as for any failed pass. |
| Acceptance scenarios | No row. The verdict stands and the retirement-drop report names `push_report_failed`. | 409, no transition. The verdict stands and the runner records the same drop. |

In every case the PR head can carry a commit no row attributes. A later fix-up's
lineage guard can flag it foreign (`TestReportedHead_RefusedPush_NoAutoVouch_ReadsForeignLater`),
merge-candidate and gate-view heads can disagree with the PR, and re-entry will not
qualify it. `fishhawk_vouch_commit` and `fishhawk_reset_run_branch` remain the operator's
choices and nothing runs them automatically: a vouched commit is still outside the
qualifying-head set, so that run falls back to `fishhawk_merge_run`. On a 200 refusal
the runner's logs still read as delivered, so read server state: the stage, its
`pull_request_failed` row and the evidence row. A forge outage therefore costs operator
time that a fail-open check would not; that is the trade ADR-141 selected.

### Withdraw intent (ADR-112 R3, [#4685](https://github.com/kuhlman-labs/fishhawk/issues/4685))

`merge_queue_withdraw.go`: `POST /v0/runs/{run_id}/merge-queue/withdraw`
takes a YIELDED entry's merge out of the queue. The store settles the entry
`dropped` with the store-owned reason `intent_withdrawn` (mergequeue README §
"Withdraw intent"); `merge_intent_at` is never cleared.

- **Ladder** (the promote's, every rung before any write): 401
  `authentication_required`; 403 `run_token_forbidden` (a run-bound token,
  even its own run); 403 `insufficient_scope` (no `write:runs`); 403
  `account_forbidden` from `requireRunAccount(memberWrite)`; 400
  `validation_failed` (a non-UUID `run_id`, or the strict `{"reason"}` body
  through the shared `parseReasonBody`); 503 `merge_queue_unconfigured` (no
  queue, no `mergequeue.IntentWithdrawer`, or no run repository). A delegated
  operator-agent token is admitted on purpose, as for the promote: the verb
  only exits the queue, and the inline merge it unblocks keeps every gate.
- **Lock.** The store call runs inside `WithMergeIntentLock` with merge_run's
  bounded acquire (`boundMergeLockAcquire`, `mergeRunLockAcquireTimeout`): a
  lock never taken is 503 `merge_lock_unavailable` with nothing written; a
  lapse after the call ran is a WARN and keeps the call's answer (the store
  transaction already committed or refused). Every `ClaimMergeDispatch`
  caller (the inline tail, the delegated arm, merge-on-pass) holds the same
  lock through `withRunMergeLock`, so the claim the store reads cannot land
  concurrently (`TestMergeQueueWithdraw_TakesMergeIntentLockBeforeClaimRead`).
- **Refusals** (the store's transaction, nothing written): 404
  `run_not_found`; 409 `merge_queue_not_queued` (never queued, settled, or
  already withdrawn); 409 `merge_queue_entry_live` (never withdrawn
  mid-pass); 409 `merge_queue_no_intent`; 409 `merge_queue_entry_not_yielded`
  (an unmarked entry is progressing to the queue's own merge; cancel the run
  to stop it); 409 `merge_dispatch_claimed` for ANY claim on the run, the
  claim untouched, with `details.claim_state` / `claim_path` /
  `claim_head_sha` read best-effort and `next_step` `operator_rearm`
  (`dispatch_failed`) or `fishhawk_get_merge_queue` (`dispatched`); 500
  `merge_queue_withdraw_failed` (rolled back).
- **Audit.** `merge_queue_intent_withdrawn` is appended INSIDE the
  transaction through `promoteAuditAppend` (an append failure rolls the
  withdrawal back): `{entry_id, run_id, repo, base_ref, anchored_head_sha,
  merge_intent_at, intent_sequence, yield_reason, yielded_at, reason,
  actor}`, actor_kind from the subject. No `yield_detail`: it is untrusted
  forge text, and without it the row carries only this run's ids
  (run-bound-readable under ADR-106). INTERNAL, not an issue-comment surface.
- **After a withdrawal** the queue owns nothing: `mergeQueueOwnsMerge` and the
  delegated arm read `ActiveForRun`, the merge-candidate gate's held arm reads
  only a held entry, and the re-entry sweep needs an ejected newest row. The
  next `POST /v0/runs/{id}/merge` runs the inline path (the fold, the gate,
  the dispatch claim); one the gate routes to the queue (`merge_base_behind`
  / `merge_candidate_unverified`) records intent on a FRESH entry. 200
  `{run_id, entry_id, repo, base_ref, withdrawn: true, settled_state,
  settle_reason, intent_sequence?, yield_reason, live_run_id?,
  audit_sequence}`; the MCP mirror must byte-match the tags. No pump: a
  yielded entry never held the line.
- **Tests.** `merge_queue_withdraw_test.go` (one per rung, refusal and lock
  arm, `TestMergeQueueWithdraw_UnblocksInlineMergeRun` over the mqe world,
  `TestOpenAPI_MergeQueueWithdrawDocumented`) and the store's
  `TestWithdrawIntent_*`.

### Merge-queue durability (ADR-093 D8)

E87.7 / [#4298](https://github.com/kuhlman-labs/fishhawk/issues/4298),
delivery PARTIAL. A live head-of-line entry records its LAST RECORDED step in
the free-text `phase` column (no migration): `admitted` → `advancing`
(stamped right before the behind-probe) → `verifying` → `passed` /
`unverified` → `merging` (in-lock, before the D1 claim) → `settling` (after
the forge accepts). The phase is NOT a liveness signal. After a restart the
pump resumes each live entry from its step; the boot pump
(`resumeMergeCandidateQueues`, called by `runMergeCandidateQueuePump` instead
of its first plain pump) runs that resume first. Code:
`merge_queue_resume.go` (merging/settling, boot pass, registries),
`merge_queue_resume_verifying.go` (verifying/unverified, the shared
`merge_queue_resumed` writer), `merge_candidate_queue.go` (routing, the R7
gate). Store half: `backend/internal/mergequeue/README.md` (`Resumer`,
`AdmitNextReclaiming`, § "Crash-left claims").

| Step after a restart | Resume |
|---|---|
| `admitted` / `advancing`, admitted before the boot instant | re-claimed by the boot pump's first admission (`AdmitNextReclaiming`, epoch +1, a `merge_queue_resumed` `reclaim` row written INSIDE the queue transaction — a failed append re-claims nothing), then the admission re-runs; the behind-probe and advance are idempotent |
| `admitted` / `advancing`, stale | the 10-minute `AdmissionStaleAfter` re-claim (now covering `advancing`), same re-run |
| `verifying` / `unverified` | `mergeQueueResumeVerifying`: reads verdict ROWS at the anchored head (never the derived `not_required`): passed → `apply_verdict` (the lost hook); failed → `eject` `verify_failed` with `fixup_routed=false`, next_step `fishhawk_fixup_stage` (fail closed, R8b); a live trigger → hold, no row; newest `not_executed` carrying `merge_window_id` → `return_to_place` (ADR-156 X2, #5753); otherwise newest `not_executed` → `record_unverified`, then `redispatch_pass` AT MOST ONCE (never while a merge window stands: the decision holds and writes no row) (intent, reason `runner_failed:`, exactly one such verdict at the head, or a `not_started` one with at most one such verdict; no later stage at work, R7 gate clear, implement stage succeeded/awaiting_approval, PR head = anchor); otherwise hold for `fishhawk_rebase_run_branch` as ADR-092 does |
| `passed` | ordinary merge-on-pass (§ "Merge-on-pass") |
| `merging` / `settling`, THIS process mid-merge | skipped (`mergeInFlight.has`) |
| `merging` / `settling`, PR merged at the QUEUE claim's head | `settle_merged` row (`merge_actor_verified:false`, C6b), the deduped `merge_dispatch_settled` `reconciled_merged` (`appendReconciledMergedOnce`) for a `dispatch_failed` claim — a row already on the chain is success, not a hold (#4617) — then the merged tail with `Resume=true` (`merge_queue_merged` only when no row names the entry; a failed dedup read or append holds `resume_unrecorded`). A DECLARED approval gate with no `merge_queue_authorized` row (path `queue`, claim head) holds `authorization_unrecorded` (C6a) |
| `merging` / `settling`, PR merged, no claim or another path's claim | `settle_pr_merged`, settled merged `pr_merged`, claim untouched. An inline or delegated claim at head `unresolved` counts as another path's claim at the merged head (`mergeDispatchClaimNamesHead`, #4617). Asymmetry: this resume writes NO `reconciled_merged` row and leaves an unresolved `dispatch_failed` non-queue claim unchanged; that claim heals on the next inline `merge_run` (`claimInlineMergeDispatch`'s deduped `reconciled_merged`), whereas merge-on-pass appends the deduped row |
| PR merged at a head the claim does not name | hold `merged_claim_head_mismatch` |
| `merging`, PR OPEN and unmerged, QUEUE claim still `dispatched` and crash-left (C2) | ADR-109 Amendment A2 ([#4862](https://github.com/kuhlman-labs/fishhawk/issues/4862)): one `merge_queue_resumed` {`redecide`, `orphaned_claim_open`, next_step `passed`, claim fields} row, then the resume RELEASES the claim through merge-on-pass's own release body (`mergeOnPassReleaseOrphanedClaim`: a strict `merge_dispatch_settled` {`released`, `released_orphaned_claim`} row, then the run's base occupancy marked uncertain (§ "Base occupancy": a mark failure holds `orphaned_claim_release_failed` with the claim standing), then the exact-claim CAS DELETE), then back to `passed` at the epoch, then `redecide`: ordinary merge-on-pass decides with NO claim standing, so the claim never reaches the ADR-112 fold (an unapproved fold waits and yields like any other entry). Failures, each in phase `merging`: the redecide or settled row's append holds `resume_unrecorded` (nothing changed); the DELETE failing holds `orphaned_claim_release_failed` after the row (the claim's state unknown; the next resume re-judges it, releasing again or taking the no-claim arm); the helper's re-judgement unable to re-confirm the age (a clock read failing the second time) holds `merge_dispatch_in_progress` after the redecide row; the phase write failing holds `entry_changed` with the claim already released (the next resume takes the no-claim arm). A failing release writes ONE `redecide` row per pump tick, plus one `released_orphaned_claim` row per tick when the row landed and the DELETE failed |
| `merging`, PR UNREADABLE (indeterminate), QUEUE claim still `dispatched` and crash-left (C2) | strict `merge_dispatch_settled` {`dispatch_failed`, `orphaned_by_restart`}, then the EXISTING `MarkMergeDispatchFailed(orphaned_by_restart)` (C3), then a hold row {`merge_dispatch_uncertain`, next_step `operator_rearm`, remedy}: confirm on the forge nothing merged, DELETE the `dispatch_failed` claim (mergequeue README operator re-arm); the queue-path re-arm needs NO `fishhawk_merge_run` re-invocation, the next pump re-decides from scratch (C8a). PR closed: the same transition, then `drop_pr_closed` |
| the same claim younger than the crash-left age | hold `merge_dispatch_in_progress`, nothing written; a later tick re-decides |
| `settling`, PR open (queue claim `dispatched`) or unreadable | hold `settling_unconfirmed`, no ledger write (an unreadable PR never orphans a settling claim: the step recorded that the forge accepted); depends on the forge converging: once it shows the PR merged, `fishhawk_reconcile_merge` or `fishhawk_record_merge_observation` (or the next pump) settles it; otherwise the forge must converge (C8b) |
| an inline/delegated claim, a GitLab claim, or a non-orphaned `dispatch_failed` claim | hold `merge_already_dispatched`, no ledger write (C1: only a `queue`-path claim is ever reconciled) |
| `merging`, no claim | `redecide`: back to `passed` at the epoch, ordinary merge-on-pass decides from scratch with the fold and veto in-lock; no dispatch was ever handed to the forge, so this is not a retry |

- **Resume-branch settles stay `SettleAt`
  ([#5154](https://github.com/kuhlman-labs/fishhawk/issues/5154)).** The
  pump applies a resume's `settle` outcome outside the lock with the
  phase-agnostic `SettleAt`, because the entry it decided for is `merging` /
  `settling`. The run-gone drop (decided BEFORE the lock) is sticky: a
  deleted run row cannot return under the same id. `pr_merged` is sticky.
  `pr_closed` is NOT sticky (a PR can be reopened): if the PR reopens and
  another process resumes the still-merging entry, finds no claim, returns
  it to `passed`, then stamps `merging` and claims at the same epoch, the
  stale `pr_closed` drop lands on the claimed entry. The window needs a
  reopen inside one decision-to-apply interval; it is a narrow accepted
  residual (a phase guard cannot tell a re-stamped `merging` apart; it
  needs an in-lock settle or a claim-aware CAS).
- **ADR-109 governs the ledger.** The resume dispatches NO merge: it makes
  ONE forge re-read (`merged := pr.Merged // ADR-093 D8: the resume re-read`)
  under the run's merge-intent lock. It makes exactly two ledger writes, both
  on a crash-left QUEUE claim still `dispatched` (Amendment A2 point 4): the
  existing `MarkMergeDispatchFailed(orphaned_by_restart)` on the closed or
  indeterminate arm, and the release of an open-PR orphan on the
  `orphaned_claim_open` arm, through the same body (and the same
  `released_orphaned_claim` row) as merge-on-pass step 8. No schema change
  and no new audit category. A resume whose merge-intent lock lapses after
  its judgement ran logs one WARN and keeps its outcome (its writes stand).
- **Step-8 orphan release, the backstop (ADR-109 A1, #4711,
  `mergeOnPassReleaseOrphanedClaim`).** Since A2 the resume releases a
  merging entry's orphan before the fold, so step 8 acts only on (a) an
  orphan stranded on a non-merging entry before A2 (a passed, held or
  yielded entry still carrying an aged `dispatched` queue claim) and (b)
  step 1's in-lock acceptance of a merging entry after a stale pre-lock
  read. In `mergeOnPassLocked` step 8, when
  `ClaimMergeDispatch` answers claimed=false, AFTER steps 1-7 of THE SAME
  decision re-read the entry and an open, unmerged PR and re-ran the head,
  base, ADR-112 fold, R4 `merge_queue_authorized` row and verdict under the
  lock. Guards, all required: the existing claim's path is `queue` (inline,
  delegated and GitLab claims are never touched), its state is `dispatched`
  (a `dispatch_failed` claim, `orphaned_by_restart` included, keeps the
  operator-only re-arm), and it is crash-left on the database clock (the C2
  age; a zero `claimed_at` fails closed). Order: a strict
  `merge_dispatch_settled` {`released`, `released_orphaned_claim`} row
  FIRST (record before action), then `ReleaseMergeDispatch` (the exact-claim
  CAS DELETE on `state = 'dispatched'`); at step 8 either failing holds
  `orphaned_claim_release_failed` (not transient: no approval-wait
  ExpiryYield; the resume holds `resume_unrecorded` for the append instead,
  through the helper's `unrecordedReason` parameter). On a release the decision claims
  ONCE more (an error holds `transient`; a lost race holds
  `merge_already_dispatched`) and makes the ordinary step-9 pinned merge, so
  a restart costs at most one extra pinned merge call. This backstop release
  is CONDITIONAL on that decision's fold approving: an unapproved fold
  returns `await_approval` at step 6b, before step 8, so for a pre-A2 orphan
  the PR still needs a qualifying approval and the claim holds the head until
  it arrives or the operator acts; `mergeOnPassPreYieldRefusal` still
  refuses to yield a claimed entry (ADR-109: a claimed dispatch is held,
  never yielded). Transition: an orphan already stranded on a non-merging
  entry when A2 deploys keeps this conditional path. Residual: a late PUT
  from the crashed process after the resume's release merges the PR; the
  next pump settles it merged `pr_merged` with no PUT of its own (the merged
  reconcile finds no claim). Visibility: `dispatch_claim.orphan` on the merge-queue read and
  `merge_candidate_queue.dispatch_claim_orphan` on the run read label
  `orphaned` / `orphaned_by_restart`; a released claim is deleted, so its
  record is the audit row.
- **Crash-left age (C2).** `mergeQueueCrashLeftClaimAge` =
  `mergequeue.IntentFnTimeout` (the ADR-108 merge-intent lock fn deadline,
  90s) + `mergeOnPassMergeCallTimeout` (the pinned merge call, 30s) +
  `mergeQueueCrashLeftClaimMargin` (30s) = 150s. Judged on the DATABASE
  clock (`Resumer.DatabaseNow` against `claimed_at`), never Go
  `time.Now()`, and only while HOLDING the merge-intent lock; there is no
  boot-time cutoff. An unreadable clock holds.
- **R2 note (binds any follow-up).** Any later automatic retry of a
  crash-left merge MUST re-run the ADR-112 forge-approval fold and veto
  in-lock, failing closed, before calling the forge. A2's open-PR release
  does: the resume only releases the claim and dispatches no merge PUT, and
  the next merge is ordinary merge-on-pass, whose fold and veto run in-lock
  before its claim (step 8's backstop release likewise sits after the
  fold); the retry-once and the moved head/base release are not
  implemented.
- **`merge_queue_resumed` (INTERNAL audit category).** Payload `{entry_id,
  base_ref, step, action, reason?, head_sha, admission_epoch, next_step?,
  remedy?, claim_state?, claim_path?, claim_head_sha?}`; every id is the
  run's own (run-bound-readable under ADR-106 once its registry flag lands,
  E89). Actions, closed: `reclaim`, `apply_verdict`, `eject`,
  `record_unverified`, `redispatch_pass`, `return_to_place` (ADR-156 X2,
  #5753: a not_executed verdict carrying `merge_window_id` on a verifying
  entry; the crash-split window refusal is finished: its FailStage C and
  stage restore are completed, then the entry returns to held at its
  original place), `settle_merged`, `settle_pr_merged`,
  `drop_pr_closed`, `redecide`, `hold`. Every row is
  appended BEFORE its action and fails closed (held `resume_unrecorded`,
  nothing changed, R8d). Only `hold` rows are deduped (same entry, step,
  action, reason as the run's newest row), so a held entry re-decided every
  tick writes one row; a state-changing action always appends its own (C7).
- **Verdict hook guard (C4).** `mergeCandidateQueueOnVerdict` and the
  transfer re-anchor (`rebase_branch.go`, R8g) leave a `merging`/`settling`
  entry's phase alone: a late or duplicate verdict never resets,
  unverifies or ejects an entry whose queue claim may still be dispatched.
- **R7 stage-live gate.** A RE-CLAIMED admission (boot instant or stale) and
  the verifying re-dispatch never advance or start work while a stage of the
  run is `dispatched`/`running` or the implement stage carries a live
  merge-candidate trigger (`mergeQueueRunStageLive`; a read error counts as
  live). A gate-held admission stays live at its new epoch with no write and
  is recorded in the process-local `mergeQueueGateHolds`; the next periodic
  pump tick re-checks the gate for exactly that entry (C5), so the base
  waits one tick, not `AdmissionStaleAfter`. Stricter than ADR-115 D4 (it
  counts the queue's own pass); fresh admissions are unchanged.
- **Boot instant (R8a).** `runServe` captures `Config.MergeQueueBootAt` with
  `captureMergeQueueBootAt` (`backend/cmd/fishhawkd/serve.go`,
  `Resumer.DatabaseNow`) right before `newServer`, i.e. before every
  goroutine that can admit; zero (no `Resumer`, a read error) turns the boot
  re-claim off and leaves the stale re-claim. Multi-replica residual: a
  sibling replica's admission made before this replica's boot instant is
  re-claimed; the epoch CAS no-ops the sibling's later writes and its side
  effects are idempotent.
- **ADR-112 A1.4 sweep times reset BY DESIGN.** A restart resets every
  ADR-112 A2.1 re-probe service mark (every yielded row becomes never
  serviced, judged over (0, age], so each is due once) and the re-entry
  sweep's previous-sweep time (its window becomes (0, age]); the boot
  re-claim never touches `yield_reason`, `yielded_at` or
  `approval_wait_started_at` (R6).
- **Restart blocker.** A merge THIS process has in flight is `merge_in_flight`
  on `GET /v0/restart-blockers`; a merging entry a PRIOR process left is not
  (§ "Restart blockers").

### Base occupancy (ADR-152 D1-D3, [#4832](https://github.com/kuhlman-labs/fishhawk/issues/4832))

`merge_base_occupancy.go` is the server half of ADR-152's base ownership; the
store half (the `merge_base_occupancies` table, the base-bound claim, the
admission occupancy gate and the one transactional ending) is
`backend/internal/mergequeue/README.md` § "Base ownership". Delivery is
partial: the delegated `may_merge` arm and the orchestrator `auto_merge`
stage keep their base-less behaviour until #5737.

- **Lifecycle.** Every base-bound claim occupies its base in the claim's own
  transaction. While the occupancy stands, admission admits nothing on that
  base except the occupant's own non-yielded held entry, ahead of the line
  (a train reorder recorded as `promoted` only when another unmarked held
  entry is actually ahead of it; an entry already first is a plain
  admission and invalidates no candidate). It is not admitted while another
  run's entry is live, and a protected position 1 is never displaced: the
  occupant's entry is placed directly behind it and the base waits. A yielded
  occupant entry rejoins only through the ADR-112 re-probe clear (ADR-152
  Amendment A2 item 1). The admission pump logs the
  base and its occupants when admission answers `Occupied`. An uncertain
  dispatch (`dispatch_failed`, or an orphan release) marks the occupancy
  uncertain. An uncertain occupancy never moves and a typed release cannot
  end it, so the base stays occupied after the run is cancelled or its entry
  dropped, until the PR is observed merged or closed.
- **Queue claim (Q1).** Merge-on-pass claims through
  `mergeQueueDispatchLedger.ClaimMergeDispatchAt` (a `mergeDispatchBaseLedger`
  capability assertion on `req.Ledger`, at the first claim and at the
  post-orphan re-claim): path `queue`, the entry's base, `QueueEntry` = the
  entry's id at its admission epoch. Under the same base lock, the store
  claims only while that entry is still the base's live entry.
  `ErrClaimEntryNotLive` holds `entry_changed`, writes nothing and never
  calls the forge. `ErrOccupancyBaseMismatch` (the run's own UNCERTAIN
  occupancy stands on another base) holds the distinct, non-transient
  `occupancy_uncertain` reason naming the occupied base; it repeats each pump
  until the run's PR is observed merged or closed. A ledger without the
  capability (test fakes) keeps the legacy base-less claim.
- **The single ender.** Every ending goes through `endMergeBaseOccupancy`:
  `context.WithoutCancel` bounded by `mergeDispatchRecordTimeout`, the store's
  `EndMergeBaseOccupancy` with `recordMergeBaseOccupancyEndedTx` as its
  in-transaction `Record` (an ended row only when the occupancy was paged
  overdue). A failure logs at ERROR and the occupancy keeps standing. An
  ended occupancy pumps its base detached, starting from `pglock.Detach`: a
  caller inside a merge-intent lock fn (the inline typed release) passes a
  context carrying the lock's nesting marker, which `WithoutCancel` alone
  keeps. Callers already inside a pump of
  the base (merge-on-pass, the self-heal and the sweep) use
  `endMergeBaseOccupancyInPump`, which skips the detached pump so that a
  second pump does not race the one that is running.
- **Endings.** The following paths end an occupancy:
  - Merge-on-pass, in-lock, `pr_merged`: the merged tail
    (`mergeOnPassMerged`) and a reconciled merged PR
    (`mergeOnPassReconcileMerged`).
  - The PR-resolution webhook, `pr_merged` or `pr_closed`, before the queue
    hand-off.
  - The pump self-heal, `pr_merged` or `pr_closed`.
  - The typed release, `released`, with `onlyIfCertain`: after a successful
    `ReleaseMergeDispatch` in `settleMergeDispatchClaim`. Only a first
    dispatch's occupancy ends this way.
- **Orphan release (Q2).** `mergeOnPassReleaseOrphanedClaim` marks the
  occupancy uncertain after its strict settled row and BEFORE the release. A
  mark failure holds `orphaned_claim_release_failed` with the claim standing.
  It never calls the ender.
- **Self-heal and crash-left inline sweep (P1, P2).**
  `healMergeBaseOccupancies` runs at boot (`resumeMergeCandidateQueues`) and
  on every `PumpMergeCandidateQueues` tick, before the bases are pumped: the
  sweep FIRST, then the self-heal. It makes at most ONE forge PR read per
  occupying run per tick, shared between them, and every read is taken
  inside that run's merge-intent lock (the sweep's or the self-heal's), so a
  read reused later in the tick was never taken while a handler of that run
  was mid-dispatch.
  - The self-heal walks `OccupiedBases`, because an occupied base may have no
    active entry. For each occupancy it takes the run's merge-intent lock
    with the same bounded acquire, so an in-flight inline or queue dispatch
    finishes first, then reads the PR (or reuses the sweep's read). It ends
    the occupancy on a merged or closed PR and keeps it on an open PR. A PR
    closed and reopened during a dispatch is judged on what it reads after
    the dispatch. A lock timeout or a PR read error keeps it and logs a WARN
    naming the run, repository and base.
  - The sweep judges ONLY an inline claim still `dispatched` that has a
    standing occupancy. A claim with no occupancy is never touched: this
    includes a successfully merged inline claim and every pre-migration
    shape.
  - The sweep judges age on the database clock BEFORE the lock
    (`mergeQueueClaimCrashLeft`). It takes the run's merge-intent lock with a
    bounded acquire (`mergeBaseSweepLockAcquireBound`), re-reads the claim
    (it must be the same `dispatched` inline claim), and reads the PR under
    the lock: this is the tick's first read of that run, which the self-heal
    then reuses.
  - A merged or closed PR ends the occupancy (source `crash_sweep`) and
    records nothing else. Otherwise, only while the listed occupancy still
    stands unchanged (the webhook ends an occupancy without the lock and
    leaves the claim `dispatched`; P1 then forbids touching it), the sweep
    appends the strict `merge_dispatch_settled` {`dispatch_failed`,
    `orphaned_by_restart`} row FIRST, then `MarkMergeDispatchFailed`, which
    marks the occupancy uncertain. The residual window between that re-check
    and the mark is the forge's own: a PR that merges after the read is
    reconciled like any uncertain dispatch.
  - A young claim, an unreadable clock, a lock timeout, a PR read error, an
    ended occupancy or an append failure changes nothing.
- **Remedy.** The operator re-arms the claim (mergequeue README §
  "Merge-dispatch ledger") and re-invokes `fishhawk_merge_run`, or merges or
  closes the PR. An occupancy past the ADR-112 approval wait pages the
  operator (`stall_watch_merge_base.go`). The page needs
  `--enable-stall-watch`, which is off by default in fishhawkd.
- **D3 (level head, depth 1).** The existing admission arm is pinned: an
  entry that reaches the head still level, with a passed verdict for its
  exact head, is admitted `passed` with `merge_queue_verified` source
  `already_passed`. It starts no pass, and merge-on-pass merges it. Above
  depth 1, ADR-150 D5 governs.

### Operator merge window (ADR-156, E115.18 / [#5753](https://github.com/kuhlman-labs/fishhawk/issues/5753))

An operator merge window schedules an outside merge of ONE run-less pull
request between line turns on a base. The record is the store's
(`mergequeue/store_window.go`, migration 0127; `mergequeue/README.md`
§ "Operator merge window"); the server half is `merge_window.go` (barrier
wiring, lifecycle tick, audit writers) and `merge_window_handlers.go` (the
REST verbs). Delivery is PARTIAL; the remaining lines are listed at the end.

- **Verbs.** `POST /v0/repos/{owner}/{name}/merge-windows` opens
  (`{base_ref, pr_number, wait_bound_seconds?, open_bound_seconds?,
  reason?}`, 201 with the window and the take-effect blockers the immediate
  try saw) and `POST /v0/repos/{owner}/{name}/merge-windows/{window_id}/release`
  releases (`{reason?}`, 200 `{released, window}`; `released:false` when the
  window had already closed). Rungs, all before any write: 401
  anonymous; 403 `run_token_forbidden`; 403 `insufficient_scope` without
  `write:runs` (merge_run's run-queue authority; a delegated operator-agent
  token holds it and is admitted); the cookie member-write role bound
  (`enforceAccount(memberWrite, &run.Run{})`, the `watchMemberWrite`
  pattern, approval condition C5: a session with no resolved account is 403
  `account_unresolved`); 403 `repo_forbidden`; 400 `validation_failed`
  (bounds 60..86400 s; `reason` at most 256 bytes on one line with no
  control characters, stored as audit data only, C10); 503
  `merge_queue_unconfigured` when no window-capable queue store is wired. A
  watch seat is refused 403 `watch_route_forbidden`: neither route is on
  the watch-seat allow-list. Open then reads the named PR through the GitHub
  App: 409 `merge_window_pr_not_open` (merged or closed), 409
  `merge_window_pr_base_mismatch`, 503 `merge_window_forge_unavailable` (the
  detail sanitised by `sanitizeForgeReadDetail`), 503
  `merge_window_forge_unsupported` with no GitHub client; then the store: 409
  `merge_window_exists`, 409 `merge_window_pr_has_run`. Release of an id
  outside the caller's account and repository is 404 `merge_window_not_found`.
- **Release trust decision (W10, deliberate).** Any operator holding
  `write:runs` on the repository, operator-agent tokens included, may
  release ANY window on any base, not only its opener: release only resumes
  the line, and whoever is on watch must be able to release a stuck window.
- **Bounds (X4, X7).** `--merge-window-wait-bound` (default 30m) and
  `--merge-window-open-bound` (default 15m), or the per-request override.
  Every pump tick and the boot pass evaluate both from stored database
  timestamps BEFORE, and independent of, the forge read: the wait bound
  records `merge_window_wait_overdue` once and the window keeps waiting; the
  open bound closes an in-effect window `open_bound_expired` once.
- **Barrier and pass start.** A standing window (waiting or in effect) bars
  admission, candidate creation, a late candidate result (invalidated
  `operator_window`) and every non-fan_in pass-start trigger append. The pass
  start appends the trigger and stamps the entry verifying in ONE store
  transaction (W2; C2: from any non-terminal pre-pass phase, `passed`
  included). The host-dispatch slot grant is checked before the CAS and
  re-checked under the base lock after it (X1), and the idempotent
  dispatched arm runs the same check before it answers 200 (C1). A refused
  grant settles the trigger `not_executed` with `merge_window_id`, which
  returns the entry to held at its ORIGINAL place; the next admission after
  close re-admits it first. Accepted consequence (C1): a pre-open pass whose
  runner never started is returned to its place, not run. Incomplete-refusal
  recovery: the settle records the verdict BEFORE FailStage C and the
  restore, so when those are interrupted (an error or a crash) the stage's
  newest verdict, a window refusal with no later trigger or re-open, is the
  evidence: the pre-check, the post-CAS re-check and the dispatched arm
  complete the undo idempotently (FailStage C unless failed, the restore,
  then the return to place) and answer the same 409 whether or not the
  window still stands, the restart resume's `return_to_place` completes the
  same undo for a verifying entry, and the first admission after close
  completes the stage half for an entry the W1 return already held, so the
  pass starts only from a new admission at the restored gate. The evidence,
  not the stage's `failure_reason`, decides: a stage another writer failed
  after the verdict (the dispatched-stale reap of a stage whose spawn the
  409 stopped) is restored to the trigger's `prior_state` too, so the held
  entry is re-admitted first rather than ejected `pass_not_startable`.
- **Return-to-place revision (C8).** The return reuses the un-admit
  transition: it does not change `train_revision` or the live candidates
  (store test `store_window_barrier_test.go`).
- **Take effect.** The window takes effect once no running pass (including
  any live entry's unsettled non-fan_in merge-candidate trigger, C2), landing
  head, green position-1 prefix, unresolved reservation or outstanding
  dispatch remains. While in effect it is an ADR-152 D2 occupancy (an
  inline merge of a level run with no entry is queued 202 `base_owned`, its
  message naming the window, with no verdict, claim or occupancy written),
  and merge-on-pass holds at its TOP, before any gate wait, authorization,
  verdict, merging phase or yield (X6). Close: the named PR observed merged
  (`merge_commit_sha` recorded) or closed, release, or the open bound; every
  close pumps the base so admission resumes onto the current tip.
- **Fail closed, no degraded mode (C3).** A queue store that keeps windows
  but whose audit repository is not the postgres repository on the same pool
  is a boot refusal: fishhawkd does not start. Fakes that keep no windows
  are unaffected.
- **Audit.** `merge_window_opened`, `merge_window_in_effect`,
  `merge_window_wait_overdue` and `merge_window_closed` are run-less
  global-chain rows, withheld from run-bound and watch-seat readers by the
  INTERIM `withholdScopeOverlapFromRunBound` entry in `reads.go`, to be
  absorbed by ADR-106's registry flag (X8d). A revert KEEPS those four
  deny-list entries and their `audit/categories.go` registrations: rows
  written while the feature was live outlive the revert (C4).
- **Queue read.** `GET /v0/repos/{owner}/{name}/merge-queue` carries a
  per-base `merge_window` block (window id, PR, state, opened/effective
  times, age, wait page, opener, last forge read error) and lists a base
  with a standing window and no entry. `last_forge_error` is sanitised when
  stored AND again on this egress (X8a). An in-effect window is also the
  base's `merge_window` occupancy in `occupancies[]` (§ "External advances
  (ADR-152 D4)").
- **Accepted residuals.**
  - Long wait (X8c): a window that never takes effect ends only by release
    or by the named PR's merge or close; the wait bound records overdue
    once. Until page delivery lands, the queue read is how it is seen.
  - PR-has-run is checked at open only (X8e): a run that later adopts the
    named PR is not re-checked while the window stands.
  - Over MCP the window is opened and released with `fishhawk_merge_window`
    and read through `fishhawk_get_merge_queue`'s `merge_window` block
    ([#5886](https://github.com/kuhlman-labs/fishhawk/issues/5886)).
  - `auto_merge` and the delegated `may_merge` arm can still arm during an
    in-effect window until [#5737](https://github.com/kuhlman-labs/fishhawk/issues/5737).
  - Merge intent is stamped without the base lock, so a take-effect racing
    an intent stamp can reach merge-on-pass's authorization and verdict
    writes; the step-3 claim refusal still stops the forge merge (X6).
- **Remaining scope.** The arming assertion (#5737); ADR-151 D5 all-stop
  lines; run-less page delivery. The MCP verbs and queue-read mirror are
  delivered (`fishhawk_merge_window`, `fishhawk_get_merge_queue`, #5886).
  The ADR-152 D4 external-advance record with the window id is delivered
  (#5721, § "External advances (ADR-152 D4)").

### External advances (ADR-152 D4)

[#5721](https://github.com/kuhlman-labs/fishhawk/issues/5721), ADR-152 D4
as amended by ADR-156 D5. Merges outside Fishhawk stay unblocked (ADR-093
D5) but are recorded: one `merge_queue_external_advances` row (migration
0132; store contract: [mergequeue README § "External advances"](../../mergequeue/README.md))
plus one run-less `merge_queue_external_advance` global-chain row per base
advance that was not a queue landing. The push observer, its attribution and
its drop paths are [merge.md § "External advances"](merge.md); this section
is the window rules and the queue-read surface.

- **In scope.** A base advance is observed from the GitHub `push` webhook.
  It is recorded on a base the queue owns (a live or held entry, yielded
  included, or an unresolved landing reservation), and on a base carrying an
  operator merge window IN EFFECT (ADR-156 D1/D5: the window is an ADR-152
  D2 occupancy from take-effect), even when the queue does not own it. A
  just-closed in-effect window whose `merge_commit_sha` is the observed tip
  counts too. A queue landing (a queue claim still `dispatched` naming the
  merged head) writes nothing.
- **Window rules (ADR-156 D5).** The window's OWN named pull request is
  recorded with `window_id`. An unnamed pull request merged during an
  in-effect window is a plain D4 record with no `window_id` (ADR-156 Risks).
  A merge while the window still WAITS is an ordinary outside merge: recorded
  only when the queue owns the base, without `window_id`. A window id never
  sets the attribution; the window names a run-less PR, so its own merge is
  normally `external/merged_by`, or `unknown` when the evidence is
  unreadable.
- **Attribution.** `fishhawk` (a Fishhawk dispatch or settlement exists for
  the pull request in the base's account, including a late landing after a
  release, ADR-109 A2), `external` (no Fishhawk evidence; the forge names the
  actor), or `unknown` (the evidence is missing or unreadable; never
  `external`). `attribution_basis` names the evidence (closed vocabulary,
  merge.md). Dedup is `(account, repository, base, observed tip)`, restart
  proof.
- **Queue read.** Each base block carries:
  - `occupancies[]` (`mergeQueueOccupanciesFor`). Each standing dispatch
    occupancy from `OccupanciesForBase`, oldest first: `{kind: dispatch,
    run_id, path, head_sha, pr_number?, pull_request_url?,
    pull_request_unavailable?, occupied_since, age_seconds (database
    clock), uncertain_at?}`. The PR comes from a best-effort run read
    (`mergeQueueOccupancyPR`): `run_read_failed` when the read fails or no
    run repository is wired, `pull_request_unresolvable` when the run names
    no PR. The base's in-effect window follows as `{kind: merge_window,
    window_id, pr_number, pull_request_url, occupied_since (take-effect),
    age_seconds}`, from the same window read as the `merge_window` block. A
    waiting window is no occupancy. A window takes effect only once no
    dispatch is outstanding (ADR-156 D5), so it is listed last without a
    sort.
  - `external_advances[]` (`mergeQueueExternalAdvancesFor`).
    `ExternalAdvancesForBase(base, 10)`, newest first, account-scoped:
    `{id, observed_tip_sha, prior_tip_sha?, pr_number?, pull_request_url?,
    pushed_commit_sha?, actor?, attribution, attribution_basis,
    attributed_run_id?, window_id?, prescan_read_failed?, delivery_id?,
    observed_at}`. `actor` is forge-derived and passes through
    `sanitizeForgeReadDetail` again on this egress (control characters
    dropped, cut at the first line break, tokens redacted), on top of the
    observer's ingress pass.
  - Without `base_ref`, an occupied base with neither an entry nor a window
    is listed (§ "Merge queue read", Account scope).
- **Pre-scan read residual (approval condition K6).** The observer reads
  ownership and in-effect windows before any forge call, each under its own
  2 s deadline (a slow first read cannot starve the second; a degraded
  store delays the 202 by at most 4 s). When ONE read
  fails and the other establishes the base, the base is
  attributed normally from the readable evidence and the record carries
  `prescan_read_failed` (`ownership` or `merge_windows`), an evidence field
  rather than an attribution. A record whose window read failed has no
  `window_id`, and `prescan_read_failed: merge_windows` says why, so the
  read cannot tell a window's own PR from an unnamed one there. When both
  reads fail, or one fails and the other finds nothing, no base is known:
  the WARN is the only trace and nothing is recorded. A store outage logs
  one WARN per failed read per push.
- **Other residuals.** A push delivery that never arrives (GitHub does not
  redeliver on its own) and a saturated-observer skip (a WARN; pump-side
  reconciliation is an operator follow-up) leave no record. Ownership and
  windows are judged at observation time, so an unnamed merge during a
  window that closes before the push is processed is not recorded on an
  unowned base. A PR-less advance (a direct push, or a rebase merge or
  custom squash title whose commit->PR association lags) is `external` only
  when no Fishhawk dispatch claim stands on the base within the 1 h
  association-lag look-back; otherwise it is
  `unknown/pr_association_missing`. So a direct push within that hour reads
  `unknown`, and a lagging Fishhawk landing observed more than an hour after
  its claim (a late manual redelivery) with no standing occupancy still
  reads `external`. The MCP `fishhawk_get_merge_queue` mirror does not yet
  pass the two arrays through.
- **Tests.** `merge_queue_read_test.go`:
  `TestMergeQueueRead_OccupanciesWithRunPRAndAge` (run, PR, path, head, age,
  uncertain; a waiting window is no occupancy, an in-effect one is),
  `_OccupancyPullRequestDegrades`, `_ListsOccupiedBaseWithoutEntry`
  (the K1 union, account- and repository-filtered),
  `_ExternalAdvancesNewestFirstAccountScoped`,
  `_ExternalAdvanceActorResanitised`, `_OccupancyAndAdvanceCapabilityAbsent`,
  `_OccupancyAndAdvanceReadErrorsFailClosed` and
  `TestOpenAPIDocumentsMergeQueueOccupancyAndExternalAdvance`.
  `merge_queue_read_external_e2e_test.go`:
  `TestMergeQueueRead_OccupancyAndExternalAdvanceE2E` (the real
  `ClaimMergeDispatchAt` and `RecordExternalAdvance` into the HTTP read) and
  `TestMergeQueueRead_ExternalAdvanceFromPushE2E` (a signed push through the
  webhook handler, then the read carries the record).

## Merge overlap guard (`merge_overlap_guard.go`, E83.61 / [#4119](https://github.com/kuhlman-labs/fishhawk/issues/4119))

`POST /v0/runs/{run_id}/merge` refuses while ANOTHER live run's
conflict-resolution pass shares a path this pull request changes (ADR-115 A2,
[#5751](https://github.com/kuhlman-labs/fishhawk/issues/5751); unless every
shared path is documentation, #5604, § Decision): merging moves the base under
that pass and leaves its resolution stale. Unlike the advisory #4118 surfaces
it FAILS CLOSED.

- **Placement (`handleMergeRun`).** AFTER the #3109 conflict guard (a
  conflicting PR keeps its own, more specific refusal) and BEFORE the ADR-090
  merge-candidate gate, so the ADR-093 enqueue arm (#4295) can never enqueue
  an overlap-blocked run: an overlap-blocked, otherwise queue-eligible run is
  refused, not enqueued. Every refusal records nothing: no verdict, no
  override row, no merge intent, no dispatch.
- **Placement (delegated `may_merge`, #4582).** `AutoDriveRunGate`'s
  may_merge arm calls `mergeOverlapAutoDriveHold` AFTER the first-officer
  hold and BEFORE the merge-candidate gate (the operator path's
  guard-before-gate order), so the merger is never called on a refusal. A 409
  (`overlapping_implement_in_flight` / `overlap_undetermined`) returns
  `decision_required` with the code as `decision_state` and action `merge`; a
  502 `overlap_check_failed` is observe-only fail-closed (the delegated arm's
  rule for every read error, like the first-officer and D7 read errors).
  There is NO delegated override: the path has no `allow_overlap` input and
  never records `merge_overlap_overridden` — `allow_overlap` is operator-only
  (`fishhawk_merge_run`). Every delegated refusal appends a
  `delegated_merge_overlap_refused` row (approval condition C5): payload
  `run_id, pr_url, head_sha, refused_code, refused_reason, blocking_count,
  undetermined_count` — counts only, never another run's id, stage id, issue
  ref or path, so it needs no run-bound withholding. It is deduped against the
  run's LATEST such row (same code, reason, head and counts appends nothing),
  so a campaign driver polling a parked run writes one row per distinct
  decision, not per tick; a failed read or append is WARN-logged and the
  refusal stands. `decision_required` stops `fishhawk_drive_run`; the campaign
  `GateActor` does not carry it and keeps polling, merging once the other
  run's conflict-resolution pass settles. Registered in `audit/categories.go`; NOT an
  issue-comment activity category.
- **Candidates.** `overlapCandidates` — the #4118 enumeration (`ListRuns` per
  live state, same repo and tenant, lineage and one-hop recovery exclusions).
  A `ListRuns` error is 502 `run_list`; a page at `scopeOverlapListLimit`
  (truncated listing) is 409 `run_list_truncated`.
- **Stage-state filter (ADR-115 A2, #5751).** A candidate is LIVE when a stage
  of type `implement` is `dispatched` or `running`
  (`overlapBlockingStageState`) AND has an unconsumed
  `stage_conflict_resolution_triggered` row
  (`overlapStageIsConflictResolutionPass` over
  `overlapConflictTriggerUnconsumed`). So only a conflict-resolution pass
  blocks: an ordinary implement, a fix-up and a verify-only merge-candidate
  pass of any cause do not. The rebase verb appends the trigger BEFORE it
  re-opens the stage (`conflictresolution_trigger.go`), so no conflict pass
  runs without one. **Fail closed (A2 item 2):** the stage stays LIVE with no
  audit repository, on a failed read of the triggers or of either consumption
  category, on an unconsumed newest trigger that is malformed or lacks anchors,
  and on a stage whose merge-candidate and conflict-resolution triggers are both
  live (the merge-candidate trigger is not read here, so it cannot mask the
  conflict pass). The predicate does not use `liveConflictResolutionTrigger`,
  whose nil result also covers an unconsumed malformed or half-populated
  trigger, which A2 item 2 says does not establish absence. The check is per
  stage and runs before any forge read. **Residuals:** (1) the unpinned
  implement arms (advance skip, a child without a wave base, the held-commit
  resume) fetch the base at commit and cannot be told apart server-side, so a
  merge over them is admitted and can land that run in category B
  ([#4651](https://github.com/kuhlman-labs/fishhawk/issues/4651) pins them).
  (2) The guard reads trigger state at merge time. After a pushed resolution the
  trigger is consumed, so the run's conflict-resolution verify pass no longer
  blocks, and an overlapping merge in that window can need a second resolution
  beyond the budget of one. (3) A trigger left unconsumed after a failed
  re-open counts as live; the next fix-up on that stage would be served that
  pass. `pending`, `awaiting_host_dispatch`, `awaiting_approval`,
  `awaiting_scope_decision` and every terminal state do not block — a planned
  or parked run is not writing files. A stage-list error is 502 `stage_read`. A
  candidate with no implement stage (or no stages at all) is simply not live. A
  stranded `running` conflict-resolution pass (runner died, not reaped) blocks
  until `fishhawk_reap_stage` or an override; the refusal names its stage id.
- **No live candidate → admit with ZERO forge reads.** Only past that point
  does the guard read the forge, so a quiet repo pays nothing and fixtures
  without a compare stub keep their outcome.
- **Changed paths.** GitHub anchors exactly like `mergeCandidateGate`
  (`cfg.GitHub`, a non-zero installation, a parseable repo, a PR number); any
  unresolved anchor is 409 `changed_paths_unavailable` — GitLab runs land
  here until a GitLab changed-path read exists. `GetPullRequest` error or an
  empty head/base is 502 `forge_read`; a PR the forge reports MERGED admits
  (the #3622 `already_merged` resume still answers 200). Then
  `ComparePatch(base_ref, head)` — three-dot, the PR's own diff (a compare
  error is 502 `forge_read`). The changed set is every file `Path` plus every
  non-empty `PreviousPath` (a rename's SOURCE counts). It is INCOMPLETE when
  `forge.ComparePatchResult.Truncated` is set (`changed_files_capped`) or a
  `renamed` file carries an EMPTY `PreviousPath` — "source unknown, not no
  source" per `githubclient/README.md` (`rename_source_unknown`).
  **`Truncated` is read deliberately instead of a file count (approval
  condition C6):** it covers BOTH the 300-file compare cap and an omitted
  oversized patch body. The second over-refuses (the file LIST is complete
  when only a patch body was dropped); that is accepted as fail-closed with
  the override as the route, and keeps the cap value out of this package. Do
  not "simplify" this to `len(Files) >= 300` without exporting the cap.
- **Decision.** Each live candidate's effective scope via
  `resolveOverlapScope`: unresolved → undetermined; a non-empty
  intersection with the changed set that holds at least one
  non-documentation path → blocker (sorted by `issue_ref` then `run_id`;
  its `paths` keep the FULL sorted intersection, documentation included).
  **Docs-only exemption (#5604):** an intersection whose every path is
  documentation (`mergeOverlapPathsDocsOnly`) is NOT a blocker.
  `isMergeOverlapDocumentationPath` cleans the path (`path.Clean` over slash
  form), rejects an absolute path, `.`, `..` and a `../` escape, then accepts
  exactly `docs/**` or `*.md`, both case-sensitive, so
  `docs/api/v0.openapi.yaml`, `docs/spec` and `docs/adr` qualify while
  `Docs/x.go`, `NOTES.MD` and `.mdx` / `.markdown` / `.rst` / `.adoc` outside
  `docs/` still block. It is deliberately NOT `isDocumentationPath` (the
  conflict-resolution review-skip rule and the campaign preview's
  `docs_only` class, #5221, both unchanged). On an INCOMPLETE changed set a
  docs-only candidate is still undetermined (fail closed, below). This is a
  partial relaxation of ADR-115 D4 for documentation-only overlaps: such an
  overlap now surfaces at the other run's rebase as a mechanical union
  conflict instead of holding this merge. Inline merge, merge-on-pass and the
  delegated `may_merge` arm call this one guard, so all three exempt alike.
  Blockers → 409 `overlapping_implement_in_flight` (wins;
  `undetermined` is still carried). Else, with an incomplete changed set,
  every non-blocking live candidate is undetermined → 409
  `overlap_undetermined` reason `changed_files_capped` /
  `rename_source_unknown`; else unresolved scopes → reason
  `scope_unresolved`. Else admit.
- **Refusal body.** 409 details: `blocking[]` / `undetermined[]`
  (`{run_id, issue_ref, decomposed_from, stage_id, stage_type, stage_state,
  paths}`), `head_sha` (when read), `reason` (undetermined), and for the
  blocker refusal `next_step: fishhawk_await_stage`, `blocking_run_id` and
  `stage_id` of the first blocker (the MCP `NextAction`). **Those cross-run
  details render ONLY when the caller may read cross-run overlap (#4582,
  `overlapDetailsVisible`):** not a run-bound subject, and a cookie session or
  a token holding `read:audit` — the posture of `GET
  /v0/runs/{run_id}/scope-overlap` (the merge verb itself requires only
  `write:approvals`). Otherwise `mergeOverlapResult.withheld` rebuilds the
  details as `blocking_count`, `undetermined_count`, `head_sha` (when read),
  `reason` (undetermined) or `next_step` (blocker), `details_withheld: true`
  and `required_scope: read:audit`, with NO `blocking` / `undetermined` /
  `blocking_run_id` / `stage_id` key, and the blocker message is re-rendered
  naming no run, stage or path (the undetermined message already names only a
  count). The override path keeps the unredacted result for its audited row.
  The delegated arm's note and log use the same detail level for its
  identity (the campaign operator identity holds no `read:audit`, so its note
  is the withheld form). 502
  `overlap_check_failed` carries only the allow-listed `reason` +
  `retryable:true` (+ `run_id`); the raw cause is logged, never in the
  message. Messages are static wording plus ids, states, path COUNTS and the
  head; they say "No new merge verdict was recorded" (approval condition C5:
  on a resume a verdict row may already exist).
- **Override.** `allow_overlap: true` + `overlap_reason` (400
  `validation_failed {field: overlap_reason}` when blank after trimming or
  over 2000 bytes, decided before any read) overrides EVERY refusal the guard
  produces, 502s included — otherwise a GitLab or degraded-forge merge would
  have no way through. The recorded `overlap_reason` is the ORIGINAL string
  (the trim only rejects blank input), stored as JSON data and never
  interpolated into a message, prompt or log line. With the guard admitting,
  `allow_overlap` records nothing.
- **`merge_overlap_overridden` row, record-before-commit.** Payload:
  `run_id, pr_url, head_sha, overridden_code, overridden_reason, blocking,
  undetermined, overlap_reason, fingerprint`. It is appended at the FIRST
  commit point the request reaches: immediately before the
  `merge_queue_entered` append on the enqueue path (`mergeQueueEnqueueArm`'s
  `preCommit`, under the run's merge-intent lock) and immediately before the
  `merge_verdict_recorded` read/append otherwise. On a FIRST POST its row
  therefore precedes the verdict (or intent) row; on a resume the verdict row
  already exists and only a changed judgement appends a new override row. A
  failed dedupe read or append is 503 `overlap_override_unrecorded`: nothing
  merged or enqueued, no new verdict.
- **Dedupe.** `fingerprint` = sha256 over (overridden code, reason token,
  head, sorted `b:`/`u:` run_id:stage_id pairs, `overlap_reason`); a row
  carrying it already means "already durable", so the
  `fishhawk_merge_run` checks_pending re-POST loop writes one row per
  distinct judgement. A changed head, blocker set or reason writes a new row.
- **Access.** Withheld from run-bound subjects with `plan_scope_overlap`
  (`withholdScopeOverlapFromRunBound`, § "Cross-run scope overlap"): it names
  other runs' ids, issue refs and paths. Registered in
  `audit/categories.go`; NOT an issue-comment activity category.
- **Residuals.** ADR-093 slice 2's merge-on-pass (#4296) runs this guard
  under the run's merge-intent lock with no override, recording a refusal as
  `merge_queue_overlap_refused` (§ "Merge-on-pass (ADR-093 D3/D6)");
  `dispatchAcceptanceGatedMerge` does not run it (its delegated caller runs
  it first). TOCTOU: a push or a newly dispatched conflict-resolution pass
  between the guard read and GitHub's merge is not caught. Cost per POST (or
  delegated pass) with a live candidate elsewhere: one stage list per
  candidate plus one `GetPullRequest` and one compare. **Fail-closed
  consequence for the delegated arm, accepted (#4582, approval condition
  C1):** a deployment where the guard cannot read this run's changed paths
  (no GitHub client, no installation, an unparseable repo, no PR number;
  GitLab runs land here) LOSES the delegated `may_merge` arm whenever another
  same-repo run has a live conflict-resolution pass (or one whose state cannot
  be determined): the run parks `decision_required`
  `overlap_undetermined`, the campaign `GateActor` keeps polling it, and only
  an operator `fishhawk_merge_run` with `allow_overlap` clears it. This is
  accepted under the issue's no-delegated-override rule. Out of scope for
  #4803: showing an overlap hold in `get_merge_queue`
  ([#5837](https://github.com/kuhlman-labs/fishhawk/issues/5837)).
- **Counterfactual anchors** (`merge_overlap_guard_test.go` unless noted):
  the call `overlap := s.mergeOverlapGuard(r.Context(), runRow)`
  (`TestMergeRun_OverlappingImplementRefused`); `overlapBlockingStageState`
  (`TestMergeRun_OverlapNonLiveStageAdmits`, pending subcase);
  `overlapStageIsConflictResolutionPass`'s `return unconsumed`
  (`TestMergeRun_OverlapNonConflictPassAdmits` and
  `TestMergeRun_OverlappingImplementRefused`, plus
  `TestMergeQueueMergeOnPass_OverlapNonConflictPassMerges` and
  `TestAutoDriveRunGate_MergeOverlap_NoOverlapMerges`), its fail-closed
  branches (`TestMergeRun_OverlapConflictTriggerUndeterminableFailsClosed`,
  `TestMergeOverlapGuard_NoAuditRepoCountsStageLive`) and its per-stage scope
  (`TestMergeRun_OverlapConflictPassIsPerStage`); `return
  appendErr` (`TestMergeRun_OverlapOverrideAppendFailureRefuses`); the
  empty-rename-source check (`TestMergeRun_OverlapRenameSourceUnknownFailsClosed`);
  the `Truncated` read (`TestMergeRun_OverlapCompareTruncatedFailsClosed`);
  the `preCommit` call in `recordMergeQueueIntent`
  (`TestMergeRun_OverlapOverrideUnrecordedNeverEnqueues`); the withhold
  predicate (`reads_test.go`
  `TestListRunAudit_RunBoundWithholdsMergeOverlapOverride`). #4582
  (`autodrive_merge_overlap_test.go` for the delegated arm): the may_merge
  call line `} else if out, held := s.mergeOverlapAutoDriveHold(ctx, runRow,
  id); held {` (`TestAutoDriveRunGate_MergeOverlap_RefusesAndParks`); the
  `overlapDetailsVisible` body (`TestMergeRun_OverlapDetailsWithheldWithoutReadAudit`,
  `TestOverlapDetailsVisible`); `shown = overlap.withheld()` in
  `merge_run.go` (`TestMergeRun_OverlapDetailsWithheldWithoutReadAudit`);
  `shown = o.withheld()` in `autodrive.go`
  (`TestAutoDriveRunGate_MergeOverlap_NoteWithheldWithoutReadAudit`); the
  502 classification `if o.Code == mergeCodeOverlapCheckFailed {`
  (`TestAutoDriveRunGate_MergeOverlap_CheckFailedObservesOnly`); the
  `recordDelegatedMergeOverlapRefusal` call and its latest-row comparison
  (`TestAutoDriveRunGate_MergeOverlap_RefusalRecordedOncePerDecision`).

## Merge-candidate verdict transfer (ADR-096 D1/D2/D5, ADR-098 D3, E87.2 / #4293)

At a CLEAN base advance Fishhawk performed (the rebase verb's performed forge merge, and the ADR-092 queue's admission auto-advance), `merge_candidate_transfer.go` decides whether the prior head's PASSED merge-candidate verdict may transfer to the new merge commit H' instead of running a verify pass.

- **Mode.** `Config.MergeCandidateTransfer.Mode` is `off` | `shadow` | `enforce`. The Config ZERO VALUE is `off` (an in-process test server is unchanged); fishhawkd's `--merge-candidate-transfer` / `FISHHAWKD_MERGE_CANDIDATE_TRANSFER` defaults to `shadow` and refuses startup on any other value (`backend/README.md`). `Server.New` WARNs naming an explicitly configured mode that is not `shadow`, and — when not `off` — WARNs per missing `git` / `go` binary (without both every decision is `undecidable`, so the distroless image yields no shadow data).
- **Ladder** (`decideMergeCandidateTransfer`, first failure wins; the classifier is reached only past every precondition): no verify command or mode `off` → nothing computed, no row; cause `conflict_resolution` → `conflict_resolution`; not a performed merge, cause ≠ `base_advance`, or a new head that is not the decoded merge commit (the post-merge re-read observed a concurrent push; rebase verb and queue admission alike) → `not_clean_advance`; the prior head's state unreadable → `source_unreadable`, not `passed` → `source_not_passed:<state>` (a runner-gated head is `not_required`, so the FIRST advance after a PR opens always runs a pass); no working dir → `no_working_dir`; inputs → `undecidable:deadline_exceeded` | `undecidable:incomplete_export` (an incomplete or over-limit tree, an unsafe path, or a symlink resolving outside the repository) | `inputs:<sentinel>`; then the classifier's own code (`independent`, `global_surface`, `doc_check`, `shared_artifact`, `reach_overlap`, the closed undecidable sub-codes `undecidable:surface_undeclared` | `undecidable:surface_incomplete` | `undecidable:invalid_surface` | `undecidable:unsupported_language` | `undecidable:unclassified_path` | `undecidable:opaque_path` — matched before the generic row, the remainder after one `:` kept as UNTRUSTED `reason_detail` — else the generic `undecidable`). Only `independent` transfers.
- **Surface (ADR-124 / #4657).** `verdictTransferSurface` resolves the repository's workflow-v2 `verdict_transfer` declaration from the run's cached ADMISSION spec (`run.WorkflowSpec`) ONLY, through `basedelta.ResolveSurface`, never from the checkout, so a PR cannot change the surface its own decision uses. It runs right after the mode-off rung, so every computed row (ladder refusals included) records `classifier_version` (`basedelta.ClassifierVersion`), `surface_digest` (omitted when undeclared) and `surface_provenance` {`source: admission_spec`, `workflow_sha` (may be empty), `spec_sha256` of the cached bytes, `state`: `no_spec` | `unparseable` (logged WARN) | `undeclared` | `declared`}. An unparseable or undeclared spec passes a nil surface, which the classifier refuses (`surface_undeclared`). After a classification that did not hit the deadline, the prospective-coverage DIAGNOSTIC lists the declared patterns matching no file of either materialized tree (`surface_unmatched`, at most 16, each bounded and UNTRUSTED, plus `surface_unmatched_count`); a listing error or a spent budget skips it, and it never changes the verdict.
- **Enforce withheld (ADR-124 D4).** A declaration PRESENT without a `completeness_check` keeps enforce in shadow for that run: `mergeCandidateTransferEnforce` writes nothing and returns false, and `scheduleMergeCandidateTransferShadow` runs the decision as shadow (mode `shadow`) stamping `enforce_withheld: completeness_check_undeclared`. An ABSENT declaration is not withheld — the classifier refuses it, so no transfer happens either way. The rule is uniform for every repository.
- **Inputs.** `basedelta.GitDelta` on the run's LOCAL checkout (B' = the merge commit's second parent; from_base = the unique merge base of the chain's ROOT head and B'), then B' and H' materialized with `basedelta.MaterializeTreeLinks` — never `git archive`, so `export-ignore` cannot hide a dependent package — and every symlink of either tree whose resolved target is, or contains, a delta or PR path added to that list (`basedelta.ExpandSymlinkAliases`). PR paths are the union of from_base..root head and B'..H', so a merge-commit-only edit is seen. A transfer chain anchors on the ROOT recorded pass (`root_head`), so successive deltas are re-judged as one cumulative delta against the base the real pass verified.
- **Budgets.** The classification runs on its own context: `min(Deadline (30s default), remaining − Reserve)`. Queue admission reserves `mergeCandidateTransferHandOffReserve` (60s) for the re-anchor, verdict reads, pass start and Unadmit; the rebase verb's enforce arm runs on a DETACHED context bounded by `rebasePostMergeTailBudget` (that outer bound wins over basedelta's 5-minute `DefaultDeadline`) and starts a refused pass on a FRESH detached context. Exhaustion is `undecidable:deadline_exceeded`, a refusal, so the pass still starts.
- **Rows** (all run-level, system actor, every one carrying `mode`): `merge_candidate_verdict_transferred` {from_head, to_head, from_base, to_base, root_head, delta_paths_count, pr_paths_count, reason, reason_code, reason_detail, classifier_version, surface_digest, surface_provenance, surface_unmatched, surface_unmatched_count, enforce_withheld; `surface_version` was removed by #4657 — older rows keep it and nothing reads it} — enforce only, the caller skips the pass and re-anchors the run's active queue entry; `merge_candidate_verdict_transfer_refused` — enforce only, the pass runs; `merge_candidate_verdict_transfer_shadow` (INTERNAL; adds `would_transfer`, `duration_ms`) — shadow only, decided ASYNC after the unchanged pass start behind a one-slot semaphore; `merge_candidate_verdict_false_transfer` (ADVISORY, never a gate) — a shadow `would_transfer` whose head's pass recorded `failed`, appended by whichever of the two rows lands second, with a WARN log.
- **Fail-closed verdict (the rollback contract).** `newestMergeCandidateVerdict` reads transferred rows ONLY in `enforce`; in `off` / `shadow` they are ignored and the head fails closed to `unverified`, so switching away from enforce revokes every transfer already written. The merge gate, the queue, the fan-in hold and the rebase up-to-date arm all read through it; a read error on either category fails closed.
- **Untrusted reason.** The classifier's Reason names repository paths, so it is stored split: a closed `reason_code` plus a bounded, control-stripped `reason_detail` flagged `reason_untrusted: true`. It is neutralized by ONE helper, `issuecomment.NeutralizeUntrustedInline` (inside a code span on the comment timeline; as plain JSON on the gate view and the MCP mirror, whose description marks it UNTRUSTED DATA), and never rendered into an agent prompt.
- **Gate view `merge_candidate_verdict`** (`gateViewMergeCandidateVerdictFor`, handler only). ALWAYS present: `transfer_mode`; `head_sha` — the run's current head as the chain records it (`gateViewCurrentHead`: the highest-sequence head across `pull_request_opened`, `child_pushed`, `fixup_pushed`, `acceptance_scenarios_pushed`, `conflict_resolution_pushed`, `operator_commit_vouched` and a performed `branch_rebased`) — with `state` / `cause` / `source` (`recorded` | `transferred`) / `transferred_from` / `root_head` from `mergeCandidateVerifyState` for EXACTLY that head, so a fix-up or conflict-resolution push after a transfer reports the new head and never the older transferred verdict; `last_transfer_refusal` (the newest refused row); `shadow[]`, each paired AT READ TIME with the newest recorded `merge_candidate_verified` result for its `to_head` (`pass_result`, `false_transfer = would_transfer && pass_result == failed`); `false_transfers[]`. Any read failure (or no audit repository) omits the block and adds a `merge_candidate_verdict` `history_gaps` entry — never a partial block.
- **Residuals.** A delta REMOVING a package H' imports makes H' fail `go list`, so the decision is `undecidable`, not `reach_overlap` — fail closed and deliberate. A shadow row lost to a restart is a measurement gap, never a skipped pass. The gate view's head is chain-derived: an out-of-band push the operator never vouched is not seen there (the merge gate reads the forge head). A transfer sets the queue entry's phase `passed`, which ADR-093 merge-on-pass merges like a pass.
- **Tests.** `merge_candidate_transfer_test.go` (one per ladder arm, false transfer in both arrival orders, the prompt-render exclusion), `merge_candidate_transfer_e2e_test.go` (real git + real classifier through the real rebase handler), `merge_candidate_transfer_surface_e2e_test.go` (the same path over the DECLARED surface: a non-Go repository refused `unsupported_language` in enforce and never `would_transfer` in shadow, a nested Go module not a workspace, `surface_undeclared`, `unclassified_path`, a declared-inert transfer carrying `surface_unmatched` / `surface_digest` / provenance, a checkout declaration never read, and a workflow-spec change forcing a pass), `rebase_branch_test.go`, `merge_candidate_queue_test.go`, `gateview_test.go` (`TestGateView_MergeCandidateVerdict*`, `TestGateView_ShadowPairingFalseTransfer`, `TestGateView_LastTransferRefusalHostileReasonInert`) and `mcpserver`'s `TestMergeCandidateVerdict_WireShape`.

## Consolidated fan-in verify hold (`fanin_verify.go`, ADR-090 D5 / #4018, #4812)

`holdConsolidatedReviewForFanInVerify` runs whenever `DispatchConsolidatedReview` has resolved a decomposed parent's consolidated head: the first consolidated round, its re-run (`fishhawk_rerun_review`), the release Advance after a pass reports, and a post-review re-fire. It holds the round until the head's merge-candidate state is `passed` or `not_required`; with acceptance ahead of review, `FanInVerifySettled` holds acceptance on the same head.

- **Acceptance hold (#4846).** `FanInVerifySettled`'s answer (`orchestrator.FanInVerifyAnswer`) carries `HeadSHA`, the consolidated head it judged, on every compare-derived answer (settled or not) and empty on every arm that compared nothing; a decomposed parent's short-circuit verdict records it as `head_sha`. In `Advance` the acceptance hold now runs BEFORE the acceptance short-circuit, so an all-skip or empty-criteria parent cannot record its verdict before the head is verified. The acceptance-admission walk consults the shared read-only hold, and the host-dispatch marker refuses a held acceptance with `409 dispatch_not_admissible` / `fan_in_verify_pending` (read-only: no audit row, no CAS, nothing queued; `dispatch.md` § "Decomposed-parent fan-in verify hold refusal"). An `awaiting_host_dispatch` acceptance keeps its exemption outside evidenced first-round recovery. See [acceptance.md](acceptance.md).

- **First-round starts (#5920).** Direct ADR-090 D5 verification stays outside ADR-092 under #4812, including when the live consolidated head classifies as a base advance. A proven parent can reopen succeeded implement while acceptance is pending or host-parked and human review is pending. The start takes bounded, re-entrant admission locks in implement then acceptance order, refreshes the run, layout, parent proof and live tip, and releases in reverse. A capped commit list requires a branch ref read using the same forge scope and repository. The patch is compared again at that immutable SHA. A missing or unreadable tip refuses the start.
- **Write order.** Fresh depth-one starts preview the same `run.FixupOptions` used for mutation and take their restoration anchors from that decision. A deterministic refusal writes no trigger. The gated trigger append still precedes the reopen. A subsequent transition failure consumes the trigger as `not_executed` with `reopen_failed`. Process-local locks cannot make forge reads and storage writes atomic. A checked retry void revalidates the exact failed sequence, stage, head and depth before append. No agent instructions, repair debit, ADR-093 admission change or local concurrency change follows from direct verification. See `TestFirstFanInStart`, `TestFirstFanInStart_Fences`, `TestCheckedVerifyVoid` and `TestStartMergeCandidateVerifyPass_ReopenFailureSettlesTrigger`.

- **Forced cause.** An `unverified` head starts its pass with cause `fan_in`, whatever `classifyMergeCandidateHead` answers (logged as `head_cause`). This applies ADR-090 D5 (the consolidated review waits for a passed verify of the fan-in head) and ADR-092 D1 (`fan_in` precedes approval, so it is not serialized); no amending ADR is needed. Before #4812 the hold forwarded the classified cause: a head carrying a base merge classifies `base_advance`, a serialized cause, so the start went into `serializeMergeCandidateVerifyPass`, which for a parent with no active entry and no merge-queue eligibility (its consolidated review has not run) answers `not_queued` and starts nothing. The hold logged that as a started pass and held forever.
- **Untouched.** ADR-093 queue admission (`merge_candidate_queue.go`) is unchanged. The merge gate still requires a verdict for exactly the merge-time head, and a later base advance at merge goes through the queue as before. Verdicts bind by head, not by cause (`newestMergeCandidateVerdict`, `mergeCandidateVerifyState`), so a `fan_in` pass on a `base_advance` head satisfies every reader of that head.
- **Start answers** (`fanInHoldOnStart`). Only an `in_flight` answer with `Triggered` true is a start.

  | Answer | Hold | Log |
  |---|---|---|
  | refusal | hold | WARN `could not be started`, the refusal |
  | nil answer | hold | WARN `returned no answer` |
  | `not_required`, `passed` | release | none |
  | `in_flight`, triggered | hold | INFO `pass started`, `stage_id`, `triggered=true` |
  | `in_flight`, untriggered | hold | INFO `already in flight`, `stage_id` |
  | `failed` | hold | WARN `FAILED`, route `fishhawk_fixup_stage` |
  | `not_queued` | hold | WARN `start_state=not_queued`: nothing enqueued or started |
  | `held` | hold | WARN `start_state=held`, `position`, `live_run_id` |
  | any other state | hold | WARN `start_state=<state>` |

  Only the triggered `in_flight` record contains `pass started`.
- **Fail-open releases are recorded (#4792).** `FanInVerifySettled` answers `orchestrator.FanInVerifyAnswer`, not a bare bool. The settled and unsettled arms carry no reason; a `RunRepo`-less server (`no_run_repo`) and a forge compare that cannot be built (`forge_not_wired`, with `forgeCompareFor`'s own constant text as the detail) answer `Settled=true` WITH a reason, and the orchestrator logs a WARN and appends a deduplicated `fan_in_verify_unavailable` audit row on the release (it also records the arms the hook never sees: an unresolved default branch, a nil hook, no consolidated PR). The hook stays read-only. `GET /v0/runs/{run_id}` distills the newest row into `fan_in_verify_unavailable` (`fanInVerifyUnavailableForRun`, single-run read only: nil `AuditRepo`, a list error or an undecodable newest row omit it). The detail is closed vocabulary or server-built text: never a wrapped upstream error and never an installation-ref tail. A signal, not a hold: the merge gate still applies. See `backend/internal/orchestrator/README.md` § "Consolidation before acceptance".
- **Recovery for a parent wedged before #4812** (e.g. c4d9aa3e / #4810): use plain confirmed rebase or, when advisory rerun is eligible, re-run the first consolidated round (`fishhawk_rerun_review`). Either runs the hold, which now starts the `fan_in` pass; dispatch the re-opened parent implement stage. The same `fishhawk_rerun_review` recovery applies to a parent the #4846 acceptance hold leaves waiting on a pass that never started, including after a `fishhawk_rebase_run_branch` that merged an advanced base and answered `not_queued`; `backend/internal/orchestrator/README.md` § "Consolidation before acceptance" lists every remedy.
- **Residual: a direct pass beside a queue entry.** The forced `fan_in` start takes the direct `beginMergeCandidateVerifyPass` path and skips `applyMergeCandidateStartToEntry` in two cases: (1) the parent holds an ACTIVE HELD queue entry, and (2) the parent holds a LIVE entry whose head went unverified (e.g. a `not_executed` settle after admission). No queue state is written. Per-head idempotence covers both: a later pump or admission reads `in_flight` or `passed` for the same head, and an admission that advances the branch produces a new head that needs its own pass.
- **Tests** (`fanin_verify_test.go`). `TestFanInHold_BaseAdvanceHead_StartsFanInPass` (one `fan_in` trigger, implement re-opened, zero `Enqueue`), `TestFanInHold_BaseAdvanceHead_ActiveHeldEntry_StartsDirectPass` (residual case 1: a direct pass, no queue write), `TestFanInAcceptanceHold_BaseAdvanceHead_EndToEnd` (`FanInVerifySettled` false then true, acceptance released, one consolidated round), `TestFanInHold_BaseAdvanceHead_PassedVerdictReleases` and `TestFanInHoldOnStart_Answers` (one row per answer, `not_queued` taken from the real start). Each base-advance test first asserts that the head classifies `base_advance` and that a `base_advance` start routes through the queue.

## Effective train depth (`merge_queue_depth.go`, ADR-150 D1, [#5645](https://github.com/kuhlman-labs/fishhawk/issues/5645))

`(*Server).resolveTrainDepth(ctx, base, runRow)` returns a base's EFFECTIVE merge-train depth as a `mergequeue.EffectiveDepth` (depth, reasons, inputs). It never fails: every input it cannot read clamps to depth 1 with a named reason. Its production caller is the merge-queue read (§ "Merge queue read", ADR-150 D8 #5651), which resolves for the HEAD-OF-LINE entry's run and fails closed to `declaration_unreadable` (depth 1, `declared` 1) when that run cannot be read; the train cycle (`merge_queue_train.go`, #5648) is the other caller, resolving for the head entry's run every detached or periodic pump (§ "Speculative train cycle"). The D1 evaluator and its reason vocabulary are `mergequeue.ResolveDepth` (`backend/internal/mergequeue/README.md` § "Effective depth (D1)"); this resolver only gathers the inputs.

- **Which run's spec.** The declared depth (`spec.DeclaredMergeQueueDepth`) and `merge_method` come from the admission spec (`WorkflowSpec`) of the run passed in, following `ResolveRunMergeMethod`'s precedent. The caller chooses the run (the merge-queue read and the train cycle both use the head-of-line entry's run); runs on one base with different admission specs could disagree, and that choice is the caller's policy. An empty spec declares 1; a spec that does not parse is `declaration_unreadable` and no other read is made.
- **Fast path.** A declared depth of 1 (or none) returns `(1, nil)` with NO forge read and NO train-state read: ADR-150 D1's "nothing changes".
- **Run must match the base.** `trainDepthRequestForRun` marks a run whose `Repo` differs from `base.Repo` or whose `AccountID` differs from `base.AccountID` as a mismatch: with a declared depth above 1 the protection is `protection_unreadable` and no forge read is made. A nil run carries no spec, so it declares nothing and resolves `(1, nil)` on the fast path with no reason and no read; it is still marked a mismatch so no forge read can be made from it.
- **Forge family and credential.** The family comes from the run's `InstallationRef` (`observationForgeID`); a non-GitHub family is `forge_unsupported` and makes no protection read. The protection-read credential is `mergeObservationScope(runRow)`: a non-empty `InstallationRef` is authoritative and `InstallationID` is the fallback. An empty scope, a nil `cfg.GitHub` or a `Repo` that is not `owner/name` is `protection_unreadable`.
- **Protection read and cache.** `githubclient.ReadBaseUpToDateRequirement` (classic `required_status_checks.strict`, an active ruleset's strict policy, an active `merge_queue` rule, or a merge queue GitHub reports for the branch through the GraphQL `Repository.mergeQueue` read, which covers a queue required only through classic protection, #5765; any of them is `base_requires_up_to_date`; any read error, the merge-queue read's included, is `protection_unreadable`). All three reads fill ONE cache entry per base. Results are cached per process, keyed by `mergequeue.Base` AND the credential scope's ref (one base read under two installations is two entries): 5 min after a successful read, 30 s after a failed one, the same positive/negative split as the default-branch resolver. A failure logs one WARN per cache fill. The cache is mutex-guarded and released around the forge read, with no single-flight: concurrent misses on one key each read, and each fill is stamped with its read's start time: `store` keeps an existing entry whose read started later, so an overlapping older fill never overwrites a newer result (#5648, `TestTrainDepthResolver_OlderFillNeverOverwritesNewer`). A failure while the caller's own context is done is returned as `protection_unreadable` WITHOUT a cache entry, so a caller's cancellation never clamps the next caller.
- **Train state.** When `cfg.MergeQueue` implements `mergequeue.TrainStore`, `Train(base).Stopped` is `base_stopped` and an `absent` `CapabilityOutcome(base.AccountID, base.Repo)` is `capability_absent` (a newer `present` lifts it). Not found is not clamped; either read's error is `train_state_unreadable`. A store without `TrainStore` (or none) reads as not clamped. The verify path records the capability outcome (#5648 R2, guarded so a depth-1 repository writes no train row); a stop is written by #5649.
- **Clock.** `New` hands the resolver a closure over `s.nowFunc`, so a test that reassigns `s.nowFunc` after `New` drives the cache TTLs.
- **Risk: rebuild churn.** `DepthSignal` includes `ProtectionUnreadable`, so a transient forge error and its recovery flip the signal twice within the 30 s negative TTL, and the caches are per process, so two processes can disagree. The train cycle damps it (R7): a change in only the unreadable inputs must be read twice in a row before `Rebuild(depth_changed)` (`trainState.observeDepthSignal`, § "Speculative train cycle").
- **Tests** (`merge_queue_depth_test.go`). The `TestTrainDepth_*` tests drive a real `githubclient.Client` against an httptest fake GitHub, one per clamp and per fail-closed branch (including `_ClassicMergeQueueClamps`, a classic-only queue reported by the GraphQL read alone, and `_MergeQueueReadFailureUnreadable`, one subtest per merge-queue read failure), plus the cache (`_ProtectionReadCachedPerBase`, which also pins that all three reads share one entry and the branch each read targets, `_NegativeCacheShorter`, `_CancelledContextNotCached`, `_StorePrunesExpiredEntries`, `_FailureLoggedOncePerFill`, and `_ConcurrentResolve` under the race detector), credential precedence (`_InstallationRefPrecedence`), the run/base match (`_RepoMismatchFailsClosed`) and the signal (`_SignalChangesWhenProtectionFlips`). `TestResolveTrainDepth_ThroughNew` pins the production wiring through `New`.

## Speculative train cycle (`merge_queue_train.go`, `merge_queue_train_build.go`, `merge_queue_train_sweep.go`, ADR-150 D2-D4, D6, [#5648](https://github.com/kuhlman-labs/fishhawk/issues/5648))

The queue pump drives ADR-150's speculative train on top of the depth-1 cycle. Merging stays depth-1-only until #5649: the train builds candidates, verifies them and ejects on a red, but never lands one. A base that never declared a depth above 1 behaves exactly as before.

**Where it runs (K8).** `pumpMergeCandidateQueueCycle(ctx, base, detached)` runs the depth-1 pump and then, only when `detached` is set, `runTrainCycle`. The detached pump (`pumpMergeCandidateQueueDetached`) and the periodic pump (`PumpMergeCandidateQueues`) set it. The synchronous pumps (the `merge_run` enqueue arm in `merge_candidate_queue.go`, the `merge_queue_eject.go` settle helpers) call `pumpMergeCandidateQueue`, which never runs the train, so no request waits on a train forge call. `TestMergeTrain_InlinePumpMakesNoForgeCall` pins this. The periodic pump also drains the pending set of bases that left `ActiveBases`.

**Per-pump forge-call bound.** One cycle makes at most: the sweep's calls (2 base-tip reads, 1 branch read per built live candidate, 1 PR read per held live candidate, at most `trainDrainMaxPerPump` DeleteRef calls); per built slot 1 PR read plus CreateRef, MergeBranch and GetCommit, plus 2 base-tip reads at position 1; and 1 GetCommit for the live head's verified tree per D6 attempt (at most one per cycle). Every per-slot count is bounded by the depth (at most `mergequeue.MaxTrainDepth`). Membership's approval fold and eligibility reads are the depth-1 admission's own reads, once per unbuilt slot.

**Cycle, in order.**

1. **Tracking gate (R1).** The depth is resolved (`resolveTrainDepth`) for the first active entry's run. The base is train-tracked when that run declares a depth above 1, the per-Server state holds a depth signal for it, or the pending set holds records for it. An untracked base makes no train-store call and no forge call (`TestMergeTrain_DepthOneNeverTouchesTrainState`). A base with no active entry only drains its pending records. A base whose head run declares depth 1 forgets its depth signal once nothing is live or pending.
2. **Sweeps at any depth** (`sweepTrain`): the R7-damped `depth_changed` rebuild, `base_tree_changed`, `branch_missing` (missing or moved), PR `head_changed`/`base_changed` for held slots, `build_stale` after `trainBuildStaleAfter`, and the pending drain. The drain decides liveness only through `CandidateLiveUnderBaseLock` (K2). A still-live candidate (a rolled-back invalidation) skips BOTH the DeleteRef and the trigger settle (S8).
3. **Build-and-pass gate.** The cycle builds, pulls verdicts and starts passes only when the effective depth is above 1, the sweep reported no unconfirmed depth change, the base has no occupancy row (R0; `CreateCandidate` and `StartCandidatePass` re-check under the base lock), and both `s.mergeWindows` and `cfg.Orchestrator` are wired. Without them a train append could take `merge_window.go`'s no-store legacy append or skip the stage admission fence (S2).
4. **Verdicts.** For each verifying candidate with no newer trigger, the run's newest `merge_candidate_verified` row carrying its `candidate_id` at C(k) on C(k-1) is applied. `passed` and `failed` go to `RecordVerdict`, which is fenced, so a late result for an invalidated candidate changes nothing. `not_executed` follows the table below. Then D6 runs for the first failed candidate.
5. **Build** (`buildTrainCandidates`): R1+R2+R6 membership, the fork exclusion, the no-verify barrier, the exact-parent check, the own-run `merge_queue_candidate_built` row and the conflict hold. The window seam is `mergequeue.MergeWindowStandsTx`, evaluated by `CreateCandidate`, `MarkBuilt` and `StartCandidatePass` (S9).
6. **Passes in position order** (`trainStartPasses`). The LIVE entry's run never gets a train pass: its C1 is built only as the stacking base, and its depth-1 pass keeps head-of-line priority. A candidate whose identical three-part key carries a PASSED verdict adopts it (`AdoptVerdict`). A failed verdict on that key is not adopted (D3 permits reuse, it does not require it): the candidate starts its own pass, so its red has its own `merge_candidate_verified` and trigger rows under its own `candidate_id` for D6 to settle, eject and route. The pump logs the skipped verdict at info with the candidate id and outcome. A parked, clamped, rebuild-class or in-flight candidate is left alone. Otherwise `beginMergeCandidateVerifyPass` runs with cause `train_candidate`, the candidate branch, head C(k), `candidate_id` and `diff_base_sha` C(k-1): the S2 fenced start. A refused start skips the candidate this pump with no eject and no invalidation (K5): the store's `ErrBaseOccupied` and `ErrStaleCandidate` (an admitted entry, a moved epoch), a busy fence, a standing window, or an implement stage off its gate. Nothing behind a building or skipped candidate starts this pump.

**D3 not_executed classes (K1, coordinator ruling A').** The cycle classifies a train `not_executed` verdict by its leading reason token (`trainNotExecutedClassOf`):

| Class | Reasons | Action | ADR basis |
|---|---|---|---|
| Retry | `runner_failed`, `reopen_failed`, any unclassified reason | Re-trigger ONCE at the same C(k) (same `candidate_id`, same diff base). A further one PARKS the pass: no invalidation, no rebuild, no further trigger. | ADR-090 D3 ("may be re-triggered") |
| Fetch failure | `train_anchor_missing`, `train_anchor_mismatch`, `head_moved`, `branch_fetch_failed`, `diff_base_fetch_failed`, `diff_base_not_ancestor` | `InvalidateCandidate(pass_not_executed)` and rebuild under a new candidate id; never re-triggered | ADR-150 D3: the candidate ref cannot be fetched at C(k) |
| Capability | `runner_capability_missing`, `capability_absent` | No re-trigger. The verify path stores the outcome, D1 clamps the base to depth 1, and the sweep rebuilds `depth_changed` | ADR-150 D1, D3 |
| Own settle | `superseded`, `superseded_by_head_of_line`, `merge_window_barrier`, `merge_window_unreadable` | Nothing: the candidate stays verifying, and a later pump may start it again | ADR-150 D3 (R5), ADR-156 W1 |
| Not started | the server-set field `not_started` (reason text `later_stage_at_work`; the text alone, which a runner can write, is a Retry) | A later stage was at work, so the pass never began. The start stamp is cleared, so an operator merge window does not wait for it, and a later pump starts the pass | ADR-115 D1 |

The park is derived from existing rows: two or more retry-class `not_executed` verdicts for the `candidate_id`, the newest verdict one of them, and no later trigger. No state column or table is added. While parked, the pump starts no pass for the candidate. The pump's own pre-read is only an early exit: `beginMergeCandidateVerifyPass` re-reads the candidate's chain under the stage admission fence and refuses, writing nothing, once two retry-class `not_executed` verdicts stand and the newest is one of them, so a pump that read the chain before a concurrent pump spent the retry cannot start a third pass. Positions behind may still run speculative passes, but their entries stay held, because D6 needs every slot ahead passed. The park is surfaced by a WARN log every pump and, once per park, a `merge_candidate_queue_held` row on the run's chain carrying `candidate_id` and `train_pass_parked`, whose text names the not_executed cause. No API field is added. A newer trigger for the candidate un-parks it, and so does any rebuild (a new candidate id). **Gap:** no existing operator verb re-triggers a parked train pass. `fishhawk_rerun_failed_verify` and `fishhawk_rebase_run_branch` act on depth-1 passes, so today a parked candidate clears only through a rebuild.

**D6 (R3, S3, S10).** For the first failed candidate, the cycle first re-reads the run's implement stage. While it is `running`, `dispatched`, `pending` or `awaiting_host_dispatch` (the report handler has not restored it), the red is HELD: nothing is settled, and a later pump acts, because `FixupStage` refuses a running stage. Otherwise the cycle reads the live head's depth-1 verdict at its anchored head and, if it passed, that head's tree. It then calls `EjectOnTrainRed` with the entry's observed admission epoch. That call decides under the base lock: the candidate must be current, the entry at that epoch, and every slot ahead passed (a LIVE position 1 counts only when the live head's verified tree equals C1's tree). Only a Settled answer writes, in order: the run's `merge_candidate_queue_settled` row carrying the acted-on `candidate_id` (the R4 binding the fix-up evidence reads, written BEFORE the route), `routeTrainCandidateFailure` (own-run concern note, K3), then `merge_queue_ejected` with `fixup_routed` and the refusal. `merge_queue_ejected` carries NO `candidate_id`, because the watch-feed allow-list has none (S10). A route that fails after the settle records `fixup_routed=false`, the refusal (naming the train candidate id and `fishhawk_fixup_stage`) and the ADR-090 D6 manual `next_step`. A Settled=false answer leaves the red held, or a rebuild has already discarded it: no route and no row. The settle's `entry_ejected` step invalidates the candidate and everything behind it through the hook.

**Depth-1 interplay.** A train trigger never feeds a depth-1 reader (slice 0a fences), and the verdict hook skips train triggers (slice 0b). The report handler launches the detached pump only after restoring the stage (S3). A depth-1 start finding an undispatched train trigger supersedes it `superseded_by_head_of_line`, and a dispatched or running one makes the start Transient (R5). Train passes run on the entry's own implement stage, so they serialize behind every other verify pass on the host's verify group.

**Hook lock order (S6, R10, K7).** The production `InvalidationHook` (`trainInvalidationHook`) runs inside a store transaction that already holds the per-base advisory lock (`lockTx`). It then takes run rows FOR UPDATE through `audit.AppendChainedTx` in run-id order. The other multi-run or run-row writers keep the same order or take no base lock. `mergeQueueBootAdmit`'s `AdmitNextReclaiming` Record (`merge_queue_resume.go`) takes the base lock first and then run rows. Across bases, run sets are disjoint because a run has at most one active entry (migration 0101's `merge_candidate_queue_entries_active_run_idx`). `run/postgres.go`'s clarification answer, `ParkScopeCompleteness` and scope-park decision lock one stage row and then one run row, with no advisory base lock: the `run` package has no `lockKey`/`pg_advisory_xact_lock`, and `audit`'s only advisory lock is `AppendGlobalChainedTx`'s global-chain key, which the hook never takes. No writer takes a base lock after a run-row lock. In `Enqueue` (`mergequeue/store.go`), `recordIntentTx` runs AFTER `recordInvalidations`, in the same transaction, so a merge intent's chained append follows the hook's appends. Standing constraint: a `RecordIntent` callback must never append on a separate connection. It would wait on run rows the hook's transaction holds, while that transaction waits on the callback. Production passes none (`merge_run.go`). An append error in the hook is returned, so the whole invalidation rolls back (S6). The hook publishes branches to the pending set only after every append succeeded.

**In-process residuals (S8).** The pending-deletion set, the depth-signal confirmation state and R1's tracking of bases that no longer declare a depth above 1 all live in the process. After a restart, queued branch deletions and the undispatched triggers of invalidated candidates are left to ADR-150 D7's restart reconciliation (out of scope). They are inert: merging stays depth-1, R5 neutralizes a stale live train trigger, and the reader fences keep it out of every depth-1 answer. Two concurrent detached pumps may run the cycle on one base at once. The store fences (`CreateCandidate`'s one-live-candidate-per-entry refusal, the fenced `RecordVerdict`/`EjectOnTrainRed`, and the stage admission fence on the pass start, under which begin re-reads the K1 retry bound) keep the outcome single, at the cost of duplicated reads and a possible duplicate park row.

**Tests** (`merge_queue_train_test.go`, over the K6 hooked-store fixture with a full-hex fake forge): `TestMergeTrain_PassesStartInPositionOrder` (including no pass for the live head's run), `_InlinePumpMakesNoForgeCall` (K8), `_DepthOneNeverTouchesTrainState` (R1), `_NotExecutedRetriggersOnceAtSameCandidate`, `_NotExecutedTwiceParksNoRebuild` and `_AnchorMissingRebuildsAsFetchFailure` (K1), `_StartRefusalSkipsCandidate` (K5: `ErrBaseOccupied`, `ErrStaleCandidate`), `_RedHeldWhileStageRunning` (S3, S10), `_HeldRedBehindUnpassedSlot` (D6 ordering), `_OccupiedBaseBuildsAndStartsNothing` (R0) and `_PassStartRequiresWindowStore` (S2). The build and sweep halves are pinned in `merge_queue_train_build_test.go` and `merge_queue_train_sweep_test.go`.
